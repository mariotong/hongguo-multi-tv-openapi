package tiktok

import (
	"net/http"
	"net/url"

	"douyin/internal/netproxy"
)

// ParseProxy validates an optional proxy URL for overseas requests.
func ParseProxy(raw string) (*url.URL, error) {
	return netproxy.Parse(raw)
}

// SetProxy sets the proxy TikTok's requests go through; "" reverts to auto-detection.
func (c *Client) SetProxy(raw string) error {
	u, err := netproxy.Parse(raw)
	if err != nil {
		return err
	}
	c.proxy.Store(u)
	if tr, ok := c.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

func (c *Client) proxyFor(r *http.Request) (*url.URL, error) {
	if u := c.proxy.Load(); u != nil {
		return u, nil
	}
	var res netproxy.Resolver
	return res.Proxy(r)
}

func newTransport(proxy func(*http.Request) (*url.URL, error)) *http.Transport {
	return netproxy.NewTransport(proxy)
}
