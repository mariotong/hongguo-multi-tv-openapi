package core

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// The phone's web remote: the TV shows remoteWebUrl as a QR code, and the
// phone's browser pushes searches, links, sources, a proxy, cookies and
// remote keys to the TV without an app or typing on the TV.

//go:embed remote.html
var remoteHTML []byte

func (c *Core) remoteRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /remote", func(w http.ResponseWriter, r *http.Request) {
		if !c.remoteAuthorized(r) {
			http.Error(w, "二维码已失效，请在电视上重新打开手机助手", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(remoteHTML)
	})
	h := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !c.remoteAuthorized(r) {
				writeError(w, &Error{Status: http.StatusForbidden, Code: "unauthorized", Message: "二维码已失效", Action: ActionNone})
				return
			}
			c.handle(fn)(w, r)
		})
	}
	h("POST /remote/api/search", c.remoteSearch)
	h("POST /remote/api/open", c.remoteOpen)
	h("POST /remote/api/source", c.usingModes(c.remoteSource))
	h("POST /remote/api/proxy", c.usingModes(c.remoteProxy))
	h("POST /remote/api/hongguo-openapi", c.usingModes(c.remoteHongguoOpenAPI))
	h("POST /remote/api/cookie", c.usingModes(c.remoteCookie))
	h("POST /remote/api/key", c.remotePressKey)
	return mux
}

// remoteAuthorized checks the remote's key, which the QR code's URL holds
// and the page sends back with each request.
func (c *Core) remoteAuthorized(r *http.Request) bool {
	k := r.URL.Query().Get("k")
	if h := r.Header.Get("X-Remote-Key"); h != "" {
		k = h
	}
	return k != "" && subtle.ConstantTimeCompare([]byte(k), []byte(c.remoteKey)) == 1
}

func (c *Core) remoteSearch(r *http.Request) (any, error) {
	var body struct {
		Query string `json:"query"`
		Mode  string `json:"mode"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	body.Query = strings.TrimSpace(body.Query)
	if body.Query == "" {
		return nil, errBadRequest("搜索词是空的")
	}
	if _, ok := parseMode(body.Mode); !ok {
		body.Mode = "all"
	}
	c.env.events.Emit(EvRemoteSearch, map[string]string{"query": body.Query, "mode": body.Mode})
	return map[string]bool{"ok": true}, nil
}

func (c *Core) remoteOpen(r *http.Request) (any, error) {
	var body struct {
		Text string `json:"text"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	target, ok := parseOpen(body.Text)
	if !ok {
		q := strings.TrimSpace(body.Text)
		if q == "" {
			return nil, errBadRequest("内容是空的")
		}
		c.env.events.Emit(EvRemoteSearch, map[string]string{"query": q, "mode": "all"})
		return map[string]any{"ok": true, "searched": true}, nil
	}
	c.env.events.Emit(EvRemoteOpen, target)
	return map[string]any{"ok": true, "source": target.Source, "id": target.ID}, nil
}

// openTarget is remote.open's payload.
type openTarget struct {
	Source Mode   `json:"source"`
	ID     string `json:"id"`
	URL    string `json:"url,omitempty"`
}

var (
	reBV      = regexp.MustCompile(`\b(BV[0-9A-Za-z]{10})\b`)
	reURL     = regexp.MustCompile(`https?://[^\s<>"'，。]+`)
	reYTID    = regexp.MustCompile(`^[0-9A-Za-z_-]{11}$`)
	reDigits  = regexp.MustCompile(`^\d{8,}$`)
	reAVID    = regexp.MustCompile(`(?i)\bav(\d+)\b`)
	reDYVideo = regexp.MustCompile(`/(?:video|note)/(\d+)`)
)

// parseOpen reads what a phone shared: a BV or av number, or a link to a
// video on one of the modes' sites (a share text with words around it is
// fine). Short links (b23.tv, v.douyin.com, vm.tiktok.com) go as url, for
// the mode to resolve.
func parseOpen(text string) (openTarget, bool) {
	text = strings.TrimSpace(text)
	if m := reBV.FindStringSubmatch(text); m != nil {
		return openTarget{Source: ModeBili, ID: m[1]}, true
	}
	raw := reURL.FindString(text)
	if raw == "" {
		if m := reAVID.FindStringSubmatch(text); m != nil {
			return openTarget{Source: ModeBili, ID: "av" + m[1]}, true
		}
		return openTarget{}, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return openTarget{}, false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	host = strings.TrimPrefix(host, "m.")
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch {
	case host == "youtu.be" && reYTID.MatchString(segs[0]):
		return openTarget{Source: ModeYouTube, ID: segs[0]}, true
	case host == "youtube.com" || host == "music.youtube.com":
		if v := u.Query().Get("v"); reYTID.MatchString(v) {
			return openTarget{Source: ModeYouTube, ID: v}, true
		}
		if len(segs) == 2 && (segs[0] == "shorts" || segs[0] == "live") && reYTID.MatchString(segs[1]) {
			return openTarget{Source: ModeYouTube, ID: segs[1]}, true
		}
	case host == "b23.tv" || host == "bilibili.com" || strings.HasSuffix(host, ".bilibili.com"):
		return openTarget{Source: ModeBili, URL: raw}, true
	case host == "douyin.com" || strings.HasSuffix(host, ".douyin.com") || host == "iesdouyin.com" || strings.HasSuffix(host, ".iesdouyin.com"):
		if m := reDYVideo.FindStringSubmatch(u.Path); m != nil {
			return openTarget{Source: ModeDouyin, ID: m[1], URL: raw}, true
		}
		if id := u.Query().Get("modal_id"); reDigits.MatchString(id) {
			return openTarget{Source: ModeDouyin, ID: id, URL: raw}, true
		}
		return openTarget{Source: ModeDouyin, URL: raw}, true
	case host == "tiktok.com" || strings.HasSuffix(host, ".tiktok.com"):
		if m := reDYVideo.FindStringSubmatch(u.Path); m != nil {
			return openTarget{Source: ModeTikTok, ID: m[1], URL: raw}, true
		}
		return openTarget{Source: ModeTikTok, URL: raw}, true
	}
	// Any other link: a stream or page MyTV may play.
	return openTarget{Source: ModeTVBox, URL: raw}, true
}

func (c *Core) remoteSource(r *http.Request) (any, error) {
	var in TVSourceInput
	if err := decodeBody(r, &in); err != nil {
		return nil, err
	}
	return c.addTVSource(r.Context(), in)
}

func (c *Core) remoteProxy(r *http.Request) (any, error) {
	var body struct {
		ProxyURL string `json:"proxyUrl"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	patch, _ := json.Marshal(map[string]string{"proxyUrl": strings.TrimSpace(body.ProxyURL)})
	s, err := c.applySettings(patch)
	if err != nil {
		return nil, err
	}
	c.env.events.Emit(EvRemoteProxy, map[string]string{"proxyUrl": s.ProxyURL})
	return map[string]bool{"ok": true}, nil
}

func (c *Core) remoteHongguoOpenAPI(r *http.Request) (any, error) {
	var body struct {
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	patchObj := map[string]string{}
	if b := strings.TrimSpace(body.BaseURL); b != "" {
		patchObj["hongguoApiBase"] = b
	}
	if k := strings.TrimSpace(body.APIKey); k != "" {
		patchObj["hongguoApiKey"] = k
	}
	if len(patchObj) == 0 {
		return nil, errBadRequest("请填写 OpenAPI 地址或 Key")
	}
	patch, _ := json.Marshal(patchObj)
	s, err := c.applySettings(patch)
	if err != nil {
		return nil, err
	}
	c.env.events.Emit(EvToast, map[string]string{"message": "红果 OpenAPI 配置已更新", "level": "info"})
	return map[string]any{"ok": true, "hongguoApiBase": s.HongguoAPIBase, "hongguoApiKeyConfigured": s.HongguoAPIKeyConfigured}, nil
}

func (c *Core) remoteCookie(r *http.Request) (any, error) {
	var body struct {
		Mode string          `json:"mode"`
		Data json.RawMessage `json:"data"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	m, ok := parseMode(body.Mode)
	if !ok {
		return nil, errBadRequest("请选择要登录的模式")
	}
	if c.isModeDisabled(m) {
		return nil, ErrUnsupported("模式 " + string(m) + " 由客户端直连，请在电视/客户端直接登录")
	}
	data := []byte(body.Data)
	var s string // pasted text arrives as a JSON string
	if json.Unmarshal(body.Data, &s) == nil {
		data = []byte(s)
	}
	if c.cfg.StatelessClientAuth && sessionFileForMode(m) != "" {
		st, err := c.pool.importAuth(r.Context(), c, m, parseRequestAuth(r), data)
		if err != nil {
			return nil, err
		}
		c.env.events.Emit(EvAuthUpdated, map[string]any{
			"mode":       m,
			"signedIn":   st.SignedIn,
			"account":    st.Account,
			"credential": st.Credential,
		})
		c.env.events.Emit(EvToast, map[string]string{"message": modeMeta[m].Label + " 已推送登录到电视", "level": "info"})
		return st, nil
	}
	a, err := c.modeLocked(m)
	if err != nil {
		return nil, err
	}
	st, err := c.importAuth(r.Context(), m, a, data)
	if err != nil {
		return nil, err
	}
	c.env.events.Emit(EvToast, map[string]string{"message": modeMeta[m].Label + " 已导入登录", "level": "info"})
	return st, nil
}

var remoteKeys = map[string]bool{"up": true, "down": true, "left": true, "right": true, "ok": true, "back": true, "menu": true, "play_pause": true}

func (c *Core) remotePressKey(r *http.Request) (any, error) {
	var body struct {
		Key string `json:"key"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	if !remoteKeys[body.Key] {
		return nil, errBadRequest("未知按键：" + body.Key)
	}
	c.env.events.Emit(EvRemoteKey, map[string]string{"key": body.Key})
	return map[string]bool{"ok": true}, nil
}
