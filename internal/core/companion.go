package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/companion"
	"douyin/internal/hub"
)

// companionState is the TV's side of the desktop companion: the client, its
// event stream, and the offloader the modes reach the desktop through.
type companionState struct {
	c      *Core
	client *companion.Client
	cancel context.CancelFunc

	mu       sync.Mutex
	caps     []string
	syncTime *time.Timer // a pending history sync

	// syncMu runs one desktop sync at a time, export through import, so a
	// sync that exported an older snapshot cannot land after a newer one.
	syncMu sync.Mutex
}

// externalEngine is MyTV's hook for the desktop's TVBox T3 engine.
type externalEngine interface {
	SetExternalEngine(engineURL string) error
}

func newCompanionState(c *Core) *companionState {
	id := c.cfg.DeviceID
	if id == "" {
		id = "tv-" + randHex(6)
	}
	name := c.cfg.DeviceName
	if name == "" {
		name = "MyDouyin TV"
	}
	s := &companionState{c: c, client: companion.NewClient(filepath.Join(c.env.dataDir, "companion.json"), id, name)}
	c.env.setOffload(offloadClient{s.client})
	c.env.built = s.built
	c.env.paired = func() bool { _, ok := s.client.Paired(); return ok }
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go s.client.Run(ctx, s.onEvent, s.onStatus)
	return s
}

func (s *companionState) close() {
	s.cancel()
	s.mu.Lock()
	if s.syncTime != nil {
		s.syncTime.Stop()
	}
	s.mu.Unlock()
}

// built points MyTV at the desktop's engine as it is built.
func (s *companionState) built(m Mode, a adapter) {
	if e, ok := a.(externalEngine); ok {
		_ = e.SetExternalEngine(s.client.EngineURL())
	}
}

func (s *companionState) updateEngine() {
	s.c.profileMu.RLock()
	defer s.c.profileMu.RUnlock()
	if a := s.c.modes[ModeTVBox].loaded(); a != nil {
		s.built(ModeTVBox, a)
	}
}

func (s *companionState) onStatus(online bool) {
	peer, paired := s.client.Paired()
	s.c.env.events.Emit(EvCompanionStatus, map[string]any{"paired": paired, "online": online, "peerName": peer.Name})
	if !online {
		return
	}
	s.updateEngine()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if p, err := s.client.Ping(ctx); err == nil {
			s.mu.Lock()
			s.caps = p.Capabilities
			s.mu.Unlock()
		}
		_, _ = s.syncHistory(ctx)
	}()
}

func (s *companionState) onEvent(ev companion.Event) {
	if ev.Type != companion.EvHandoff {
		return
	}
	var h companion.Handoff
	if json.Unmarshal(ev.Payload, &h) != nil || h.Item.ID == "" {
		return
	}
	if _, ok := parseMode(string(h.Item.Source)); !ok {
		return
	}
	s.c.env.events.Emit(EvHandoff, map[string]any{
		"card": s.c.itemCard(h.Item), "positionSec": h.PositionSec, "episode": h.Episode,
	})
}

// historyChanged syncs the timeline with the desktop 10 s after the last
// change, so a playing video's progress reports make one sync.
func (s *companionState) historyChanged() {
	if !s.client.Online() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syncTime != nil {
		s.syncTime.Stop()
	}
	s.syncTime = time.AfterFunc(10*time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = s.syncHistory(ctx)
	})
}

// syncHistory sends the TV's timeline and records the desktop's merged one:
// both sides keep each item's latest play (hub.Log.Record is LWW by
// WatchedAt), so repeating a sync changes nothing.
func (s *companionState) syncHistory(ctx context.Context) (int, error) {
	merged, err := s.client.SyncHistory(ctx, s.c.env.hub.Recent(0))
	if err != nil {
		return 0, err
	}
	items := slices.DeleteFunc(merged, func(it hub.Item) bool { return it.WatchedAt.IsZero() })
	s.c.env.hub.RecordBatch(items)
	return len(merged), nil
}

// offloadClient is the companion client as the modes' offloader.
type offloadClient struct{ c *companion.Client }

func (o offloadClient) Online() bool { return o.c.Online() }

func (o offloadClient) WebEval(ctx context.Context, platform, op, pageURL, js string) (WebResult, error) {
	r, err := o.c.WebEval(ctx, companion.WebEvalRequest{Platform: platform, Op: op, URL: pageURL, JS: js})
	if err != nil {
		return WebResult{}, err
	}
	out := WebResult{Value: r.Value}
	for _, ck := range r.Cookies {
		out.Cookies = append(out.Cookies, webCookie{Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path})
	}
	return out, nil
}

func (o offloadClient) YTPrepare(ctx context.Context, req YTPrepare) (YTPrepared, error) {
	r, err := o.c.YTPrepare(ctx, companion.YTPrepareRequest(req))
	if err != nil {
		return YTPrepared{}, err
	}
	return YTPrepared(r), nil
}

func (c *Core) compDiscover(r *http.Request) (any, error) {
	peers, err := companion.Discover(r.Context(), 1500*time.Millisecond)
	if err != nil {
		return nil, ErrUpstream(err)
	}
	if p, ok := c.comp.client.Paired(); ok {
		for _, f := range peers {
			if f.ID == p.ID {
				c.comp.client.Rehost(f) // the desktop's address changed
			}
		}
	}
	if peers == nil {
		peers = []companion.Peer{}
	}
	return map[string]any{"peers": peers}, nil
}

func (c *Core) compPair(r *http.Request) (any, error) {
	var body struct {
		Host string `json:"host"`
		Port int    `json:"port"`
		Code string `json:"code"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	body.Code = strings.TrimSpace(body.Code)
	if body.Host == "" || body.Port == 0 || len(body.Code) != 6 {
		return nil, errBadRequest("需要电脑的地址、端口和 6 位配对码")
	}
	peer, err := c.comp.client.Pair(r.Context(), body.Host, body.Port, body.Code)
	if err != nil {
		return nil, &Error{Status: http.StatusForbidden, Code: "pair_failed", Message: err.Error(), Action: ActionRetry}
	}
	go func() { // bring the desktop's setup over at once
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if res, err := c.syncCompanion(ctx); err != nil {
			c.env.events.Emit(EvToast, map[string]string{"message": "同步电脑配置失败：" + err.Error(), "level": "warn"})
		} else {
			c.env.events.Emit(EvToast, map[string]string{"message": res.summary(), "level": "info"})
		}
	}()
	return map[string]any{"paired": true, "peerId": peer.ID, "peerName": peer.Name}, nil
}

func (c *Core) compUnpair(*http.Request) (any, error) {
	if err := c.comp.client.Unpair(); err != nil {
		return nil, err
	}
	c.env.events.Emit(EvCompanionStatus, map[string]any{"paired": false, "online": false, "peerName": ""})
	c.comp.updateEngine()
	return map[string]bool{"ok": true}, nil
}

func (c *Core) compStatus(*http.Request) (any, error) {
	peer, paired := c.comp.client.Paired()
	c.comp.mu.Lock()
	caps := append([]string{}, c.comp.caps...)
	c.comp.mu.Unlock()
	return map[string]any{
		"paired": paired, "online": c.comp.client.Online(), "peerId": peer.ID, "peerName": peer.Name,
		"host": peer.Host, "port": peer.Port, "capabilities": caps,
	}, nil
}

func (c *Core) compSync(r *http.Request) (any, error) {
	if _, ok := c.comp.client.Paired(); !ok {
		return nil, ErrNeedCompanion("还没有配对电脑")
	}
	res, err := c.syncCompanion(r.Context())
	if err != nil {
		return nil, ErrUpstream(err)
	}
	return res, nil
}

type syncResult struct {
	Files   int `json:"files"`
	History int `json:"history"`
}

func (r syncResult) summary() string {
	return "已从电脑同步 " + strconv.Itoa(r.Files) + " 项配置与登录、" + strconv.Itoa(r.History) + " 条观看记录"
}

// syncCompanion brings the desktop's config, sessions and history over:
// its files land under the TV's config dir as on the desktop, the modes
// using them are rebuilt, and its proxy, TikTok region and blocked words
// go into the TV's settings.
func (c *Core) syncCompanion(ctx context.Context) (syncResult, error) {
	c.comp.syncMu.Lock()
	defer c.comp.syncMu.Unlock()
	exp, err := c.comp.client.Export(ctx, companion.PartConfig, companion.PartSessions)
	if err != nil {
		return syncResult{}, err
	}
	n, err := c.importFiles(exp.Files)
	if err != nil {
		return syncResult{}, err
	}
	h, _ := c.comp.syncHistory(ctx)
	return syncResult{Files: n, History: h}, nil
}

func (c *Core) importFiles(files []companion.File) (int, error) {
	root := filepath.Dir(c.env.profileDir) // the TV's os.UserConfigDir()
	n := 0
	for _, f := range files {
		rel, ok := importPath(f.Path)
		if !ok {
			continue
		}
		if n == 0 {
			// Close may flush local state. Do it before the first importable file.
			c.profileMu.Lock()
			defer c.profileMu.Unlock()
			c.resetModes()
		}
		if rel == "Douyin/settings.json" {
			if err := c.importDesktopSettings(f.Data); err != nil {
				return n, err
			}
			n++
			continue
		}
		if err := writeFileAtomic(filepath.Join(root, filepath.FromSlash(rel)), f.Data); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// importPath allows only the desktop's own data: a clean relative path in
// its Douyin or TikTok directory.
func importPath(p string) (string, bool) {
	clean := path.Clean(p)
	if clean != p || path.IsAbs(clean) || strings.HasPrefix(clean, "../") || clean == ".." {
		return "", false
	}
	if !strings.HasPrefix(clean, "Douyin/") && !strings.HasPrefix(clean, "TikTok/") {
		return "", false
	}
	return clean, true
}

// importDesktopSettings takes from the desktop's settings what the TV
// shares with it.
func (c *Core) importDesktopSettings(raw []byte) error {
	var d struct {
		ProxyURL     string   `json:"proxyUrl"`
		TikTokRegion string   `json:"tiktokRegion"`
		DanmakuBlock []string `json:"danmakuBlock"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return errors.New("电脑设置读不出来")
	}
	patch := map[string]any{}
	if d.ProxyURL != "" {
		patch["proxyUrl"] = d.ProxyURL
	}
	if d.TikTokRegion != "" {
		patch["tiktokRegion"] = d.TikTokRegion
	}
	if len(d.DanmakuBlock) > 0 {
		patch["danmakuBlock"] = d.DanmakuBlock
	}
	if len(patch) == 0 {
		return nil
	}
	b, _ := json.Marshal(patch)
	_, err := c.applySettings(b)
	return err
}
