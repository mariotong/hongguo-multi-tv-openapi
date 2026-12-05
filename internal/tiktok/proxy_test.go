package tiktok

import (
	"net/http"
	"testing"
)

func TestClientProxySetting(t *testing.T) {
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetProxy("ftp://127.0.0.1:21"); err == nil {
		t.Fatal("accepted an ftp proxy")
	}
	if err := c.SetProxy("socks5://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://www.tiktok.com/", nil)
	if got, _ := c.proxyFor(req); got == nil || got.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("proxy set in the settings not taken: %v", got)
	}
}
