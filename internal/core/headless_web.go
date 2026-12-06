package core

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"douyin/internal/dy"
)

const (
	headlessIdleTTL = 90 * time.Second
	headlessUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// findHeadlessChrome locates a headless Chromium / chrome-headless-shell binary.
func findHeadlessChrome() string {
	if p := strings.TrimSpace(os.Getenv("MULTI_TV_CHROME_BIN")); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		for _, rel := range []string{
			filepath.Join(exeDir, "chrome-headless-shell", "chrome-headless-shell"),
			filepath.Join(exeDir, "chrome-headless-shell"),
		} {
			if st, err := os.Stat(rel); err == nil && !st.IsDir() {
				return rel
			}
		}
	}
	for _, name := range []string{
		"chrome-headless-shell",
		"chromium",
		"chromium-browser",
		"google-chrome",
		"google-chrome-stable",
	} {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}

type headlessPool struct {
	mu       sync.Mutex
	browsers map[string]*headlessBrowser
}

func newHeadlessPool() *headlessPool {
	return &headlessPool{browsers: map[string]*headlessBrowser{}}
}

func (p *headlessPool) available() bool {
	return findHeadlessChrome() != ""
}

func (p *headlessPool) get(profileDir, platform, proxyURL string) *headlessBrowser {
	key := profileDir + "|" + platform
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := p.browsers[key]; ok {
		b.setProxy(proxyURL)
		return b
	}
	b := &headlessBrowser{
		profileDir: profileDir,
		platform:   platform,
		proxyURL:   proxyURL,
	}
	p.browsers[key] = b
	return b
}

func (p *headlessPool) reset(profileDir, platform string, wipeProfile bool) {
	key := profileDir + "|" + platform
	p.mu.Lock()
	b := p.browsers[key]
	p.mu.Unlock()
	if b != nil {
		b.reset(wipeProfile)
	} else if wipeProfile && profileDir != "" {
		_ = os.RemoveAll(filepath.Join(profileDir, "headless-"+platform))
	}
}

func (p *headlessPool) closeAll() {
	p.mu.Lock()
	list := make([]*headlessBrowser, 0, len(p.browsers))
	for _, b := range p.browsers {
		list = append(list, b)
	}
	clear(p.browsers)
	p.mu.Unlock()
	for _, b := range list {
		b.close()
	}
}

type cdpReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type cdpConn struct {
	ws      *websocket.Conn
	seq     atomic.Int64
	closed  atomic.Bool
	onEvent func(method string, params json.RawMessage)
	mu      sync.Mutex
	pending map[int64]chan cdpReply
}

func dialCDP(ctx context.Context, wsURL string, onEvent func(string, json.RawMessage)) (*cdpConn, error) {
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(16 << 20)
	c := &cdpConn{
		ws:      ws,
		onEvent: onEvent,
		pending: map[int64]chan cdpReply{},
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) readLoop() {
	defer func() {
		c.closed.Store(true)
		c.mu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()
	for {
		_, data, err := c.ws.Read(context.Background())
		if err != nil {
			return
		}
		var env struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		if env.ID == 0 {
			if env.Method != "" && c.onEvent != nil {
				go c.onEvent(env.Method, env.Params)
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[env.ID]
		delete(c.pending, env.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- cdpReply{Result: env.Result, Error: env.Error}
		}
	}
}

func (c *cdpConn) call(ctx context.Context, method string, params any, out any) error {
	if c.closed.Load() {
		return errors.New("cdp connection closed")
	}
	id := c.seq.Add(1)
	ch := make(chan cdpReply, 1)
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return errors.New("cdp connection closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	if err := c.ws.Write(ctx, websocket.MessageText, payload); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case rep, ok := <-ch:
		if !ok {
			return errors.New("cdp connection closed while waiting for " + method)
		}
		if rep.Error != nil {
			return fmt.Errorf("cdp %s: %s", method, rep.Error.Message)
		}
		if out != nil && len(rep.Result) > 0 {
			return json.Unmarshal(rep.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *cdpConn) close() {
	c.closed.Store(true)
	_ = c.ws.CloseNow()
}

type headlessBrowser struct {
	profileDir string
	platform   string

	mu            sync.Mutex
	proxyURL      string
	cmd           *exec.Cmd
	cdp           *cdpConn
	currentURL    string
	cookieModTime time.Time
	idleTimer     *time.Timer

	webcastMu     sync.Mutex
	webcastReqIDs map[string]bool
	webcastPages  []string

	qrMu      sync.Mutex
	qrReqKind map[string]string
	qrURL     string
	qrToken   string
	qrStatus  string
}

func (b *headlessBrowser) setProxy(raw string) {
	raw = strings.TrimSpace(raw)
	b.mu.Lock()
	if b.proxyURL != raw {
		b.proxyURL = raw
		b.stopLocked()
	}
	b.mu.Unlock()
}

func (b *headlessBrowser) run(ctx context.Context, op, pageURL, js string) (WebResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.armIdleTimerLocked()

	// Avoid cold-starting and loading default pageURL just to ask where an unstarted browser is.
	if b.cmd == nil && op == "eval" && (js == "return location.href" || js == "return location.pathname") {
		return WebResult{Value: []byte(`""`)}, nil
	}

	if err := b.ensurePageLocked(ctx, pageURL, op == "load"); err != nil {
		b.stopLocked()
		return WebResult{}, err
	}

	switch op {
	case "load":
		cookies, _ := b.readCookiesLocked(ctx, pageURL)
		return WebResult{Value: []byte("true"), Cookies: cookies}, nil
	case "cookies":
		cookies, err := b.readCookiesLocked(ctx, pageURL)
		if err != nil {
			return WebResult{}, err
		}
		return WebResult{Value: []byte("null"), Cookies: cookies}, nil
	default:
		val, err := b.evalJSLocked(ctx, js)
		if err != nil {
			return WebResult{}, err
		}
		cookies, _ := b.readCookiesLocked(ctx, pageURL)
		return WebResult{Value: val, Cookies: cookies}, nil
	}
}

func (b *headlessBrowser) ensurePageLocked(ctx context.Context, targetURL string, forceReload bool) error {
	if b.cdp == nil || b.cdp.closed.Load() || b.cmd == nil {
		b.stopLocked()
		if err := b.launchLocked(ctx); err != nil {
			return err
		}
	}

	cookieChanged, err := b.syncDiskCookiesLocked(ctx)
	if err != nil {
		return err
	}

	needNav := forceReload || cookieChanged || !sameOriginURL(b.currentURL, targetURL)
	if !needNav {
		return nil
	}
	b.webcastMu.Lock()
	b.webcastReqIDs = map[string]bool{}
	b.webcastPages = nil
	b.webcastMu.Unlock()
	if err := b.cdp.call(ctx, "Page.navigate", map[string]any{"url": targetURL}, nil); err != nil {
		return err
	}
	b.currentURL = targetURL

	deadline := time.Now().Add(14 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := b.evalJSLocked(ctx, "return document.readyState")
		if err == nil {
			var state string
			if json.Unmarshal(raw, &state) == nil && (state == "complete" || state == "interactive") {
				break
			}
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Give Douyin's security SDK (bd-ticket-guard / webmssdk) a brief settle window after navigation.
	select {
	case <-time.After(1200 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (b *headlessBrowser) launchLocked(ctx context.Context) error {
	bin := findHeadlessChrome()
	if bin == "" {
		return ErrNeedCompanion("服务端未安装无头浏览器（chrome-headless-shell / chromium），无法代签抖音写操作")
	}
	userDataDir := filepath.Join(b.profileDir, "headless-"+b.platform)
	if err := os.MkdirAll(userDataDir, 0o700); err != nil {
		return err
	}
	// Clean up stale SingletonLock left behind if a previous process crashed.
	_ = os.Remove(filepath.Join(userDataDir, "SingletonLock"))
	_ = os.Remove(filepath.Join(userDataDir, "SingletonCookie"))
	_ = os.Remove(filepath.Join(userDataDir, "SingletonSocket"))

	lang := "zh-CN"
	if b.platform == "tiktok" || b.platform == "youtube" {
		lang = "en-US"
	}
	args := []string{
		"--headless",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-default-apps",
		"--disable-sync",
		"--disable-translate",
		"--mute-audio",
		"--no-first-run",
		"--no-zygote",
		"--renderer-process-limit=1",
		"--js-flags=--max-old-space-size=128",
		"--blink-settings=imagesEnabled=false",
		"--window-size=1280,800",
		"--lang=" + lang,
		"--user-agent=" + headlessUA,
		"--user-data-dir=" + userDataDir,
		"--remote-debugging-port=0",
	}
	if b.proxyURL != "" {
		args = append(args, "--proxy-server="+b.proxyURL)
	}
	args = append(args, "about:blank")

	cmd := exec.Command(bin, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动无头浏览器失败：%w", err)
	}

	wsCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if idx := strings.Index(line, "ws://127.0.0.1:"); idx >= 0 {
				select {
				case wsCh <- strings.TrimSpace(line[idx:]):
				default:
				}
			}
		}
		_, _ = io.Copy(io.Discard, stderr)
	}()

	var browserWS string
	select {
	case browserWS = <-wsCh:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return errors.New("等待无头浏览器 DevTools 端口超时")
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return ctx.Err()
	}

	u, err := url.Parse(browserWS)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	httpBase := "http://" + u.Host

	pageWS, err := waitPageDebuggerURL(ctx, httpBase)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}

	var cdpRef atomic.Pointer[cdpConn]
	cdp, err := dialCDP(ctx, pageWS, func(method string, params json.RawMessage) {
		b.handleCDPEvent(cdpRef.Load(), method, params)
	})
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	cdpRef.Store(cdp)

	b.cmd = cmd
	b.cdp = cdp
	b.currentURL = "about:blank"
	b.cookieModTime = time.Time{}

	_ = cdp.call(ctx, "Page.enable", map[string]any{}, nil)
	_ = cdp.call(ctx, "Runtime.enable", map[string]any{}, nil)
	_ = cdp.call(ctx, "Network.enable", map[string]any{
		"maxResourceBufferSize": 10 << 20,
		"maxTotalBufferSize":    20 << 20,
	}, nil)
	_ = cdp.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `Object.defineProperty(navigator, 'webdriver', { get: () => undefined });`,
	}, nil)
	return nil
}

func waitPageDebuggerURL(ctx context.Context, httpBase string) (string, error) {
	hc := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpBase+"/json/list", nil)
		if resp, err := hc.Do(req); err == nil {
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&targets)
			resp.Body.Close()
			for _, t := range targets {
				if t.Type == "page" && t.WebSocketDebuggerURL != "" {
					return t.WebSocketDebuggerURL, nil
				}
			}
		}
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, httpBase+"/json/new?about:blank", nil)
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var created struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.WebSocketDebuggerURL == "" {
		return "", errors.New("无头浏览器未能创建页面 Target")
	}
	return created.WebSocketDebuggerURL, nil
}

func (b *headlessBrowser) syncDiskCookiesLocked(ctx context.Context) (bool, error) {
	if b.profileDir == "" {
		return false, nil
	}
	cookiePath := filepath.Join(b.profileDir, "cookies.json")
	st, err := os.Stat(cookiePath)
	if err != nil {
		return false, nil
	}
	if !b.cookieModTime.IsZero() && st.ModTime().Equal(b.cookieModTime) {
		return false, nil
	}
	raw, err := os.ReadFile(cookiePath)
	if err != nil {
		return false, nil
	}
	var cs []dy.Cookie
	if json.Unmarshal(raw, &cs) != nil || len(cs) == 0 {
		return false, nil
	}
	defaultDomain := ".douyin.com"
	switch b.platform {
	case "tiktok":
		defaultDomain = ".tiktok.com"
	case "youtube":
		defaultDomain = ".youtube.com"
	}
	cdpCookies := make([]map[string]any, 0, len(cs))
	for _, ck := range cs {
		if ck.Name == "" || ck.Value == "" {
			continue
		}
		dom := strings.TrimSpace(ck.Domain)
		if dom == "" {
			dom = defaultDomain
		}
		path := ck.Path
		if path == "" {
			path = "/"
		}
		item := map[string]any{
			"name":     ck.Name,
			"value":    ck.Value,
			"domain":   dom,
			"path":     path,
			"secure":   ck.Secure || strings.HasPrefix(dom, "."),
			"httpOnly": ck.HTTPOnly,
		}
		if ck.Expires > 0 {
			item["expires"] = float64(ck.Expires)
		}
		cdpCookies = append(cdpCookies, item)
	}
	if len(cdpCookies) > 0 {
		if err := b.cdp.call(ctx, "Network.setCookies", map[string]any{"cookies": cdpCookies}, nil); err != nil {
			return false, err
		}
	}
	b.cookieModTime = st.ModTime()
	return true, nil
}

func (b *headlessBrowser) handleCDPEvent(cdp *cdpConn, method string, params json.RawMessage) {
	switch method {
	case "Network.responseReceived":
		var ev struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.RequestID != "" && ev.Response.Status == http.StatusOK {
			switch {
			case strings.Contains(ev.Response.URL, "/webcast/feed/"):
				b.webcastMu.Lock()
				if b.webcastReqIDs == nil {
					b.webcastReqIDs = map[string]bool{}
				}
				b.webcastReqIDs[ev.RequestID] = true
				b.webcastMu.Unlock()
			case strings.Contains(ev.Response.URL, "get_qrcode"):
				b.qrMu.Lock()
				if b.qrReqKind == nil {
					b.qrReqKind = map[string]string{}
				}
				b.qrReqKind[ev.RequestID] = "get"
				b.qrMu.Unlock()
			case strings.Contains(ev.Response.URL, "check_qrconnect"):
				b.qrMu.Lock()
				if b.qrReqKind == nil {
					b.qrReqKind = map[string]string{}
				}
				b.qrReqKind[ev.RequestID] = "check"
				b.qrMu.Unlock()
			}
		}
	case "Network.loadingFinished":
		var ev struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.RequestID == "" {
			return
		}
		b.webcastMu.Lock()
		trackedWebcast := b.webcastReqIDs[ev.RequestID]
		delete(b.webcastReqIDs, ev.RequestID)
		b.webcastMu.Unlock()

		b.qrMu.Lock()
		qrKind := b.qrReqKind[ev.RequestID]
		delete(b.qrReqKind, ev.RequestID)
		b.qrMu.Unlock()

		if (!trackedWebcast && qrKind == "") || cdp == nil || cdp.closed.Load() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var body struct {
			Body          string `json:"body"`
			Base64Encoded bool   `json:"base64Encoded"`
		}
		if cdp.call(ctx, "Network.getResponseBody", map[string]any{"requestId": ev.RequestID}, &body) != nil {
			return
		}
		text := body.Body
		if body.Base64Encoded {
			if raw, err := base64.StdEncoding.DecodeString(body.Body); err == nil {
				text = string(raw)
			}
		}
		text = strings.TrimSpace(text)
		if text == "" || !strings.HasPrefix(text, "{") {
			return
		}
		if trackedWebcast {
			b.webcastMu.Lock()
			if len(b.webcastPages) < 8 {
				b.webcastPages = append(b.webcastPages, text)
			}
			b.webcastMu.Unlock()
		}
		if qrKind == "get" {
			var rep struct {
				Data struct {
					Token    string `json:"token"`
					IndexURL string `json:"qrcode_index_url"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(text), &rep) == nil && rep.Data.IndexURL != "" {
				b.qrMu.Lock()
				b.qrURL = rep.Data.IndexURL
				b.qrToken = rep.Data.Token
				b.qrStatus = "1"
				b.qrMu.Unlock()
			}
		} else if qrKind == "check" {
			var rep struct {
				Data struct {
					Status string `json:"status"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(text), &rep) == nil && rep.Data.Status != "" {
				b.qrMu.Lock()
				b.qrStatus = rep.Data.Status
				b.qrMu.Unlock()
			}
		}
	}
}

func (b *headlessBrowser) drainCapturedWebcastLocked(ctx context.Context) ([]byte, bool) {
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		b.webcastMu.Lock()
		n := len(b.webcastPages)
		b.webcastMu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return nil, false
		}
	}
	// Trigger one scroll to let TikTok's own LIVE page fetch another batch if none or 1 arrived.
	_, _ = b.evalRawJSLocked(ctx, "window.scrollBy(0, 2400); return true;")
	select {
	case <-time.After(900 * time.Millisecond):
	case <-ctx.Done():
	}
	b.webcastMu.Lock()
	pages := slicesClone(b.webcastPages)
	b.webcastPages = nil
	b.webcastMu.Unlock()
	if len(pages) == 0 {
		return nil, false
	}
	raw, err := json.Marshal(map[string]any{"pages": pages})
	return raw, err == nil
}

func slicesClone(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func (b *headlessBrowser) evalJSLocked(ctx context.Context, bodyJS string) ([]byte, error) {
	if strings.HasPrefix(bodyJS, "// __cdp_webcast_feed__") {
		if captured, ok := b.drainCapturedWebcastLocked(ctx); ok {
			return captured, nil
		}
	}
	return b.evalRawJSLocked(ctx, bodyJS)
}

func (b *headlessBrowser) evalRawJSLocked(ctx context.Context, bodyJS string) ([]byte, error) {
	expr := "(async () => {\n" + bodyJS + "\n})()"
	var rep struct {
		Result struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype"`
			Description string          `json:"description"`
			Value       json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := b.cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	}, &rep); err != nil {
		return nil, err
	}
	if rep.ExceptionDetails != nil {
		msg := firstNonEmptyString(rep.ExceptionDetails.Exception.Description, rep.ExceptionDetails.Text, "script error")
		return nil, errors.New(msg)
	}
	if len(rep.Result.Value) == 0 {
		return []byte("null"), nil
	}
	return rep.Result.Value, nil
}

func (b *headlessBrowser) readCookiesLocked(ctx context.Context, pageURL string) ([]webCookie, error) {
	var urls []string
	switch b.platform {
	case "tiktok":
		urls = []string{"https://www.tiktok.com/", "https://webcast.tiktok.com/"}
	case "youtube":
		urls = []string{"https://www.youtube.com/"}
	default:
		urls = []string{"https://www.douyin.com/", "https://www-hj.douyin.com/", "https://live.douyin.com/"}
	}
	if pageURL != "" {
		urls = append(urls, pageURL)
	}
	var rep struct {
		Cookies []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
			Path   string `json:"path"`
		} `json:"cookies"`
	}
	if err := b.cdp.call(ctx, "Network.getCookies", map[string]any{"urls": urls}, &rep); err != nil {
		return nil, err
	}
	out := make([]webCookie, 0, len(rep.Cookies))
	for _, c := range rep.Cookies {
		if c.Name != "" {
			out = append(out, webCookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path})
		}
	}
	return out, nil
}

func (b *headlessBrowser) armIdleTimerLocked() {
	b.armIdleTimerForLocked(headlessIdleTTL)
}

func (b *headlessBrowser) armIdleTimerForLocked(d time.Duration) {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
	}
	b.idleTimer = time.AfterFunc(d, func() {
		b.close()
	})
}

func (b *headlessBrowser) markDiskCookiesSynced() {
	if b.profileDir == "" {
		return
	}
	if st, err := os.Stat(filepath.Join(b.profileDir, "cookies.json")); err == nil {
		b.mu.Lock()
		b.cookieModTime = st.ModTime()
		b.mu.Unlock()
	}
}

// startDouyinQR opens www.douyin.com inside the persistent server-side Chromium
// profile so Douyin's bd_ticket_guard binds the ECDSA device key directly to
// this server, making likes/favorites/follows work natively without revocation.
func (b *headlessBrowser) startDouyinQR(ctx context.Context) (token, qrURL string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.cdp == nil || b.cdp.closed.Load() || b.cmd == nil {
		b.stopLocked()
		if err := b.launchLocked(ctx); err != nil {
			return "", "", err
		}
	}
	b.armIdleTimerForLocked(3 * time.Minute)

	b.qrMu.Lock()
	b.qrReqKind = map[string]string{}
	b.qrURL = ""
	b.qrToken = ""
	b.qrStatus = ""
	b.qrMu.Unlock()

	_ = b.cdp.call(ctx, "Network.clearBrowserCookies", map[string]any{}, nil)
	if err := b.cdp.call(ctx, "Page.navigate", map[string]any{"url": "https://www.douyin.com/"}, nil); err != nil {
		b.stopLocked()
		return "", "", err
	}
	b.currentURL = "https://www.douyin.com/"

	// Wait briefly for www.douyin.com to settle so gfkadpd / SSO cookies are ready.
	readyDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(readyDeadline) {
		b.qrMu.Lock()
		u, tok := b.qrURL, b.qrToken
		b.qrMu.Unlock()
		if u != "" {
			return tok, u, nil
		}
		ectx, cancel := context.WithTimeout(ctx, 2*time.Second)
		raw, rerr := b.evalRawJSLocked(ectx, "return document.readyState")
		cancel()
		if rerr == nil {
			var st string
			if json.Unmarshal(raw, &st) == nil && st == "complete" {
				break
			}
		}
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	select {
	case <-time.After(1200 * time.Millisecond):
	case <-ctx.Done():
		return "", "", ctx.Err()
	}

	// Check if Douyin's own modal already fetched get_qrcode; otherwise fetch it
	// directly from sso.douyin.com inside this browser context (retry once if gfkadpd navigates).
	b.qrMu.Lock()
	u, tok := b.qrURL, b.qrToken
	b.qrMu.Unlock()
	if u != "" {
		return tok, u, nil
	}

	var raw []byte
	for attempt := range 2 {
		ectx, cancel := context.WithTimeout(ctx, 10*time.Second)
		raw, err = b.evalRawJSLocked(ectx, `
const r = await fetch("/passport/web/get_qrcode/?service=" + encodeURIComponent("https://www.douyin.com") + "&need_logo=false&aid=6383&is_vcd=1&account_sdk_source=web&language=zh&next=" + encodeURIComponent("https://www.douyin.com"), {
  credentials: "include"
});
const text = await r.text();
try { return JSON.parse(text); } catch { return { raw: text.slice(0, 200), http: r.status }; }`)
		cancel()
		if err == nil {
			break
		}
		if attempt == 0 && strings.Contains(err.Error(), "navigated") {
			select {
			case <-time.After(1500 * time.Millisecond):
			case <-ctx.Done():
				return "", "", ctx.Err()
			}
			continue
		}
		b.stopLocked()
		return "", "", fmt.Errorf("获取抖音二维码失败：%w", err)
	}
	var rep struct {
		Data struct {
			Token    string `json:"token"`
			IndexURL string `json:"qrcode_index_url"`
		} `json:"data"`
		Raw  string `json:"raw"`
		HTTP int    `json:"http"`
	}
	if json.Unmarshal(raw, &rep) == nil && rep.Data.IndexURL != "" {
		b.qrMu.Lock()
		b.qrURL = rep.Data.IndexURL
		b.qrToken = rep.Data.Token
		b.qrStatus = "1"
		b.qrMu.Unlock()
		return rep.Data.Token, rep.Data.IndexURL, nil
	}
	return "", "", fmt.Errorf("未获取到抖音登录二维码（%.180s）", string(raw))
}

// pollDouyinQR checks the active server-side Douyin QR login session.
func (b *headlessBrowser) pollDouyinQR(ctx context.Context) (status string, cookies []webCookie, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cdp == nil || b.cdp.closed.Load() || b.cmd == nil {
		return QRExpired, nil, nil
	}
	b.armIdleTimerForLocked(3 * time.Minute)

	checkHasSession := func() ([]webCookie, bool) {
		cs, cerr := b.readCookiesLocked(ctx, "https://www.douyin.com/")
		if cerr != nil {
			return nil, false
		}
		for _, ck := range cs {
			if ck.Name == "sessionid" && ck.Value != "" {
				return cs, true
			}
		}
		return cs, false
	}

	if cs, ok := checkHasSession(); ok {
		b.armIdleTimerForLocked(headlessIdleTTL)
		return QRConfirmed, cs, nil
	}

	b.qrMu.Lock()
	tok := b.qrToken
	st := b.qrStatus
	b.qrMu.Unlock()

	if tok != "" {
		ectx, cancel := context.WithTimeout(ctx, 8*time.Second)
		tokJSON, _ := json.Marshal(tok)
		raw, rerr := b.evalRawJSLocked(ectx, `
const tok = `+string(tokJSON)+`;
const r = await fetch("/passport/web/check_qrconnect/?service=" + encodeURIComponent("https://www.douyin.com") + "&token=" + encodeURIComponent(tok) + "&aid=6383&is_vcd=1&account_sdk_source=web&language=zh&next=" + encodeURIComponent("https://www.douyin.com"), {
  credentials: "include"
});
const text = await r.text();
try { return JSON.parse(text); } catch { return { raw: text.slice(0, 200) }; }`)
		cancel()
		if rerr == nil {
			var rep struct {
				Data struct {
					Status      string `json:"status"`
					RedirectURL string `json:"redirect_url"`
				} `json:"data"`
			}
			if json.Unmarshal(raw, &rep) == nil && rep.Data.Status != "" {
				st = rep.Data.Status
				b.qrMu.Lock()
				b.qrStatus = st
				b.qrMu.Unlock()
				if st == "3" && rep.Data.RedirectURL != "" {
					// Navigate inside the persistent browser so Douyin sets sessionid
					// AND binds bd_ticket_guard ECDSA keys into localStorage.
					_ = b.cdp.call(ctx, "Page.navigate", map[string]any{"url": rep.Data.RedirectURL}, nil)
					b.currentURL = "https://www.douyin.com/"
					waitEnd := time.Now().Add(10 * time.Second)
					for time.Now().Before(waitEnd) {
						if cs, ok := checkHasSession(); ok {
							select {
							case <-time.After(2200 * time.Millisecond):
							case <-ctx.Done():
							}
							if fresh, ok2 := checkHasSession(); ok2 {
								cs = fresh
							}
							b.armIdleTimerForLocked(headlessIdleTTL)
							return QRConfirmed, cs, nil
						}
						select {
						case <-time.After(350 * time.Millisecond):
						case <-ctx.Done():
							return QRWaiting, nil, ctx.Err()
						}
					}
				}
			}
		}
	}

	switch st {
	case "2", "3":
		return QRScanned, nil, nil
	case "4":
		return QRFailed, nil, nil
	case "5":
		return QRExpired, nil, nil
	default:
		return QRWaiting, nil, nil
	}
}

func (b *headlessBrowser) reset(wipeProfile bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopLocked()
	b.cookieModTime = time.Time{}
	if wipeProfile && b.profileDir != "" {
		_ = os.RemoveAll(filepath.Join(b.profileDir, "headless-"+b.platform))
	}
}

func (b *headlessBrowser) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopLocked()
}

func (b *headlessBrowser) stopLocked() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.cdp != nil {
		b.cdp.close()
		b.cdp = nil
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_, _ = b.cmd.Process.Wait()
	}
	b.cmd = nil
	b.currentURL = ""
}

func sameOriginURL(a, b string) bool {
	ua, ea := url.Parse(a)
	ub, eb := url.Parse(b)
	if ea != nil || eb != nil || ua.Scheme == "" || ub.Scheme == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}
