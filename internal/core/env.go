package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"douyin/internal/hub"
	"douyin/internal/media"
)

// env is what every mode shares: where data goes, the settings, the hub's
// log, the streams of what plays, and the ways to a WebView.
type env struct {
	dataDir  string
	cacheDir string
	// profileDir is the desktop's settings directory, laid out the same
	// (os.UserConfigDir()/Douyin): the session files a companion exports
	// land where the packages read them.
	profileDir string

	apiBase         string // http://127.0.0.1:port
	externalBase    string // optional public base URL for OpenAPI mode (e.g. https://multi.example.com)
	mediaLoopback   string // 127.0.0.1:port of internal/media loopback proxy
	exposeMediaHTTP bool   // when true, rewrite stream URLs through same-origin /v1/media/...
	token           string

	settings *settingsStore
	hub      *hub.Log
	events   *events
	bridge   *bridge
	// built is told of each adapter as it is built.
	built func(Mode, adapter)
	// paired tells whether a desktop companion is paired, online or not.
	paired func() bool

	// shared is held by pointer so the per-client copies of env (client_auth.go)
	// offload to the same companion and register subtitles where the server
	// looks them up.
	shared *envShared
}

type envShared struct {
	mu sync.Mutex
	// offload is the paired desktop companion; nil until paired.
	offload   offloader
	subtitles map[string]subtitleEntry
	headless  *headlessPool
}

func (e *env) headlessPool() *headlessPool {
	if e.shared == nil {
		return nil
	}
	e.shared.mu.Lock()
	defer e.shared.mu.Unlock()
	if e.shared.headless == nil {
		e.shared.headless = newHeadlessPool()
	}
	return e.shared.headless
}

func (e *env) profileDirFor(platform string) string {
	switch platform {
	case "tiktok":
		if e.dataDir != "" {
			return filepath.Join(e.dataDir, "TikTok")
		}
	case "youtube":
		if e.dataDir != "" {
			return filepath.Join(e.dataDir, "YouTube")
		}
	}
	return e.profileDir
}

// offloader is the paired desktop's heavy work: its Douyin and TikTok pages
// and its YouTube signer. Online is false while it does not answer.
type offloader interface {
	Online() bool
	WebEval(ctx context.Context, platform, op, pageURL, js string) (WebResult, error)
	YTPrepare(ctx context.Context, req YTPrepare) (YTPrepared, error)
}

// WebResult is what a page answered: the JSON its script returned and the
// page's cookies.
type WebResult struct {
	Value   []byte
	Cookies []webCookie
}

type webCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
	Path   string `json:"path"`
}

// YTPrepare asks for YouTube's playback signing: with ServerABRURL and
// PlayerJSURL the n parameter solved, with VideoID a poToken minted, with
// OrigN alone n solved.
type YTPrepare struct {
	VideoID      string `json:"videoId"`
	ServerABRURL string `json:"serverAbrUrl"`
	PlayerJSURL  string `json:"playerJsUrl"`
	OrigN        string `json:"origN"`
}

type YTPrepared struct {
	SolvedURL string `json:"solvedUrl"`
	SolvedN   string `json:"solvedN"`
	PoToken   []byte `json:"poToken"`
}

// companion is the offloader when one is paired and answering, else nil.
func (e *env) companion() offloader {
	if e.shared == nil {
		return nil
	}
	e.shared.mu.Lock()
	o := e.shared.offload
	e.shared.mu.Unlock()
	if o == nil || !o.Online() {
		return nil
	}
	return o
}

func (e *env) setOffload(o offloader) {
	e.shared.mu.Lock()
	e.shared.offload = o
	e.shared.mu.Unlock()
}

func (e *env) publicBase() string {
	if e.externalBase != "" {
		return strings.TrimRight(e.externalBase, "/")
	}
	return strings.TrimRight(e.apiBase, "/")
}

// ImageURL is the core's proxy of a cover: the TV's image loader fetches it
// without the site's Referer, proxy or HEIC signing to know of.
func (e *env) ImageURL(m Mode, raw string) string {
	if raw == "" {
		return ""
	}
	q := url.Values{"url": {raw}, "source": {string(m)}}
	if !e.exposeMediaHTTP && e.token != "" {
		q.Set("token", e.token)
	}
	return e.publicBase() + "/api/v1/image?" + q.Encode()
}

// subtitleEntry is a registered subtitle track: fetch gives its text.
type subtitleEntry struct {
	scope  *PlayScope
	format string
	fetch  func(ctx context.Context) (string, error)
}

// PlayScope is one play session's streams and subtitles: the server
// releases them all when the session falls out of use.
type PlayScope struct {
	e           *env
	id          string
	client      string // X-Client-Id of the play, for per-client retention
	mu          sync.Mutex
	mediaTokens []string
	releases    []func()
	released    bool
}

func newScope(e *env) *PlayScope {
	return &PlayScope{e: e, id: "sess-" + randHex(8)}
}

// Stream exposes source through the loopback media proxy for as long as
// the session lives, and returns the URL the player opens. When OpenAPI
// media exposure is enabled, returns a same-origin /v1/media/... URL so
// remote TV and API clients can stream through the OpenAPI server.
func (s *PlayScope) Stream(ctx context.Context, source string, opts media.StreamOptions, vod bool) (string, error) {
	u, release, err := media.ExposeProxy(ctx, source, opts, vod)
	if err != nil {
		return "", err
	}
	if tok := extractMediaRouteToken(u); tok != "" {
		s.mu.Lock()
		s.mediaTokens = append(s.mediaTokens, tok)
		s.mu.Unlock()
	}
	s.onRelease(release)
	if s.e.exposeMediaHTTP {
		return s.e.rewriteLoopbackMediaURL(u), nil
	}
	return u, nil
}

func (s *PlayScope) hasMediaToken(tok string) bool {
	if tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.mediaTokens {
		if t == tok {
			return true
		}
	}
	return false
}

func extractMediaRouteToken(raw string) string {
	pu, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(pu.Path, "/s/")
	if !ok {
		return ""
	}
	tok, _, _ := strings.Cut(rest, "/")
	return tok
}

func (e *env) rewriteLoopbackMediaURL(raw string) string {
	pu, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(pu.Path, "/s/") {
		return raw
	}
	out := e.publicBase() + "/v1/media" + pu.Path
	if pu.RawQuery != "" {
		out += "?" + pu.RawQuery
	}
	return out
}

// Subtitle registers a subtitle track whose text fetch gives (WebVTT or
// SRT, as format says) and returns its URL.
func (s *PlayScope) Subtitle(format string, fetch func(ctx context.Context) (string, error)) string {
	id := randHex(8)
	sh := s.e.shared
	sh.mu.Lock()
	if sh.subtitles == nil {
		sh.subtitles = map[string]subtitleEntry{}
	}
	sh.subtitles[id] = subtitleEntry{scope: s, format: format, fetch: fetch}
	sh.mu.Unlock()
	s.onRelease(func() {
		sh.mu.Lock()
		delete(sh.subtitles, id)
		sh.mu.Unlock()
	})
	q := url.Values{"id": {id}}
	if !s.e.exposeMediaHTTP && s.e.token != "" {
		q.Set("token", s.e.token)
	}
	return s.e.publicBase() + "/api/v1/subtitle?" + q.Encode()
}

// OnRelease runs f when the session ends (a live room's poller, a
// download's cancel).
func (s *PlayScope) onRelease(f func()) {
	s.mu.Lock()
	if s.released {
		s.mu.Unlock()
		f()
		return
	}
	s.releases = append(s.releases, f)
	s.mu.Unlock()
}

// OnRelease is onRelease for the modes.
func (s *PlayScope) OnRelease(f func()) { s.onRelease(f) }

func (s *PlayScope) release() {
	s.mu.Lock()
	fs := s.releases
	s.releases, s.released = nil, true
	s.mu.Unlock()
	for _, f := range fs {
		f()
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
