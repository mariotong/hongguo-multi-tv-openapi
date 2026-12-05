// Package netproxy resolves the proxy used by overseas platforms (TikTok and
// YouTube): an explicit setting if configured, otherwise the OS system proxy
// (macOS scutil, Windows Internet Settings), otherwise HTTP(S)_PROXY env vars.
package netproxy

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// Parse validates an optional proxy setting: "" clears the override; otherwise
// an http, https, socks5, or socks5h URL with a host is required.
func Parse(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("代理地址 %q 无效", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	}
	return nil, fmt.Errorf("不支持 %s 代理，请用 http:// 或 socks5://", u.Scheme)
}

// Resolver supplies an http.Transport.Proxy function backed by an atomic
// user override that falls back to system and environment proxies.
type Resolver struct {
	override atomic.Pointer[url.URL]
}

// Set updates the explicit proxy override; "" reverts to auto-detection.
func (r *Resolver) Set(raw string) error {
	u, err := Parse(raw)
	if err != nil {
		return err
	}
	r.override.Store(u)
	return nil
}

// Proxy returns the proxy URL for req.
func (r *Resolver) Proxy(req *http.Request) (*url.URL, error) {
	if r != nil {
		if u := r.override.Load(); u != nil {
			return u, nil
		}
	}
	if u := System(req.URL.Scheme); u != nil {
		return u, nil
	}
	return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
}

// NewTransport builds an http.Transport tuned for API and media traffic over r.
func NewTransport(proxyFn func(*http.Request) (*url.URL, error)) *http.Transport {
	return &http.Transport{
		Proxy: proxyFn,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
	}
}

type systemProxies struct {
	http, https, socks *url.URL
}

func (s systemProxies) pick(scheme string) *url.URL {
	if scheme == "https" && s.https != nil {
		return s.https
	}
	if scheme == "http" && s.http != nil {
		return s.http
	}
	return s.socks
}

const systemProxyTTL = 5 * time.Second

var sysProxy struct {
	sync.Mutex
	at time.Time
	s  systemProxies
}

// runtimeSystem is the system proxy a host process reports at run time
// (Android's ConnectivityManager), which no OS command here can read.
var runtimeSystem atomic.Pointer[url.URL]

// SetRuntimeSystemProxy sets the system proxy the host reports; "" clears
// it, falling back to the OS settings. It wins over the OS settings but not
// over a Resolver's explicit override.
func SetRuntimeSystemProxy(raw string) error {
	u, err := Parse(raw)
	if err != nil {
		return err
	}
	runtimeSystem.Store(u)
	return nil
}

// System returns the OS-configured proxy for scheme ("http" or "https"), cached
// for 5 seconds so system proxy toggles take effect promptly.
func System(scheme string) *url.URL {
	if u := runtimeSystem.Load(); u != nil {
		return u
	}
	sysProxy.Lock()
	defer sysProxy.Unlock()
	if time.Since(sysProxy.at) > systemProxyTTL {
		sysProxy.s, sysProxy.at = readSystemProxies(), time.Now()
	}
	return sysProxy.s.pick(scheme)
}

// ParseScutil parses `scutil --proxy` output on macOS.
func ParseScutil(out string) systemProxies {
	kv := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), " : ")
		if ok {
			kv[k] = strings.TrimSpace(v)
		}
	}
	at := func(kind, scheme string) *url.URL {
		host, port := kv[kind+"Proxy"], kv[kind+"Port"]
		if kv[kind+"Enable"] != "1" || host == "" || port == "" {
			return nil
		}
		return &url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port)}
	}
	return systemProxies{http: at("HTTP", "http"), https: at("HTTPS", "http"), socks: at("SOCKS", "socks5")}
}

// ParseWinServer parses Windows Internet Settings ProxyServer strings.
func ParseWinServer(server string) systemProxies {
	var s systemProxies
	at := func(scheme, addr string) *url.URL {
		addr = strings.TrimSpace(addr)
		if i := strings.Index(addr, "://"); i >= 0 {
			addr = addr[i+3:]
		}
		if addr == "" {
			return nil
		}
		return &url.URL{Scheme: scheme, Host: addr}
	}
	if !strings.Contains(server, "=") {
		u := at("http", server)
		return systemProxies{http: u, https: u}
	}
	for _, part := range strings.Split(server, ";") {
		k, v, _ := strings.Cut(part, "=")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "http":
			s.http = at("http", v)
		case "https":
			s.https = at("http", v)
		case "socks":
			s.socks = at("socks5", v)
		}
	}
	return s
}
