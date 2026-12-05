package core

import (
	"context"
	"net/url"
	"sync"

	"douyin/internal/hub"
)

// adapter is one mode's way into the core: what the API asks of a mode,
// answered from its pure-Go client. Every mode embeds base, which answers
// ErrUnsupported to all of it, and overrides what its site has.
type adapter interface {
	// Info is the mode's card: its static fields come from modeMeta, the
	// adapter fills Ready, SignedIn, NeedsLogin and NeedsProxy.
	Info(ctx context.Context) ModeInfo
	Channels(ctx context.Context) ([]ChannelTab, error)
	Feed(ctx context.Context, q FeedQuery) (FeedPage, error)
	Detail(ctx context.Context, q DetailQuery) (Detail, error)
	Comments(ctx context.Context, id, cursor string) (CommentPage, error)
	// Search answers one page: its items, and in NextCursor the next.
	Search(ctx context.Context, q, cursor string) (SearchSection, error)
	Suggest(ctx context.Context, q string) ([]string, error)
	// Hot is the site's trending searches, for the empty search page.
	Hot(ctx context.Context) ([]string, error)
	// Play resolves req and registers its streams on scope.
	Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error)
	// Report tells the site how far req got, where it keeps a history; the
	// hub has already recorded it.
	Report(ctx context.Context, r ProgressReport) error
	Interact(ctx context.Context, in Interaction) (PlayActions, error)
	Danmaku(ctx context.Context, id string, ep, seg int) ([]DanmakuItem, error)
	// LiveDanmaku calls connected when profile setup is done, then streams
	// roomID's bullet comments until ctx ends.
	LiveDanmaku(ctx context.Context, roomID string, connected func(), send func(DanmakuItem)) error
	// Image fetches a cover the site guards (Referer, signed HEIC, proxy);
	// ok false leaves it to the plain fetch.
	Image(ctx context.Context, rawURL string) (data []byte, contentType string, ok bool, err error)
	Auth(ctx context.Context) AuthState
	QRStart(ctx context.Context) (QRStart, error)
	QRPoll(ctx context.Context, sessionID string) (QRPoll, error)
	// ImportAuth takes cookies or a session as JSON.
	ImportAuth(ctx context.Context, raw []byte) (AuthState, error)
	Logout(ctx context.Context) error
	// Recent is the site's own watch history, which the hub merges with its
	// log; nil when signed out or the site keeps none.
	Recent(ctx context.Context) ([]hub.Item, error)
	// SetProxy applies the overseas proxy setting ("" follows the system).
	SetProxy(raw string) error
	// Trim drops what the mode keeps in memory and can fetch again.
	Trim()
	Close()
}

// FeedQuery is GET /modes/{mode}/feed.
type FeedQuery struct {
	Channel string
	Cursor  string
	Filter  url.Values
}

// DetailQuery is GET /modes/{mode}/detail.
type DetailQuery struct {
	ID      string
	SiteKey string
	Extra   map[string]any
}

// base answers ErrUnsupported to everything; modes embed it.
type base struct{}

func (base) Info(context.Context) ModeInfo { return ModeInfo{Ready: true} }
func (base) Channels(context.Context) ([]ChannelTab, error) {
	return nil, ErrUnsupported("该模式没有频道")
}
func (base) Feed(context.Context, FeedQuery) (FeedPage, error) {
	return FeedPage{}, ErrUnsupported("该模式没有内容流")
}
func (base) Detail(context.Context, DetailQuery) (Detail, error) {
	return Detail{}, ErrUnsupported("该模式没有详情页")
}
func (base) Comments(context.Context, string, string) (CommentPage, error) {
	return CommentPage{}, ErrUnsupported("该模式没有评论")
}
func (base) Search(context.Context, string, string) (SearchSection, error) {
	return SearchSection{}, ErrUnsupported("该模式不支持搜索")
}
func (base) Suggest(context.Context, string) ([]string, error) { return nil, nil }
func (base) Hot(context.Context) ([]string, error)             { return nil, nil }
func (base) Play(context.Context, *PlayScope, PlayRequest) (PlaySession, error) {
	return PlaySession{}, ErrUnsupported("该模式暂不能播放")
}
func (base) Report(context.Context, ProgressReport) error { return nil }
func (base) Interact(context.Context, Interaction) (PlayActions, error) {
	return PlayActions{}, ErrUnsupported("该模式不支持互动")
}
func (base) Danmaku(context.Context, string, int, int) ([]DanmakuItem, error) {
	return nil, ErrUnsupported("该模式没有弹幕")
}
func (base) LiveDanmaku(context.Context, string, func(), func(DanmakuItem)) error {
	return ErrUnsupported("该模式没有直播弹幕")
}
func (base) Image(context.Context, string) ([]byte, string, bool, error) {
	return nil, "", false, nil
}
func (base) Auth(context.Context) AuthState { return AuthState{} }
func (base) QRStart(context.Context) (QRStart, error) {
	return QRStart{}, ErrUnsupported("该模式不支持扫码登录")
}
func (base) QRPoll(context.Context, string) (QRPoll, error) {
	return QRPoll{}, ErrUnsupported("该模式不支持扫码登录")
}
func (base) ImportAuth(context.Context, []byte) (AuthState, error) {
	return AuthState{}, ErrUnsupported("该模式不支持导入登录")
}
func (base) Logout(context.Context) error               { return nil }
func (base) Recent(context.Context) ([]hub.Item, error) { return nil, nil }
func (base) SetProxy(string) error                      { return nil }
func (base) Trim()                                      {}
func (base) Close()                                     {}

// modeMeta is each mode's static card.
var modeMeta = map[Mode]ModeInfo{
	ModeTVBox:   {ID: ModeTVBox, Name: "MyTV", Label: "影视", AccentColor: "#0EA5E9"},
	ModeBili:    {ID: ModeBili, Name: "MyBili", Label: "B站", AccentColor: "#FB7299"},
	ModeHongguo: {ID: ModeHongguo, Name: "MyHongguo", Label: "红果短剧", AccentColor: "#FF4D4F", IsVertical: true},
	ModeRenren:  {ID: ModeRenren, Name: "MyRenren", Label: "人人视频", AccentColor: "#00B2FF"},
	ModeYouTube: {ID: ModeYouTube, Name: "MyYouTube", Label: "YouTube", AccentColor: "#FF0033"},
	ModeDouyin:  {ID: ModeDouyin, Name: "MyDouyin", Label: "抖音", AccentColor: "#FE2C55", IsVertical: true},
	ModeTikTok:  {ID: ModeTikTok, Name: "MyTikTok", Label: "TikTok", AccentColor: "#25F4EE", IsVertical: true},
}

// sessionFiles is where each mode that signs in keeps its login, relative to
// the config dir (os.UserConfigDir()), as on the desktop. A login listing
// builds a mode not yet entered only when its file is there.
var sessionFiles = map[Mode]string{
	ModeBili:    "Douyin/bilibili-session.json",
	ModeHongguo: "Douyin/hongguo-session.json",
	ModeRenren:  "Douyin/renren-session.json",
	ModeYouTube: "Douyin/youtube-session.json",
	ModeDouyin:  "Douyin/cookies.json",
	ModeTikTok:  "TikTok/cookies.json",
}

// hubSource maps a mode to the hub's source; they share their ids.
func hubSource(m Mode) hub.Source { return hub.Source(m) }

// constructors builds each mode's adapter. Each mode's file registers its
// own in an init, so a mode is one file.
var constructors = map[Mode]func(*env) (adapter, error){}

// lazyMode builds its adapter on first use (contract: a mode never entered
// costs no memory and no background work).
// A failed build is not kept: the next use tries again.
type lazyMode struct {
	mode Mode
	mu   sync.Mutex
	a    adapter
}

func (l *lazyMode) get(e *env) (adapter, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.a != nil {
		return l.a, nil
	}
	newFn := constructors[l.mode]
	if newFn == nil {
		return nil, ErrUnsupported(modeMeta[l.mode].Label + " 尚未接入")
	}
	a, err := newFn(e)
	if err != nil {
		return nil, err
	}
	l.a = a
	if e.built != nil {
		e.built(l.mode, a)
	}
	return a, nil
}

// reset finishes closing the adapter before the next use can rebuild it.
func (l *lazyMode) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.a != nil {
		l.a.Close()
		l.a = nil
	}
}

// loaded is the adapter if built, nil otherwise; it builds nothing.
func (l *lazyMode) loaded() adapter {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.a
}
