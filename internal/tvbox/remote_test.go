package tvbox

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRemoteLibraryScheme(t *testing.T) {
	t.Parallel()
	const host = "nas.example"
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	for _, lib := range []RemoteLibrary{
		{Name: "login", Kind: RemoteOpenList, Username: "user", Password: "pass"},
		{Name: "token", Kind: RemoteOpenList, Token: "token"},
		{Name: "webdav", Kind: RemoteWebDAV, Username: "user", Password: "pass"},
	} {
		for _, tc := range []struct {
			name, scheme string
			err          error
			cached       bool
		}{
			{"certificate", "https", certErr, false},
			{"reset", "https", syscall.ECONNRESET, false},
			{"cached HTTP", "https", nil, true},
			{"explicit HTTP", "http", nil, false},
		} {
			t.Run(lib.Name+"/"+tc.name, func(t *testing.T) {
				c := newTestClient()
				var calls []string
				c.api.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Body != nil {
						defer r.Body.Close()
					}
					calls = append(calls, r.Method+" "+r.URL.String())
					var body string
					switch r.URL.Path {
					case "/sub.json":
						if r.URL.Scheme == "https" {
							return nil, syscall.ECONNRESET
						}
						body = `{"sites":[{"key":"cms","name":"CMS","type":1,"api":"/cms"}]}`
					case "/api/auth/login":
						var login map[string]string
						if err := json.NewDecoder(r.Body).Decode(&login); err != nil {
							t.Fatal(err)
						}
						if login["username"] != "user" || login["password"] != "pass" || r.Header.Get("Authorization") != "" {
							t.Error("expected credentials in the login body")
						}
						body = `{"code":200,"data":{"token":"token"}}`
					case "/api/fs/list":
						if r.Header.Get("Authorization") != "token" {
							t.Error("missing OpenList token")
						}
						body = `{"code":200,"data":{"content":[]}}`
					case "/":
						if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
							t.Error("missing WebDAV credentials")
						}
						body = `<multistatus xmlns="DAV:"/>`
					}
					if r.URL.Scheme == "https" && tc.err != nil {
						return nil, tc.err
					}
					return &http.Response{Request: r, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})

				if tc.cached {
					// An anonymous source and a remote library can share a host.
					for range 2 {
						if _, err := c.LoadConfig(t.Context(), "https://"+host+"/sub.json", ""); err != nil {
							t.Fatal(err)
						}
					}
					getHTTP := "GET http://" + host + "/sub.json"
					want := []string{"GET https://" + host + "/sub.json", getHTTP, getHTTP}
					if !slices.Equal(calls, want) || !c.prefersHTTP(host) {
						t.Fatalf("anonymous fallback: calls = %v, cached = %t", calls, c.prefersHTTP(host))
					}
					calls = nil
				}
				preferences := maps.Clone(c.httpPreferred)
				library := lib
				library.BaseURL = tc.scheme + "://" + host
				_, err := c.BrowseRemote(t.Context(), library, "")
				if !errors.Is(err, tc.err) {
					t.Errorf("BrowseRemote error = %v, want %v", err, tc.err)
				}
				var want []string
				if lib.Kind == RemoteWebDAV {
					want = []string{"PROPFIND " + library.BaseURL + "/"}
				} else {
					if lib.Username != "" {
						want = append(want, "POST "+library.BaseURL+"/api/auth/login")
					}
					if lib.Token != "" || tc.err == nil {
						want = append(want, "POST "+library.BaseURL+"/api/fs/list")
					}
				}
				if !slices.Equal(calls, want) {
					t.Errorf("requests = %v, want %v", calls, want)
				}
				if !maps.Equal(c.httpPreferred, preferences) {
					t.Errorf("HTTP preferences = %v, want %v", c.httpPreferred, preferences)
				}
			})
		}
	}
}

func TestRemoteLibraryHTTPSRedirect(t *testing.T) {
	t.Parallel()
	c := newTestClient()
	var calls []string
	c.api.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls = append(calls, r.URL.String())
		if r.URL.Scheme == "http" {
			return nil, errors.New("unexpected HTTP request")
		}
		location := "/login"
		if r.URL.Path == "/login" {
			location = "http://nas.example/cleartext"
		}
		return &http.Response{
			Request: r, StatusCode: http.StatusTemporaryRedirect,
			Header: http.Header{"Location": {location}}, Body: http.NoBody,
		}, nil
	})
	lib := RemoteLibrary{Kind: RemoteOpenList, BaseURL: "https://nas.example", Username: "user", Password: "pass"}
	_, err := c.BrowseRemote(t.Context(), lib, "")
	want := []string{lib.BaseURL + "/api/auth/login", lib.BaseURL + "/login"}
	if err == nil || !slices.Equal(calls, want) {
		t.Fatalf("HTTPS login redirect: calls = %v, err = %v", calls, err)
	}
}

func TestSubtitleCredentialsKeepHTTPS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, url string
		headers   map[string]string
	}{
		{"WebDAV", "https://nas.example/sub.srt", map[string]string{"Authorization": "Basic dTpw"}},
		{"cookie", "https://nas.example/sub.srt", map[string]string{" cookie ": "session=test"}},
		{"proxy", "https://nas.example/sub.srt", map[string]string{"Proxy-Authorization": "Basic dTpw"}},
		{"userinfo", "https://user:pass@nas.example/sub.srt", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient()
			c.httpPreferred = map[string]time.Time{"nas.example": time.Now().Add(time.Hour)}
			var schemes []string
			c.api.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				schemes = append(schemes, r.URL.Scheme)
				return nil, syscall.ECONNRESET
			})
			_, err := c.FetchSubtitle(t.Context(), SubtitleTrack{URL: tc.url}, tc.headers)
			if !errors.Is(err, syscall.ECONNRESET) || !slices.Equal(schemes, []string{"https"}) {
				t.Fatalf("FetchSubtitle: schemes = %v, err = %v", schemes, err)
			}
		})
	}
}
