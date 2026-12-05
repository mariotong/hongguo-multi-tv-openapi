package rr

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDecryptResponseQuotedWrapped(t *testing.T) {
	plain := `{"code":"0000","data":{"a":1}}`
	enc := encryptECBForTest(t, []byte(plain))
	wrapped := []byte(" \"" + enc[:10] + "\r\n" + enc[10:20] + " \t" + enc[20:] + "\"\n")
	orig := bytes.Clone(wrapped)
	got, err := DecryptResponse(wrapped)
	if err != nil || string(got) != plain {
		t.Fatalf("DecryptResponse = %q, %v", got, err)
	}
	if !bytes.Equal(wrapped, orig) {
		t.Fatalf("DecryptResponse changed its input")
	}
}

func TestCanceledPlayWaitReturnsSlot(t *testing.T) {
	now := time.Unix(1000, 0)
	c := &Client{playMinGap: time.Hour, nowFn: func() time.Time { return now }}
	if err := c.waitPlaySlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.waitPlaySlot(ctx); err == nil {
		t.Fatal("canceled wait returned nil")
	}
	if want := now.Add(time.Hour); !c.nextPlayAt.Equal(want) {
		t.Fatalf("nextPlayAt = %v, want %v", c.nextPlayAt, want)
	}
}

func TestProfileExpiryKeepsNewerLogin(t *testing.T) {
	var c *Client
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A QR login completes while the old token's check is in flight.
		c.saveAuth("tok-new", Account{Nickname: "新"})
		_, _ = io.WriteString(w, `{"code":"1024","msg":"未登录","data":null}`)
	}))
	defer srv.Close()
	c = New(Config{APIBase: srv.URL, ProfileDir: t.TempDir(), Direct: true})
	c.saveAuth("tok-old", Account{})
	if _, ok, err := c.Profile(context.Background()); ok || err != nil {
		t.Fatalf("Profile ok=%v err=%v", ok, err)
	}
	if !c.LoggedIn() || c.CurrentAccount().Nickname != "新" {
		t.Fatalf("newer login was cleared: %+v", c.CurrentAccount())
	}
}
