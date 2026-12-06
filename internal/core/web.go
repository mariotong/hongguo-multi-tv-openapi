package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"douyin/internal/dy"
)

// Each platform's page, where a script gets the site's signing.
var webHome = map[string]string{
	"douyin": "https://www.douyin.com/?recommend=1",
	"tiktok": "https://www.tiktok.com/explore",
}

// Web is a Douyin or TikTok page (dy.Web) for platform: the paired
// desktop's when it answers, else the TV's own WebView over the native
// bridge, else ErrNeedCompanion.
func (e *env) Web(platform string) dy.Web { return &brokerWeb{e: e, platform: platform} }

type brokerWeb struct {
	e        *env
	platform string
	pageURL  string // the last Load's, where Eval runs
}

const webEvalTimeout = 20 * time.Second

func (w *brokerWeb) page() string {
	if w.pageURL != "" {
		return w.pageURL
	}
	return webHome[w.platform]
}

func (w *brokerWeb) run(ctx context.Context, op, js string) (WebResult, error) {
	if o := w.e.companion(); o != nil {
		r, err := o.WebEval(ctx, w.platform, op, w.page(), js)
		if err == nil || w.desktopOnly() {
			return r, err
		}
		if !w.e.bridge.Connected() {
			return WebResult{}, err
		}
	}
	if w.desktopOnly() {
		return WebResult{}, ErrNeedCompanion("电脑伴侣离线：抖音的操作要在电脑上的 MyDouyin 打开时进行")
	}
	// On an OpenAPI server (exposeMediaHTTP), never offload desktop pages onto a
	// remote TV's WebView; instead run on-demand server-side headless Chromium
	// when installed (idle auto-reclaimed after 90 s).
	if w.e.exposeMediaHTTP {
		if hp := w.e.headlessPool(); hp != nil && hp.available() {
			proxyURL := ""
			if w.platform == "tiktok" || w.platform == "youtube" {
				proxyURL = strings.TrimSpace(w.e.settings.Get().ProxyURL)
			}
			return hp.get(w.e.profileDirFor(w.platform), w.platform, proxyURL).run(ctx, op, w.page(), js)
		}
		return WebResult{}, ErrNeedCompanion("服务端未启用无头浏览器，请在「设置 → 账号」完成网页登录或导入 Cookie")
	}
	if !w.e.bridge.Connected() {
		return WebResult{}, ErrNeedCompanion("此操作需要在「设置 → 账号」完成网页登录，或在手机扫码助手导入 Cookie")
	}
	return bridgeEval(ctx, w.e.bridge, w.page(), js, false)
}

// desktopOnly is Douyin with a desktop paired: its login came from the
// desktop, and a second Douyin page on it renews the device's signing keys,
// which logs the session out everywhere (dy.Web); its scripts run only on
// the desktop's page.
func (w *brokerWeb) desktopOnly() bool {
	return w.platform == "douyin" && w.e.paired != nil && w.e.paired()
}

// bridgeEval runs js, the body of an async function, in the TV's WebView at
// pageURL. The script the app evaluates resolves to the JSON of what the
// body returns; the app awaits it and answers it as result.value. A blank
// page is an empty document at pageURL's origin, fetched from nowhere: the
// WebView reaches the network without the proxy the core uses (#142).
func bridgeEval(ctx context.Context, b *bridge, pageURL, js string, blank bool) (WebResult, error) {
	wrapped := "(async () => { " + js + "\n})().then(v => JSON.stringify(v === undefined ? null : v))"
	timeout := webEvalTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = time.Until(dl)
	}
	raw, err := b.Call(ctx, "webview.eval", map[string]any{
		"url": pageURL, "js": wrapped, "timeoutMs": timeout.Milliseconds(), "blank": blank,
	})
	if err != nil {
		return WebResult{}, err
	}
	var res struct {
		Value   json.RawMessage `json:"value"`
		Cookies json.RawMessage `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return WebResult{}, err
	}
	out := WebResult{Value: unquoteJSON(res.Value), Cookies: parseBridgeCookies(res.Cookies, pageURL)}
	return out, nil
}

// unquoteJSON reads a value the app may have answered as the JSON text
// itself or as a string holding it.
func unquoteJSON(v json.RawMessage) []byte {
	var s string
	if json.Unmarshal(v, &s) == nil {
		return []byte(s)
	}
	return v
}

// parseBridgeCookies reads the page's cookies as objects or as a Cookie
// header ("a=1; b=2"), which is all Android's CookieManager gives.
func parseBridgeCookies(raw json.RawMessage, pageURL string) []webCookie {
	if len(raw) == 0 {
		return nil
	}
	var cs []webCookie
	if json.Unmarshal(raw, &cs) == nil {
		return cs
	}
	var header string
	if json.Unmarshal(raw, &header) != nil {
		var list []string
		if json.Unmarshal(raw, &list) != nil {
			return nil
		}
		header = strings.Join(list, "; ")
	}
	domain := cookieDomain(pageURL)
	for _, part := range strings.Split(header, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && k != "" {
			cs = append(cs, webCookie{Name: k, Value: v, Domain: domain, Path: "/"})
		}
	}
	return cs
}

func cookieDomain(pageURL string) string {
	switch {
	case strings.Contains(pageURL, "tiktok.com"):
		return ".tiktok.com"
	case strings.Contains(pageURL, "douyin.com"):
		return ".douyin.com"
	}
	return ""
}

func (w *brokerWeb) Eval(ctx context.Context, js string) ([]byte, error) {
	r, err := w.run(ctx, "eval", js)
	if err != nil {
		return nil, err
	}
	return r.Value, nil
}

func (w *brokerWeb) Load(ctx context.Context, u string, layout bool) error {
	w.pageURL = u
	_, err := w.run(ctx, "load", "return true")
	return err
}

func (w *brokerWeb) Cookies() ([]dy.Cookie, error) {
	ctx, cancel := context.WithTimeout(context.Background(), webEvalTimeout)
	defer cancel()
	r, err := w.run(ctx, "cookies", "return null")
	if err != nil {
		return nil, err
	}
	if len(r.Cookies) == 0 {
		return nil, errors.New("网页没有登录 Cookie")
	}
	out := make([]dy.Cookie, 0, len(r.Cookies))
	for _, c := range r.Cookies {
		out = append(out, dy.Cookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path})
	}
	return out, nil
}
