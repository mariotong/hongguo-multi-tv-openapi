package netproxy

import (
	"net/http"
	"testing"
)

func TestProxySystemAndResolver(t *testing.T) {
	mac := ParseScutil(`<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
  }
  HTTPEnable : 1
  HTTPPort : 10808
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 10809
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 0
  SOCKSPort : 1080
  SOCKSProxy : 127.0.0.1
}`)
	for scheme, want := range map[string]string{"https": "http://127.0.0.1:10809", "http": "http://127.0.0.1:10808"} {
		if got := mac.pick(scheme); got == nil || got.String() != want {
			t.Fatalf("macOS %s proxy = %v, want %s", scheme, got, want)
		}
	}
	if got := ParseScutil("  SOCKSEnable : 1\n  SOCKSProxy : ::1\n  SOCKSPort : 1080\n").pick("https"); got == nil || got.String() != "socks5://[::1]:1080" {
		t.Fatalf("macOS SOCKS-only proxy = %v", got)
	}
	if got := ParseScutil("  HTTPEnable : 0\n  HTTPProxy : 127.0.0.1\n  HTTPPort : 8080\n").pick("http"); got != nil {
		t.Fatalf("a proxy switched off was taken: %v", got)
	}

	if got := ParseWinServer("127.0.0.1:7890").pick("https"); got == nil || got.String() != "http://127.0.0.1:7890" {
		t.Fatalf("Windows proxy for all = %v", got)
	}
	win := ParseWinServer("http=127.0.0.1:7890;https=127.0.0.1:7891;socks=127.0.0.1:7892")
	if got := win.pick("https"); got == nil || got.String() != "http://127.0.0.1:7891" {
		t.Fatalf("Windows https proxy = %v", got)
	}
	if got := ParseWinServer("socks=127.0.0.1:7892").pick("https"); got == nil || got.String() != "socks5://127.0.0.1:7892" {
		t.Fatalf("Windows SOCKS-only proxy = %v", got)
	}

	var r Resolver
	if err := r.Set("ftp://127.0.0.1:21"); err == nil {
		t.Fatal("accepted an ftp proxy")
	}
	if err := r.Set("socks5://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://www.youtube.com/", nil)
	if got, _ := r.Proxy(req); got == nil || got.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("explicit proxy not taken: %v", got)
	}
}

// Android reports its system proxy at run time: it wins over what the OS
// commands read, an explicit setting wins over it, and "" clears it.
func TestRuntimeSystemProxy(t *testing.T) {
	t.Cleanup(func() { SetRuntimeSystemProxy("") })
	if err := SetRuntimeSystemProxy("ftp://x"); err == nil {
		t.Fatal("an ftp proxy was accepted")
	}
	if err := SetRuntimeSystemProxy("http://192.168.1.2:7890"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://www.youtube.com/", nil)
	var r Resolver
	if u, _ := r.Proxy(req); u == nil || u.Host != "192.168.1.2:7890" {
		t.Fatalf("runtime proxy = %v", u)
	}
	r.Set("socks5://10.0.0.1:1080")
	if u, _ := r.Proxy(req); u == nil || u.Host != "10.0.0.1:1080" {
		t.Fatalf("explicit proxy = %v", u)
	}
	SetRuntimeSystemProxy("")
	if u := System("https"); u != nil && u.Host == "192.168.1.2:7890" {
		t.Fatal("clearing left the runtime proxy")
	}
}
