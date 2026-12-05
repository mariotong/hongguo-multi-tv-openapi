package yt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	tokenPath    = "/o/oauth2/token"
	accountsPath = "/youtubei/v1/account/accounts_list"
)

// Each request waits for its own response so a second login can finish first.
type sessionRequest struct {
	*http.Request
	reply chan *http.Response
}

type sessionTransport chan sessionRequest

func (tr sessionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	req := sessionRequest{r, make(chan *http.Response, 1)}
	select {
	case tr <- req:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	select {
	case resp := <-req.reply:
		return resp, nil
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

func (tr sessionTransport) next(t *testing.T, path string) sessionRequest {
	t.Helper()
	select {
	case r := <-tr:
		if r.URL.Path != path {
			t.Fatalf("request path = %q, want %q", r.URL.Path, path)
		}
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", path)
		return sessionRequest{}
	}
}

func (r sessionRequest) respond(status int, body string) {
	r.reply <- &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func newSessionTestClient(t *testing.T) (*Client, sessionTransport) {
	t.Helper()
	tr := make(sessionTransport)
	return New(Config{ProfileDir: t.TempDir(), HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second}}), tr
}

func pollSession(ctx context.Context, c *Client, code string) <-chan error {
	done := make(chan error, 1)
	go func() {
		result, err := c.PollDeviceLogin(ctx, code)
		if err == nil && result.Status != DeviceAuthSuccess {
			err = fmt.Errorf("unexpected poll status %v", result.Status)
		}
		done <- err
	}()
	return done
}

func (tr sessionTransport) login(t *testing.T, c *Client, name string) {
	t.Helper()
	done := pollSession(t.Context(), c, name)
	tr.next(t, tokenPath).respond(http.StatusOK, fmt.Sprintf(`{"access_token":"access-%s","refresh_token":"refresh-%s"}`, name, name))
	r := tr.next(t, accountsPath)
	if auth := r.Header.Get("Authorization"); auth != "Bearer access-"+name {
		t.Fatalf("Authorization = %q for account %s", auth, name)
	}
	r.respond(http.StatusOK, fmt.Sprintf(`{"accountItem":{"accountName":{"simpleText":%q}}}`, name))
	if err := <-done; err != nil {
		t.Fatalf("login %s: %v", name, err)
	}
}

func checkSession(t *testing.T, c *Client, name string) {
	t.Helper()
	if name == "" {
		if _, err := os.Stat(c.sessionPath()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat session after logout = %v, want file removed", err)
		}
	}
	check := func(label string, client *Client) {
		t.Helper()
		if got := client.HasSession(); got != (name != "") {
			t.Errorf("%s HasSession() = %t, want %t", label, got, name != "")
		}
		if got := client.CurrentAccount(); got != (Account{Name: name}) {
			t.Errorf("%s CurrentAccount() = %+v, want %q", label, got, name)
		}
		if name != "" {
			tok := client.session.OAuth
			if tok == nil || tok.AccessToken != "access-"+name || tok.RefreshToken != "refresh-"+name {
				t.Errorf("%s OAuth tokens do not match account %s", label, name)
			}
		}
	}
	check("live", c)
	check("reloaded", New(c.cfg))
}

func TestSessionRefreshAfterLogout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		relogin bool
		status  int
		body    string
	}{
		{"success", false, http.StatusOK, `{"access_token":"refreshed-A"}`},
		{"invalid_grant_after_relogin", true, http.StatusBadRequest, `{"error":"invalid_grant"}`},
		{"unauthorized_client_after_relogin", true, http.StatusBadRequest, `{"error":"unauthorized_client"}`},
		{"success_after_relogin", true, http.StatusOK, `{"access_token":"refreshed-A"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, tr := newSessionTestClient(t)
			tr.login(t, c, "A")
			done := make(chan error, 1)
			go func() {
				_, err := c.ensureAccessToken(t.Context(), true)
				done <- err
			}()
			refresh := tr.next(t, tokenPath)
			if err := c.Logout(); err != nil {
				t.Fatal(err)
			}
			want := ""
			if tc.relogin {
				tr.login(t, c, "B")
				want = "B"
			}
			refresh.respond(tc.status, tc.body)
			if err := <-done; !errors.Is(err, ErrNeedLogin) {
				t.Errorf("refresh error = %v, want ErrNeedLogin", err)
			}
			checkSession(t, c, want)
		})
	}
}

func TestSessionAccountAfterLogout(t *testing.T) {
	for _, tc := range []struct {
		name, nextAccount string
		status            int
	}{
		{"profile", "", http.StatusOK},
		{"unauthorized_after_relogin", "B", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, tr := newSessionTestClient(t)
			tr.login(t, c, "A")
			done := make(chan error, 1)
			go func() {
				_, err := c.Account(t.Context())
				done <- err
			}()
			profile := tr.next(t, accountsPath)
			if err := c.Logout(); err != nil {
				t.Fatal(err)
			}
			if tc.nextAccount != "" {
				tr.login(t, c, tc.nextAccount)
			}
			profile.respond(tc.status, `{"accountItem":{"accountName":{"simpleText":"A"}}}`)
			select {
			case r := <-tr:
				t.Fatalf("stale account lookup retried %s", r.URL.Path)
			case err := <-done:
				if !errors.Is(err, ErrNeedLogin) {
					t.Errorf("Account error = %v, want ErrNeedLogin", err)
				}
			}
			checkSession(t, c, tc.nextAccount)
		})
	}
}

func TestSessionDeviceLoginAfterLogout(t *testing.T) {
	for _, stage := range []string{"token", "profile"} {
		t.Run(stage, func(t *testing.T) {
			c, tr := newSessionTestClient(t)
			done := pollSession(t.Context(), c, "A")
			req := tr.next(t, tokenPath)
			body := `{"access_token":"access-A","refresh_token":"refresh-A"}`
			if stage == "profile" {
				req.respond(http.StatusOK, body)
				req = tr.next(t, accountsPath)
				body = `{"accountItem":{"accountName":{"simpleText":"A"}}}`
			}
			if err := c.Logout(); err != nil {
				t.Fatal(err)
			}
			req.respond(http.StatusOK, body)
			if err := <-done; !errors.Is(err, ErrNeedLogin) {
				t.Errorf("PollDeviceLogin error = %v, want ErrNeedLogin", err)
			}
			checkSession(t, c, "")
		})
	}
}
