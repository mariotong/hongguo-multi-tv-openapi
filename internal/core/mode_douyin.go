package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/dy"
	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/tiktok"
)

func init() { constructors[ModeDouyin] = newDYMode }

// Douyin's CDNs want its page's Referer (internal/app/preload.go).
var (
	dyVideoHeaders = map[string]string{"Referer": "https://www.douyin.com/", "User-Agent": "Mozilla/5.0"}
	dyLiveHeaders  = map[string]string{"Referer": "https://live.douyin.com/", "User-Agent": "Mozilla/5.0"}
)

// dyMode is MyDouyin: dy's client, its writes through the broker's page
// (companion, else the TV's WebView, else ErrNeedCompanion).
type dyMode struct {
	base
	e      *env
	c      *dy.Client
	pages  *cursorPages[dy.Video]
	notes  *cursorPages[dy.Comment]
	videos *videoCache

	mu             sync.Mutex
	account        string
	secUID         string
	cookieFileInfo os.FileInfo
	cookieSignedIn bool
}

func newDYMode(e *env) (adapter, error) {
	tr := &http.Transport{}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	}
	c, err := dy.NewAt(e.profileDir, tr)
	if err != nil {
		return nil, ErrUpstream(fmt.Errorf("抖音初始化失败：%w", err))
	}
	c.SetWeb(e.Web("douyin"))
	return &dyMode{e: e, c: c, pages: newCursorPages[dy.Video](), notes: newCursorPages[dy.Comment](), videos: newVideoCache()}, nil
}

// signedIn reuses the parsed login state while the cookie file is unchanged.
func (m *dyMode) signedIn() bool {
	path := filepath.Join(m.e.profileDir, "cookies.json")
	m.mu.Lock()
	defer m.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		m.cookieFileInfo = nil
		return false
	}
	sameFile := func(a, b os.FileInfo) bool {
		return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}
	if sameFile(info, m.cookieFileInfo) {
		return m.cookieSignedIn
	}
	m.cookieFileInfo = nil
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cookies []dy.Cookie
	if json.Unmarshal(raw, &cookies) != nil {
		return false
	}
	signedIn := dy.LoggedIn(cookies)
	if after, err := os.Stat(path); err == nil && sameFile(info, after) {
		m.cookieFileInfo, m.cookieSignedIn = after, signedIn
	}
	if m.c != nil {
		_ = m.c.ReloadCookies()
	}
	return signedIn
}

func (m *dyMode) Info(context.Context) ModeInfo {
	return ModeInfo{Ready: true, SignedIn: m.signedIn()}
}

func (m *dyMode) dyErr(err error) error {
	var ce *Error
	switch {
	case err == nil || errors.As(err, &ce):
		return err
	case errors.Is(err, dy.ErrNeedLogin):
		m.mu.Lock()
		m.cookieSignedIn = false
		m.secUID = ""
		m.mu.Unlock()
		return ErrNeedLogin("抖音登录态已失效或未登录：请打开「手机扫码助手」导入最新 Cookie")
	case errors.Is(err, dy.ErrVerify):
		return ErrNeedCompanion("抖音触发风控验证：请在手机扫码助手重新导入最新 Cookie")
	}
	return err
}

func (m *dyMode) selfSecUID() (string, error) {
	if m.c == nil {
		return "", errors.New("douyin client not initialized")
	}
	m.mu.Lock()
	if m.secUID != "" {
		uid := m.secUID
		m.mu.Unlock()
		return uid, nil
	}
	m.mu.Unlock()
	u, err := m.c.Self()
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.secUID = u.ID
	if u.Name != "" {
		m.account = u.Name
	}
	m.mu.Unlock()
	return u.ID, nil
}

var dyChannels = []ChannelTab{
	{ID: "recommend", Title: "推荐", Kind: "short_feed"},
	{ID: "jingxuan", Title: "精选", Kind: "grid"},
	{ID: "live", Title: "直播", Kind: "live"},
	{ID: "follow", Title: "关注", Kind: "grid"},
	{ID: "likes", Title: "喜欢", Kind: "grid"},
	{ID: "favorites", Title: "收藏", Kind: "grid"},
	{ID: "history", Title: "历史", Kind: "grid"},
}

func (m *dyMode) Channels(context.Context) ([]ChannelTab, error) { return dyChannels, nil }

// dyPickFilters are 精选's tabs, picked with the "tag" filter.
var dyPickFilters = func() []FilterGroup {
	g := FilterGroup{Key: "tag", Label: "分类"}
	for _, t := range dy.Tabs {
		g.Options = append(g.Options, FilterOption{Value: strconv.Itoa(t.ID), Label: t.Name})
	}
	return []FilterGroup{g}
}()

func (m *dyMode) Feed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	var (
		start   func() dy.Pager[dy.Video]
		filters []FilterGroup
	)
	key := q.Channel // pages are kept per list
	switch q.Channel {
	case "", "recommend":
		start = func() dy.Pager[dy.Video] { return m.c.Feed }
	case "jingxuan":
		tag := 0
		if n, err := strconv.Atoi(q.Filter.Get("tag")); err == nil && slices.ContainsFunc(dy.Tabs, func(t dy.Tab) bool { return t.ID == n }) {
			tag = n
		}
		start = func() dy.Pager[dy.Video] { return m.c.Picks(tag) }
		key = "jingxuan:" + strconv.Itoa(tag)
		filters = dyPickFilters
	case "follow", "history":
		if !m.signedIn() {
			return FeedPage{}, ErrNeedLogin("登录抖音后查看" + map[string]string{"follow": "关注", "history": "观看历史"}[q.Channel])
		}
		start = m.c.FollowFeed
		if q.Channel == "history" {
			start = m.c.History
		}
	case "likes", "liked":
		if !m.signedIn() {
			return FeedPage{}, ErrNeedLogin("登录抖音后查看喜欢列表")
		}
		secUID, err := m.selfSecUID()
		if err != nil {
			return FeedPage{}, m.dyErr(err)
		}
		start = func() dy.Pager[dy.Video] { return m.c.Liked(secUID) }
		key = "likes:" + secUID
	case "favorites", "collect":
		if !m.signedIn() {
			return FeedPage{}, ErrNeedLogin("登录抖音后查看收藏列表")
		}
		start = m.c.Collected
		key = "favorites"
	case "live":
		start = m.c.LiveRooms
	default:
		return FeedPage{}, errNotFound("抖音没有这个频道：" + q.Channel)
	}
	isRec := q.Channel == "" || q.Channel == "recommend"
	skipLive := q.Channel != "live" && q.Filter.Get("includeLive") != "1" && (m.e.settings.Get().SkipLive || isRec)
	allowRestart := isRec
	var (
		cards []MediaCard
		seen  = map[string]bool{}
		cur   = q.Cursor
		next  string
	)
	feedCtx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	if q.Channel == "live" && q.Cursor == "" && m.signedIn() {
		if fl, err := m.c.FollowLive(); err == nil {
			for _, card := range shortCards(m.e, ModeDouyin, m.videos, fl, false) {
				if !seen[card.ID] {
					seen[card.ID] = true
					card.Badge = "关注直播"
					cards = append(cards, card)
				}
			}
		}
	}
	for round := range 2 {
		vs, n, err := m.pages.pageOpt(feedCtx, key, cur, start, allowRestart)
		if err != nil {
			if len(cards) > 0 {
				next = cur
				break
			}
			return FeedPage{}, m.dyErr(err)
		}
		for _, card := range shortCards(m.e, ModeDouyin, m.videos, vs, skipLive) {
			if !seen[card.ID] {
				seen[card.ID] = true
				cards = append(cards, card)
			}
		}
		next = n
		cur = n
		if next == "" || len(cards) >= 6 || (round > 0 && feedCtx.Err() != nil) {
			break
		}
	}
	if cards == nil {
		cards = []MediaCard{}
	}
	return FeedPage{Items: cards, Filters: filters, NextCursor: next, HasMore: next != ""}, nil
}

func (m *dyMode) Search(ctx context.Context, q, cursor string) (SearchSection, error) {
	vs, next, err := m.pages.page(ctx, "search:"+q, cursor, func() dy.Pager[dy.Video] { return m.c.Search(q) })
	if err != nil {
		return SearchSection{}, m.dyErr(err)
	}
	return SearchSection{Items: shortCards(m.e, ModeDouyin, m.videos, vs, false), NextCursor: next}, nil
}

func (m *dyMode) Suggest(_ context.Context, q string) ([]string, error) { return m.c.Suggest(q) }

func (m *dyMode) Hot(context.Context) ([]string, error) {
	hs, err := m.c.HotSearch()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, min(len(hs), 20))
	for _, h := range hs[:min(len(hs), 20)] {
		out = append(out, h.Word)
	}
	return out, nil
}

// video is id's video: the one a list brought, else read again.
func (m *dyMode) video(ctx context.Context, id string) (dy.Video, error) {
	if v, ok := m.videos.get(id); ok {
		if v.Live == nil || v.Live.HLS != "" || len(v.Live.Streams) > 0 {
			return v, nil
		}
	}
	if rid, ok := strings.CutPrefix(id, "live:"); ok {
		v, err := m.c.LiveRoom(ctx, rid)
		if errors.Is(err, dy.ErrLiveEnded) {
			return dy.Video{}, errNotFound("主播已下播")
		}
		return v, err
	}
	v, err := m.c.Video(id)
	if err == nil {
		m.videos.put(cardID(v), v)
	}
	return v, err
}

func (m *dyMode) Detail(ctx context.Context, q DetailQuery) (Detail, error) {
	v, err := m.video(ctx, q.ID)
	if err != nil {
		return Detail{}, m.dyErr(err)
	}
	return shortDetail(m.e, ModeDouyin, v, m.signedIn()), nil
}

func (m *dyMode) Comments(ctx context.Context, id, cursor string) (CommentPage, error) {
	cs, next, err := m.notes.page(ctx, "comments:"+id, cursor, func() dy.Pager[dy.Comment] { return m.c.Comments(id) })
	if err != nil {
		return CommentPage{}, m.dyErr(err)
	}
	return shortComments(m.e, ModeDouyin, cs, next), nil
}

func (m *dyMode) Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error) {
	v, err := m.video(ctx, req.ID)
	if err != nil {
		return PlaySession{}, m.dyErr(err)
	}
	s := shortSession(m.e, ModeDouyin, v, m.signedIn())
	if v.Live != nil {
		rid := strings.TrimPrefix(cardID(v), "live:")
		if err := playLive(ctx, scope, &s, v, req.Quality, media.StreamOptions{Headers: dyLiveHeaders}); err != nil {
			return PlaySession{}, m.dyErr(err)
		}
		s.Danmaku = DanmakuInfo{Supported: true, Mode: "live", WSEndpoint: "/api/v1/danmaku/ws?source=douyin&roomId=" + rid}
		return s, nil
	}
	if err := playVOD(ctx, scope, &s, v, req.Quality, media.StreamOptions{Headers: dyVideoHeaders}); err != nil {
		return PlaySession{}, m.dyErr(err)
	}
	s.Danmaku = DanmakuInfo{Supported: true, Mode: "vod", Endpoint: "/api/v1/danmaku?source=douyin&id=" + v.ID}
	return s, nil
}

// dyDanmakuSeg is a danmaku segment's length (as Bilibili's), fetched in
// the 32-second windows Douyin's page asks.
const (
	dyDanmakuSeg    = 6 * time.Minute
	dyDanmakuWindow = 32 * time.Second
)

func (m *dyMode) Danmaku(ctx context.Context, id string, _, seg int) ([]DanmakuItem, error) {
	v, err := m.video(ctx, id)
	if err != nil {
		return nil, m.dyErr(err)
	}
	from := time.Duration(seg) * dyDanmakuSeg
	length := v.Duration
	if length <= 0 {
		length = from + dyDanmakuSeg
	}
	to := min(from+dyDanmakuSeg, length)
	var windows []time.Duration
	for t := from; t < to; t += dyDanmakuWindow {
		windows = append(windows, t)
	}
	got := make([][]dy.Danmaku, len(windows))
	errs := make([]error, len(windows))
	var wg sync.WaitGroup
	for i, t := range windows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = m.c.Danmaku(v.ID, length, t, min(t+dyDanmakuWindow, to))
		}()
	}
	wg.Wait()
	var out []DanmakuItem
	failed := 0
	for i := range windows {
		if errs[i] != nil {
			if failed++; failed == len(windows) {
				return nil, m.dyErr(errs[0])
			}
		}
		for _, d := range got[i] {
			out = append(out, DanmakuItem{TimeSec: d.At.Seconds(), Text: d.Text, Color: "#FFFFFF", Mode: 1, Size: 25})
		}
	}
	return out, nil
}

func (m *dyMode) LiveDanmaku(ctx context.Context, roomID string, connected func(), send func(DanmakuItem)) error {
	v, err := m.c.LiveRoom(ctx, roomID)
	if err != nil {
		if errors.Is(err, dy.ErrLiveEnded) {
			return errNotFound("主播已下播")
		}
		return m.dyErr(err)
	}
	poll := m.c.LivePoll(*v.Live)
	connected()
	fails := 0
	for ctx.Err() == nil {
		msgs, wait, err := poll(ctx)
		if err != nil {
			if fails++; fails >= 5 {
				return err
			}
			wait = 2 * time.Second
		} else {
			fails = 0
		}
		for _, msg := range msgs {
			if msg.GiftCount == 0 && strings.TrimSpace(msg.Text) != "" {
				send(DanmakuItem{Text: msg.Text, Color: "#FFFFFF", Mode: 1, Size: 25})
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(max(wait, time.Second)):
		}
	}
	return nil
}

func (m *dyMode) hasDeviceGuard() bool {
	if !m.e.exposeMediaHTTP {
		return true
	}
	for _, fn := range []string{"douyin-localstorage.json", "guard.json"} {
		if st, err := os.Stat(filepath.Join(m.e.profileDir, fn)); err == nil && st.Size() > 2 {
			return true
		}
	}
	return false
}

func (m *dyMode) Interact(ctx context.Context, in Interaction) (PlayActions, error) {
	if !m.signedIn() {
		return PlayActions{}, ErrNeedLogin("登录抖音后才能点赞、收藏、关注")
	}
	if !m.hasDeviceGuard() {
		return PlayActions{}, ErrUnsupported("抖音服务端写入需要设备签名密钥（security-sdk localStorage），已阻止本次操作以防止抖音踢出当前登录态")
	}
	v, ok := m.videos.get(in.ID)
	if !ok || (in.Action == "follow" && v.AuthorUID == "") {
		if fetched, ferr := m.video(ctx, in.ID); ferr == nil {
			v = fetched
		}
	}
	var err error
	switch in.Action {
	case "like":
		if err = m.c.SetLiked(in.ID, in.On); err == nil {
			v.Liked = in.On
		}
	case "collect":
		if err = m.c.SetSaved(in.ID, v.AwemeType, in.On); err == nil {
			v.Saved = in.On
		}
	case "follow":
		sec := in.AuthorID
		if sec == "" {
			sec = v.AuthorID
		}
		var st int
		if st, err = m.c.SetFollowed(v.AuthorUID, sec, in.On); err == nil {
			v.AuthorFollow = st
		}
	default:
		return PlayActions{}, ErrUnsupported("抖音没有这个操作：" + in.Action)
	}
	if err != nil {
		return PlayActions{}, m.dyErr(err)
	}
	if v.ID != "" {
		m.videos.put(cardID(v), v)
	}
	m.pages.clear()
	return shortActions(v, true), nil
}

// Report tells Douyin the video was watched, which its 观看历史 keeps.
// On an OpenAPI server (exposeMediaHTTP), skip page-backed history writes so
// watching videos never spawns headless Chrome; hub.Log still tracks progress.
func (m *dyMode) Report(_ context.Context, r ProgressReport) error {
	if m.e.exposeMediaHTTP || !m.signedIn() || strings.HasPrefix(r.ID, "live:") {
		return nil
	}
	v, ok := m.videos.get(r.ID)
	if !ok {
		return nil
	}
	return m.c.Watched(v.ID, v.AuthorUID, v.AwemeType)
}

func (m *dyMode) Auth(context.Context) AuthState {
	signed := m.signedIn()
	m.mu.Lock()
	acc := m.account
	m.mu.Unlock()
	return AuthState{SignedIn: signed, Account: acc, CanQR: false, CanImport: true}
}

func (m *dyMode) QRStart(ctx context.Context) (QRStart, error) {
	hp := m.e.headlessPool()
	if !m.e.exposeMediaHTTP || hp == nil || !hp.available() {
		return QRStart{}, ErrUnsupported("抖音请打开「手机遥控」扫码导入 Cookie，或在移动端「设置 → 账号」网页登录")
	}
	tok, qrURL, err := hp.get(m.e.profileDir, "douyin", "").startDouyinQR(ctx)
	if err != nil {
		return QRStart{}, err
	}
	return QRStart{
		SessionID:    tok,
		QRURL:        qrURL,
		ExpiresInSec: 180,
		Hint:         "打开抖音 App 扫一扫登录（服务端持久化绑定，支持点赞/收藏/关注且全设备共享）",
	}, nil
}

func (m *dyMode) QRPoll(ctx context.Context, _ string) (QRPoll, error) {
	hp := m.e.headlessPool()
	if !m.e.exposeMediaHTTP || hp == nil || !hp.available() {
		return QRPoll{Status: QRExpired, Message: "服务端未启用扫码登录"}, nil
	}
	hb := hp.get(m.e.profileDir, "douyin", "")
	st, wcs, err := hb.pollDouyinQR(ctx)
	if err != nil {
		return QRPoll{}, err
	}
	switch st {
	case QRScanned:
		return QRPoll{Status: QRScanned, Message: "已扫码，请在抖音 App 上点击确认登录"}, nil
	case QRExpired:
		return QRPoll{Status: QRExpired, Message: "二维码已过期，请刷新重试"}, nil
	case QRFailed:
		return QRPoll{Status: QRFailed, Message: "已取消登录"}, nil
	case QRConfirmed:
		cs := make([]dy.Cookie, 0, len(wcs))
		exp := time.Now().Add(90 * 24 * time.Hour).Unix()
		for _, ck := range wcs {
			d := ck.Domain
			if d == "" {
				d = ".douyin.com"
			}
			p := ck.Path
			if p == "" {
				p = "/"
			}
			cs = append(cs, dy.Cookie{
				Name: ck.Name, Value: ck.Value, Domain: d, Path: p,
				Expires: exp, Secure: true,
			})
		}
		if err := m.c.SaveCookies(cs); err != nil {
			return QRPoll{}, err
		}
		hb.markDiskCookiesSynced()
		m.pages.clear()
		acc, sec := "", ""
		if u, err := m.c.Self(); err == nil {
			acc, sec = u.Name, u.ID
		}
		m.mu.Lock()
		m.account = acc
		m.secUID = sec
		m.cookieFileInfo = nil
		m.cookieSignedIn = true
		m.mu.Unlock()
		return QRPoll{Status: QRConfirmed, Account: acc, Message: "抖音登录成功"}, nil
	default:
		return QRPoll{Status: QRWaiting, Message: "请打开抖音 App 扫描二维码"}, nil
	}
}

// ImportAuth takes cookies.json as the desktop keeps it (a JSON array of
// cookies), Copy as cURL, Cookie header, or a JSON bundle containing
// {"cookies": ..., "localStorage": {"security-sdk/...": "..."}}.
func (m *dyMode) ImportAuth(_ context.Context, raw []byte) (AuthState, error) {
	var bundle struct {
		Cookies      json.RawMessage   `json:"cookies"`
		LocalStorage map[string]string `json:"localStorage"`
	}
	if json.Unmarshal(raw, &bundle) == nil && (len(bundle.LocalStorage) > 0 || len(bundle.Cookies) > 0) {
		if len(bundle.LocalStorage) > 0 && m.e.profileDir != "" {
			if lsBytes, err := json.Marshal(bundle.LocalStorage); err == nil {
				_ = os.MkdirAll(m.e.profileDir, 0o700)
				_ = os.WriteFile(filepath.Join(m.e.profileDir, "douyin-localstorage.json"), lsBytes, 0o600)
			}
		}
		if len(bundle.Cookies) == 0 {
			if hp := m.e.headlessPool(); hp != nil {
				hp.reset(m.e.profileDir, "douyin", false)
			}
			return m.Auth(context.Background()), nil
		}
		var cookieStr string
		if json.Unmarshal(bundle.Cookies, &cookieStr) == nil {
			raw = []byte(cookieStr)
		} else {
			raw = bundle.Cookies
		}
	}
	var cs []dy.Cookie
	if json.Unmarshal(raw, &cs) != nil || len(cs) == 0 {
		var err error
		if cs, err = tiktok.ParseCookieInput(string(raw), "douyin.com"); err != nil {
			return AuthState{}, errBadRequest("Cookie 格式不对：" + err.Error())
		}
	}
	if !dy.LoggedIn(cs) {
		return AuthState{}, errBadRequest("这份 Cookie 里没有 sessionid，不是登录后的抖音 Cookie")
	}
	if ok, err := m.c.CheckLogin(cs); err == nil && !ok {
		return AuthState{}, ErrNeedLogin("这份抖音 Cookie 已失效，请重新登录后再导出")
	}
	if err := m.c.SaveCookies(cs); err != nil {
		return AuthState{}, err
	}
	if hp := m.e.headlessPool(); hp != nil {
		hp.reset(m.e.profileDir, "douyin", false)
	}
	m.pages.clear()
	acc, sec := "", ""
	if u, err := m.c.Self(); err == nil {
		acc, sec = u.Name, u.ID
	}
	m.mu.Lock()
	m.account = acc
	m.secUID = sec
	m.cookieFileInfo = nil
	m.cookieSignedIn = true
	m.mu.Unlock()
	return AuthState{SignedIn: true, Account: acc, CanQR: m.e.exposeMediaHTTP && m.e.headlessPool() != nil && m.e.headlessPool().available(), CanImport: true}, nil
}

func (m *dyMode) Logout(context.Context) error {
	m.mu.Lock()
	m.account = ""
	m.secUID = ""
	m.cookieFileInfo = nil
	m.cookieSignedIn = false
	m.mu.Unlock()
	m.pages.clear()
	if hp := m.e.headlessPool(); hp != nil {
		hp.reset(m.e.profileDir, "douyin", true)
	}
	return m.c.Logout()
}

func (m *dyMode) Recent(context.Context) ([]hub.Item, error) {
	if !m.signedIn() {
		return nil, nil
	}
	vs, err := m.c.History()()
	if err != nil {
		return nil, err
	}
	return shortHubItems(ModeDouyin, vs), nil
}

func (m *dyMode) Trim() {
	m.pages.clear()
	m.notes.clear()
	m.videos.clear()
}

func (m *dyMode) Close() {
	m.pages.pending.Wait()
	m.notes.pending.Wait()
}

// --- what Douyin and TikTok share: dy.Video lists and their play ---

// cursorPages keeps the pagers of the lists the TV pages through: a page's
// nextCursor names the pager that gives the next, as dy's lists page by
// state, not by a cursor the API could pass back.
type cursorPages[T any] struct {
	pending sync.WaitGroup // a canceled request's pager can still save refreshed cookies
	mu      sync.Mutex
	m       map[string]*pagerSlot[T]
	order   []string
}

type pagerSlot[T any] struct {
	mu   sync.Mutex
	next dy.Pager[T]
}

const keepPagers = 48

func newCursorPages[T any]() *cursorPages[T] { return &cursorPages[T]{m: map[string]*pagerSlot[T]{}} }

// page is the next page of key's list: from cursor's pager, or with ""
// from a pager start makes. next is "" after the last page.
func (p *cursorPages[T]) page(ctx context.Context, key, cursor string, start func() dy.Pager[T]) (items []T, next string, err error) {
	return p.pageOpt(ctx, key, cursor, start, false)
}

func (p *cursorPages[T]) pageOpt(ctx context.Context, key, cursor string, start func() dy.Pager[T], restartOnExpired bool) (items []T, next string, err error) {
	var slot *pagerSlot[T]
	if cursor == "" {
		slot = &pagerSlot[T]{next: start()}
	} else {
		p.mu.Lock()
		slot = p.m[cursor]
		p.mu.Unlock()
		if slot == nil {
			if restartOnExpired {
				slot = &pagerSlot[T]{next: start()}
				cursor = ""
			} else {
				return nil, "", &Error{Status: http.StatusGone, Code: "cursor_expired", Message: "列表已过期，请刷新", Action: ActionRetry}
			}
		}
	}
	type answer struct {
		items []T
		err   error
	}
	got := make(chan answer, 1)
	p.pending.Go(func() { // dy's calls take no context
		slot.mu.Lock()
		defer slot.mu.Unlock()
		items, err := slot.next()
		got <- answer{items, err}
	})
	var a answer
	select {
	case a = <-got:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	if a.err != nil {
		return nil, "", a.err
	}
	// Only consume the old cursor after slot.next() succeeded, so transient
	// failures or cancellations never permanently kill pagination.
	if cursor != "" {
		p.mu.Lock()
		delete(p.m, cursor)
		p.mu.Unlock()
	}
	if len(a.items) == 0 {
		return a.items, "", nil
	}
	next = key + "#" + randHex(6)
	p.mu.Lock()
	p.m[next] = slot
	p.order = append(p.order, next)
	for len(p.order) > keepPagers {
		delete(p.m, p.order[0])
		p.order = p.order[1:]
	}
	p.mu.Unlock()
	return a.items, next, nil
}

func (p *cursorPages[T]) clear() {
	p.mu.Lock()
	clear(p.m)
	p.order = nil
	p.mu.Unlock()
}

// videoCache keeps the videos lists brought, by card id, so playing one
// needs no second read.
type videoCache struct {
	mu sync.Mutex
	m  map[string]dy.Video
}

const keepVideos = 400

func newVideoCache() *videoCache { return &videoCache{m: map[string]dy.Video{}} }

func (c *videoCache) get(id string) (dy.Video, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[id]
	return v, ok
}

func (c *videoCache) put(id string, v dy.Video) {
	c.mu.Lock()
	if len(c.m) >= keepVideos {
		clear(c.m)
	}
	c.m[id] = v
	c.mu.Unlock()
}

func (c *videoCache) clear() {
	c.mu.Lock()
	clear(c.m)
	c.mu.Unlock()
}

// cardID is v's id on the TV: a live room's by the address it reopens at
// (Douyin's web_rid, TikTok's room id), so the hub's history can replay it.
func cardID(v dy.Video) string {
	if v.Live != nil {
		return "live:" + firstNonEmptyString(v.Live.WebRID, v.Live.RoomID)
	}
	return v.ID
}

func firstNonEmptyString(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// shortCards turns a list into cards, keeping each video for its play; a
// 图文 post, which the TV cannot play, is left out.
func shortCards(e *env, mode Mode, cache *videoCache, vs []dy.Video, skipLive bool) []MediaCard {
	out := make([]MediaCard, 0, len(vs))
	for _, v := range vs {
		if v.IsAlbum() || (skipLive && v.Live != nil) || cardID(v) == "" || cardID(v) == "live:" {
			continue
		}
		cache.put(cardID(v), v)
		out = append(out, shortCard(e, mode, v))
	}
	return out
}

func shortCard(e *env, mode Mode, v dy.Video) MediaCard {
	c := MediaCard{
		Source: mode, ID: cardID(v), Title: v.Desc, Author: v.Author, AuthorID: v.AuthorID,
		Cover: e.ImageURL(mode, firstNonEmptyString(v.Cover, v.Poster)), CoverFormat: "auto",
		Aspect: Aspect9x16, IsVertical: v.W == 0 || v.H >= v.W, DurationSec: int(v.Duration.Seconds()),
		Extra: map[string]any{"likes": v.Likes, "comments": v.Comments},
	}
	if !c.IsVertical {
		c.Aspect = Aspect16x9
	}
	if v.Live != nil {
		c.IsLive, c.Badge, c.Subtitle = true, "直播", joinNonEmpty(" ", v.Live.Viewers, "在看")
		if v.Live.Viewers == "" {
			c.Subtitle = ""
		}
	} else if v.Duration > 0 {
		c.Badge = fmt.Sprintf("%d:%02d", int(v.Duration.Minutes()), int(v.Duration.Seconds())%60)
	}
	return c
}

func shortActions(v dy.Video, signed bool) PlayActions {
	live := v.Live != nil
	return PlayActions{
		CanLike: signed && !live, Liked: v.Liked, CanCollect: signed && !live, Collected: v.Saved,
		CanFollow: signed && (v.AuthorID != "" || v.AuthorUID != ""), Followed: v.AuthorFollow > 0,
		LikeCount: int64(v.Likes), CommentCount: int64(v.Comments),
	}
}

func shortDetail(e *env, mode Mode, v dy.Video, signed bool) Detail {
	act := shortActions(v, signed)
	return Detail{
		Card: shortCard(e, mode, v), Description: v.Desc,
		Routes: []Route{{ID: "route-0", Name: modeMeta[mode].Label, Episodes: []Episode{{
			ID: cardID(v), Title: v.Desc, DurationSec: int(v.Duration.Seconds()), Extra: map[string]any{},
		}}}},
		CanCollect: act.CanCollect, Collected: act.Collected, CanFollow: act.CanFollow, Followed: act.Followed,
	}
}

func shortComments(e *env, mode Mode, cs []dy.Comment, next string) CommentPage {
	out := CommentPage{Items: make([]Comment, 0, len(cs)), NextCursor: next, HasMore: next != ""}
	for _, c := range cs {
		when := ""
		if !c.Time.IsZero() {
			when = c.Time.Format("01-02")
		}
		out.Items = append(out.Items, Comment{
			ID: c.ID, Author: c.Author, Avatar: e.ImageURL(mode, c.Avatar), Text: c.Text,
			TimeText: joinNonEmpty(" · ", when, c.Place), LikeCount: int64(c.Likes), ReplyCount: int64(c.Replies),
		})
	}
	return out
}

func shortSession(e *env, mode Mode, v dy.Video, signed bool) PlaySession {
	s := PlaySession{
		ID: cardID(v), Title: v.Desc, Author: v.Author, Cover: e.ImageURL(mode, firstNonEmptyString(v.Poster, v.Cover)),
		IsLive: v.Live != nil, IsVertical: v.W == 0 || v.H >= v.W, DurationSec: int(v.Duration.Seconds()),
		Actions: shortActions(v, signed), Qualities: []Quality{}, Routes: []RouteRef{}, Episodes: []Episode{},
		Subtitles: []Subtitle{},
	}
	if v.W > 0 && v.H > 0 {
		s.AspectRatio = float64(v.W) / float64(v.H)
	}
	return s
}

// streamType names what the loopback URL serves.
func streamType(u string) string {
	switch {
	case strings.Contains(u, ".m3u8"):
		return "hls"
	case strings.Contains(u, ".mpd"):
		return "dash"
	}
	return "progressive"
}

// playVOD exposes v's file, in the definition quality names (Douyin's 智能
// pick otherwise).
func playVOD(ctx context.Context, scope *PlayScope, s *PlaySession, v dy.Video, quality string, opts media.StreamOptions) error {
	u := v.PlayURL
	s.Qualities = append(s.Qualities, Quality{ID: "", Label: "智能", Active: true})
	for _, q := range v.Qualities {
		active := quality != "" && q.Name == quality && q.URL != ""
		if active {
			u = q.URL
			s.Qualities[0].Active = false
		}
		s.Qualities = append(s.Qualities, Quality{ID: q.Name, Label: q.Name, Active: active})
	}
	if u == "" {
		return ErrUnsupported("这个作品没有可播放的视频")
	}
	opts.Loudness = v.Loudness
	if streamType(u) == "progressive" {
		opts.SkipPreflight = true
	}
	lu, err := scope.Stream(ctx, u, opts, true)
	if err != nil {
		return err
	}
	s.StreamURL, s.StreamType = lu, streamType(lu)
	return nil
}

// playLive exposes the room's HLS: the stream quality names, else the
// H.264 one the room advertises, else any; then its FLV, which the proxy
// serves as HLS (a TikTok room may have only FLV); each tried with a bounded
// per-candidate timeout so dead streams never hang 30+ s into a 502.
func playLive(ctx context.Context, scope *PlayScope, s *PlaySession, v dy.Video, quality string, opts media.StreamOptions) error {
	l := v.Live
	var cands []string
	seen := map[string]bool{}
	add := func(us ...string) {
		for _, u := range us {
			if u != "" && !seen[u] {
				seen[u] = true
				cands = append(cands, u)
			}
		}
	}
	for _, st := range l.Streams {
		if quality != "" && st.Name == quality {
			add(st.URL, st.BackupURL)
			if st.URL == "" {
				add(st.FLV, st.BackupFLV)
			}
		}
	}
	add(l.H264HLS)
	for _, st := range l.Streams {
		if st.H264 {
			add(st.URL, st.BackupURL)
		}
	}
	add(l.HLS)
	for _, st := range l.Streams {
		add(st.URL, st.BackupURL)
	}
	for _, st := range l.Streams {
		add(st.FLV, st.BackupFLV)
	}
	if len(cands) == 0 {
		return ErrUnsupported("这个直播间没有可播放的流")
	}
	var err error
	for _, u := range cands[:min(len(cands), 3)] {
		tryCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		var lu string
		lu, err = scope.Stream(tryCtx, u, opts, false)
		cancel()
		if err == nil {
			s.StreamURL, s.StreamType = lu, streamType(lu)
			for _, st := range l.Streams {
				s.Qualities = append(s.Qualities, Quality{ID: st.Name, Label: st.Name, Active: u == st.URL || u == st.BackupURL || u == st.FLV || u == st.BackupFLV})
			}
			return nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return err
}

func shortHubItems(mode Mode, vs []dy.Video) []hub.Item {
	out := make([]hub.Item, 0, len(vs))
	for _, v := range vs {
		if v.ID == "" || v.IsAlbum() {
			continue
		}
		out = append(out, hub.Item{
			Source: hubSource(mode), ID: cardID(v), Title: v.Desc, Author: v.Author, UID: v.AuthorID,
			Cover: v.Cover, Live: v.Live != nil, Duration: v.Duration,
		})
	}
	return out
}
