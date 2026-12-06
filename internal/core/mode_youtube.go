package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/netproxy"
	"douyin/internal/yt"
)

func init() { constructors[ModeYouTube] = newYTMode }

// newYTService builds the YouTube client; tests swap in a fake.
var newYTService = func(cfg yt.Config) yt.Service { return yt.New(cfg) }

const ytTimeout = 25 * time.Second

// ytMode is MyYouTube: yt's InnerTube client, signing through ytSigner.
type ytMode struct {
	base
	e    *env
	svc  yt.Service
	sign *ytSigner

	allowAV1, preferH264 bool

	mu       sync.Mutex
	devCodes map[string]string // QR session → device code
	comments map[string]string // video → its comments' first token
}

func newYTMode(e *env) (adapter, error) {
	av1 := media.SupportsAV1Hardware()
	profDir := e.profileDir
	if e.exposeMediaHTTP {
		profDir = e.profileDirFor("youtube")
	}
	cfg := yt.Config{
		ProfileDir: profDir, // where youtube-session.json / youtube-cookies.txt lands
		WebCookies: ytWebCookies(profDir),
		ProxyURL:   strings.TrimSpace(e.settings.Get().ProxyURL),
		AllowAV1:   av1,
		PreferH264: !av1,
	}
	svc := newYTService(cfg)
	return &ytMode{
		e: e, svc: svc, sign: newYTSigner(e, svc),
		allowAV1: av1, preferH264: !av1,
		devCodes: map[string]string{}, comments: map[string]string{},
	}, nil
}

// ytWebCookiesFile, in the profile directory, holds the Cookie header of a
// YouTube web sign-in, put there by hand: the account's own home and feeds
// are fetched with it (yt.Config.WebCookies).
const ytWebCookiesFile = "youtube-cookies.txt"

func ytWebCookies(profileDir string) func() string {
	return func() string {
		if profileDir == "" {
			return ""
		}
		b, err := os.ReadFile(filepath.Join(profileDir, ytWebCookiesFile))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
}

func (m *ytMode) Info(context.Context) ModeInfo {
	return ModeInfo{Ready: true, SignedIn: m.svc.HasSession(), NeedsProxy: noOverseasProxy(m.e)}
}

// noOverseasProxy tells whether neither the settings nor the system give a
// proxy, which YouTube and TikTok need from China. On an overseas OpenAPI
// server (exposeMediaHTTP), direct egress works without a client proxy.
func noOverseasProxy(e *env) bool {
	if e.exposeMediaHTTP {
		return false
	}
	return strings.TrimSpace(e.settings.Get().ProxyURL) == "" && netproxy.System("https") == nil
}

// overseasErr is err as the TV should hear it: a site out of reach with no
// proxy set asks for one.
func overseasErr(e *env, site string, err error) error {
	if err == nil {
		return nil
	}
	var ce *Error
	if errors.As(err, &ce) {
		return err
	}
	if isNetFailure(err) && noOverseasProxy(e) {
		return ErrNeedProxy(site + " 连不上：请在设置里填写海外代理，或在电视系统里打开代理")
	}
	return err
}

// isNetFailure tells a connection that failed (refused, reset, DNS, timed
// out) from a site that answered.
func isNetFailure(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var op *net.OpError
	var dns *net.DNSError
	var ne net.Error
	return errors.As(err, &op) || errors.As(err, &dns) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &ne) && ne.Timeout())
}

func (m *ytMode) err(err error) error {
	if errors.Is(err, yt.ErrNeedLogin) {
		return ErrNeedLogin("请先登录 YouTube 账号")
	}
	return overseasErr(m.e, "YouTube", err)
}

var ytChannels = []ChannelTab{
	{ID: "home", Title: "首页", Kind: "grid"},
	{ID: "subs", Title: "订阅", Kind: "grid"},
	{ID: "music", Title: "音乐", Kind: "grid"},
	{ID: "news", Title: "新闻", Kind: "grid"},
	{ID: "courses", Title: "课程", Kind: "grid"},
	{ID: "sports", Title: "体育", Kind: "grid"},
	{ID: "live", Title: "直播", Kind: "live"},
	{ID: "library", Title: "媒体库", Kind: "mine"},
}

// ytTopics maps a topic channel to its YouTube channel (yt.ExploreChannels).
var ytTopics = map[string]string{
	"music": yt.ExploreChannels[0].ID, "news": yt.ExploreChannels[1].ID,
	"courses": yt.ExploreChannels[2].ID, "sports": yt.ExploreChannels[3].ID,
	"live": yt.LiveChannelID,
}

// ytLibrary is 媒体库's shelves, each a library feed.
var ytLibrary = []struct{ id, title string }{
	{yt.BrowseHistory, "观看记录"}, {yt.BrowseWatchLater, "稍后观看"}, {yt.BrowseLiked, "赞过的视频"},
}

func (m *ytMode) Channels(context.Context) ([]ChannelTab, error) { return ytChannels, nil }

func (m *ytMode) Feed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	var fetch func(context.Context, string) (yt.FeedPage, error)
	switch ch := q.Channel; ch {
	case "", "home":
		fetch = m.svc.Home
	case "subs":
		if !m.svc.HasSession() {
			return FeedPage{}, ErrNeedLogin("登录 YouTube 后查看订阅")
		}
		fetch = m.svc.Subscriptions
	case "library":
		return m.library(ctx, q.Cursor)
	default:
		id, ok := ytTopics[ch]
		if !ok {
			return FeedPage{}, errNotFound("YouTube 没有这个频道：" + ch)
		}
		fetch = func(ctx context.Context, cont string) (yt.FeedPage, error) { return m.svc.TopicFeed(ctx, id, cont) }
	}
	p, err := fetch(ctx, q.Cursor)
	if err != nil {
		return FeedPage{}, m.err(err)
	}
	return FeedPage{Items: m.cards(p.Items), NextCursor: p.Continuation, HasMore: p.Continuation != ""}, nil
}

// library is 媒体库: its three shelves, or with a shelf's cursor
// ("<browseID>|<continuation>") the next page of that shelf.
func (m *ytMode) library(ctx context.Context, cursor string) (FeedPage, error) {
	if !m.svc.HasSession() {
		return FeedPage{}, ErrNeedLogin("登录 YouTube 后查看媒体库")
	}
	if bid, cont, ok := strings.Cut(cursor, "|"); ok {
		p, err := m.svc.LibraryFeed(ctx, bid, cont)
		if err != nil {
			return FeedPage{}, m.err(err)
		}
		next := ""
		if p.Continuation != "" {
			next = bid + "|" + p.Continuation
		}
		return FeedPage{Items: m.cards(p.Items), NextCursor: next, HasMore: next != ""}, nil
	}
	shelves := make([]Shelf, len(ytLibrary))
	errs := make([]error, len(ytLibrary))
	var wg sync.WaitGroup
	for i, l := range ytLibrary {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := m.svc.LibraryFeed(ctx, l.id, "")
			errs[i] = err
			sh := Shelf{ID: l.id, Title: l.title, Aspect: Aspect16x9, Items: m.cards(p.Items)}
			if p.Continuation != "" {
				sh.HasMore, sh.Cursor = true, l.id+"|"+p.Continuation
			}
			shelves[i] = sh
		}()
	}
	wg.Wait()
	out := FeedPage{Items: []MediaCard{}}
	for i, sh := range shelves {
		if errs[i] == nil {
			out.Shelves = append(out.Shelves, sh)
		}
	}
	if len(out.Shelves) == 0 {
		return FeedPage{}, m.err(errs[0])
	}
	return out, nil
}

func (m *ytMode) cards(vs []yt.Video) []MediaCard {
	out := make([]MediaCard, 0, len(vs))
	for _, v := range vs {
		if v.ID != "" {
			out = append(out, m.card(v))
		}
	}
	return out
}

func (m *ytMode) card(v yt.Video) MediaCard {
	c := MediaCard{
		Source: ModeYouTube, ID: v.ID, Title: v.Title, Author: v.Author, AuthorID: v.ChannelID,
		Subtitle: joinNonEmpty(" · ", v.ViewText, v.PublishText),
		Cover:    m.e.ImageURL(ModeYouTube, v.Cover), CoverFormat: "auto", Aspect: Aspect16x9,
		Badge: v.DurationText, DurationSec: v.DurationSec, IsLive: v.IsLive, IsVertical: v.IsShort,
		Extra: map[string]any{},
	}
	if v.IsLive {
		c.Badge = "直播"
	}
	if v.IsShort {
		c.Aspect = Aspect9x16
	}
	return c
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func (m *ytMode) Detail(ctx context.Context, q DetailQuery) (Detail, error) {
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	chID, _ := q.Extra["channelId"].(string)
	d, err := m.svc.WatchDetail(ctx, q.ID, chID, true)
	if err != nil {
		return Detail{}, m.err(err)
	}
	if d.ID == "" {
		d.ID = q.ID
	}
	m.noteComments(d.ID, d.CommentsToken)
	card := m.card(d.Video)
	signed := m.svc.HasSession()
	var tags []string
	for _, ch := range d.Chapters {
		tags = append(tags, ch.Title)
	}
	return Detail{
		Card: card, Description: d.FullDescription, Tags: tags, Year: d.PublishText,
		Routes: []Route{{ID: "route-0", Name: "YouTube", Episodes: []Episode{{
			ID: d.ID, Title: d.Title, DurationSec: d.DurationSec, Extra: map[string]any{},
		}}}},
		Related:    m.cards(d.Related),
		CanCollect: signed, CanFollow: signed, Followed: d.Subscribed,
	}, nil
}

func (m *ytMode) noteComments(id, token string) {
	if token == "" {
		return
	}
	m.mu.Lock()
	if len(m.comments) > 200 {
		clear(m.comments)
	}
	m.comments[id] = token
	m.mu.Unlock()
}

func (m *ytMode) Comments(ctx context.Context, id, cursor string) (CommentPage, error) {
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	token := cursor
	if token == "" {
		m.mu.Lock()
		token = m.comments[id]
		m.mu.Unlock()
		if token == "" {
			d, err := m.svc.WatchDetail(ctx, id, "", true)
			if err != nil {
				return CommentPage{}, m.err(err)
			}
			token = d.CommentsToken
			m.noteComments(id, token)
		}
		if token == "" {
			return CommentPage{Items: []Comment{}}, nil
		}
	}
	p, err := m.svc.Comments(ctx, token)
	if err != nil {
		return CommentPage{}, m.err(err)
	}
	out := CommentPage{Items: make([]Comment, 0, len(p.Items)), NextCursor: p.Continuation, HasMore: p.Continuation != ""}
	for _, c := range p.Items {
		out.Items = append(out.Items, Comment{
			ID: c.ID, Author: c.Author, Avatar: m.e.ImageURL(ModeYouTube, c.Avatar), Text: c.Text,
			TimeText: c.TimeText, LikeCount: parseCountText(c.Likes), ReplyCount: int64(c.ReplyCount),
		})
	}
	return out, nil
}

// parseCountText reads a count as sites print it: 1234, 1.2K, 3.4M, 1.2万.
func parseCountText(s string) int64 {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	mult := 1.0
	for suf, f := range map[string]float64{"K": 1e3, "k": 1e3, "M": 1e6, "B": 1e9, "万": 1e4, "亿": 1e8} {
		if strings.HasSuffix(s, suf) {
			s, mult = strings.TrimSuffix(s, suf), f
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return int64(f * mult)
}

func (m *ytMode) Search(ctx context.Context, q, cursor string) (SearchSection, error) {
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	var lead []MediaCard
	// A pasted link opens its video first.
	if id := yt.ExtractVideoID(q); id != "" && cursor == "" && strings.Contains(q, "youtu") {
		if d, err := m.svc.WatchDetail(ctx, id, "", true); err == nil {
			if d.ID == "" {
				d.ID = id
			}
			lead = append(lead, m.card(d.Video))
		}
	}
	p, err := m.svc.Search(ctx, q, cursor)
	if err != nil {
		if len(lead) > 0 {
			return SearchSection{Items: lead}, nil
		}
		return SearchSection{}, m.err(err)
	}
	return SearchSection{Items: append(lead, m.cards(p.Items)...), NextCursor: p.Continuation}, nil
}

func (m *ytMode) Suggest(ctx context.Context, q string) ([]string, error) {
	return m.svc.Suggest(ctx, q)
}

func (m *ytMode) Image(ctx context.Context, raw string) ([]byte, string, bool, error) {
	b, err := m.svc.Image(ctx, raw)
	if err != nil {
		return nil, "", false, m.err(err)
	}
	return b, "", true, nil
}

func (m *ytMode) Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error) {
	id := yt.ExtractVideoID(req.ID)
	if id == "" {
		id = req.ID
	}
	wctx, cancel := context.WithTimeout(ctx, ytTimeout)
	ws, err := m.svc.Watch(wctx, id)
	cancel()
	if err != nil {
		return PlaySession{}, m.err(err)
	}
	if ws.VideoID == "" {
		ws.VideoID = id
	}
	if ws.PlayabilityErr != "" {
		if ws.NeedSignIn {
			return PlaySession{}, ErrNeedLogin("YouTube 提示：" + ws.PlayabilityErr)
		}
		return PlaySession{}, ErrUnsupported("YouTube 提示：" + ws.PlayabilityErr)
	}
	d := ws.Detail
	m.noteComments(id, d.CommentsToken)
	signed := m.svc.HasSession()
	s := PlaySession{
		ID: id, Title: d.Title, Author: d.Author, Cover: m.e.ImageURL(ModeYouTube, d.Cover),
		IsLive: ws.IsLive, IsVertical: d.IsShort, AspectRatio: 16.0 / 9, DurationSec: d.DurationSec,
		Subtitle: joinNonEmpty(" · ", d.ViewText, d.PublishText),
		Actions: PlayActions{
			CanLike: signed, Liked: d.Liked, CanCollect: signed, CanFollow: signed && d.ChannelID != "",
			Followed: d.Subscribed, LikeCount: parseCountText(d.LikesText),
		},
		Qualities: []Quality{}, Routes: []RouteRef{}, Episodes: []Episode{}, Subtitles: []Subtitle{},
	}
	opts := media.StreamOptions{Headers: m.svc.MediaHeaders(), Client: m.svc.MediaClient(), Loudness: ws.Loudness}
	if ws.IsLive && ws.HLSManifestURL != "" {
		u, err := scope.Stream(ctx, ws.HLSManifestURL, opts, false)
		if err != nil {
			return PlaySession{}, m.err(err)
		}
		s.StreamURL, s.StreamType = u, "hls"
		return s, nil
	}
	wantH, _ := strconv.Atoi(strings.TrimSuffix(strings.ToLower(req.Quality), "p"))
	vf, af := yt.PickFormats(ws.Formats, wantH, m.preferH264, m.allowAV1 && wantH > 1080)
	if vf == nil {
		return PlaySession{}, ErrUnsupported("这个视频没有电视能硬解的画质")
	}
	if ws.ServerABRURL != "" && len(ws.UstreamerConfig) > 0 {
		solved, po, err := m.sign.prepare(ctx, ws)
		if err != nil {
			return PlaySession{}, m.err(err)
		}
		opts.SABR = m.sabrSource(ws, vf, af, solved, po)
		u, err := scope.Stream(ctx, "", opts, !ws.IsLive)
		if err != nil {
			return PlaySession{}, m.err(err)
		}
		s.StreamURL, s.StreamType = u, "hls"
	} else if vf.URL != "" {
		vURL := m.solveFormatURL(ctx, ws.PlayerJSURL, vf.URL)
		if af != nil && af.URL != "" {
			aURL := m.solveFormatURL(ctx, ws.PlayerJSURL, af.URL)
			opts.DASH = &media.DASHSource{
				Video: media.DASHTrack{
					URLs:      []string{vURL},
					Bandwidth: vf.Bitrate,
					Codecs:    vf.Codecs,
					Width:     vf.Width,
					Height:    vf.Height,
					FrameRate: strconv.Itoa(vf.FPS),
				},
				Audio: &media.DASHTrack{
					URLs:      []string{aURL},
					Bandwidth: af.Bitrate,
					Codecs:    af.Codecs,
				},
				Duration: time.Duration(ws.Detail.DurationSec) * time.Second,
			}
			u, err := scope.Stream(ctx, "", opts, !ws.IsLive)
			if err != nil {
				return PlaySession{}, m.err(err)
			}
			s.StreamURL, s.StreamType = u, "hls"
		} else {
			u, err := scope.Stream(ctx, vURL, opts, !ws.IsLive)
			if err != nil {
				return PlaySession{}, m.err(err)
			}
			s.StreamURL, s.StreamType = u, "progressive"
		}
	} else {
		return PlaySession{}, ErrUnsupported("没拿到 YouTube 的播放流（可能是受 DRM 保护或受限的视频）")
	}
	if vf.Width > 0 && vf.Height > 0 {
		s.AspectRatio = float64(vf.Width) / float64(vf.Height)
		s.IsVertical = vf.Height > vf.Width
	}
	for _, h := range yt.AvailableHeights(ws.Formats, m.allowAV1) {
		s.Qualities = append(s.Qualities, Quality{ID: strconv.Itoa(h), Label: yt.QualityLabel(h, 0), Active: h == vf.Res()})
	}
	s.Subtitles = m.subtitles(scope, ws.Subtitles)
	return s, nil
}

func (m *ytMode) solveFormatURL(ctx context.Context, jsURL, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	origN := u.Query().Get("n")
	if origN == "" || jsURL == "" {
		return rawURL
	}
	if solved, err := m.sign.solveN(ctx, jsURL, origN); err == nil && solved != "" && solved != origN {
		q := u.Query()
		q.Set("n", solved)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return rawURL
}

// sabrSource is ws's SABR stream in the formats picked, signed as prepare
// signed it, its later signing (a fresh poToken, a redirect's n, a reload)
// through the same chooser.
func (m *ytMode) sabrSource(ws *yt.WatchSession, vf, af *yt.Format, solved string, po []byte) *media.SABRSource {
	var mu sync.Mutex
	jsURL := ws.PlayerJSURL
	clientNameID := ws.ClientNameID
	if clientNameID <= 0 {
		clientNameID = 1
	}
	src := &media.SABRSource{
		VideoID: ws.VideoID, StreamingURL: solved, UstreamerConfig: ws.UstreamerConfig, PoToken: po,
		ClientNameID: clientNameID, ClientVersion: ws.ClientVersion, Video: ytSABRTrack(*vf),
		Duration: time.Duration(ws.Detail.DurationSec) * time.Second, Live: ws.IsLive,
		OnMintPo: func(ctx context.Context) ([]byte, error) { return m.sign.mintPo(ctx, ws.VideoID) },
		OnSolveN: func(ctx context.Context, origN string) (string, error) {
			mu.Lock()
			js := jsURL
			mu.Unlock()
			return m.sign.solveN(ctx, js, origN)
		},
		OnReload: func(ctx context.Context, _ string) (media.SABRReloadResult, error) {
			nws, err := m.svc.Watch(ctx, ws.VideoID)
			if err != nil {
				return media.SABRReloadResult{}, err
			}
			if nws.VideoID == "" {
				nws.VideoID = ws.VideoID
			}
			nu, np, err := m.sign.prepare(ctx, nws)
			if err != nil {
				return media.SABRReloadResult{}, err
			}
			if nws.PlayerJSURL != "" {
				mu.Lock()
				jsURL = nws.PlayerJSURL
				mu.Unlock()
			}
			return media.SABRReloadResult{StreamingURL: nu, UstreamerConfig: nws.UstreamerConfig, PoToken: np}, nil
		},
	}
	if af != nil {
		at := ytSABRTrack(*af)
		src.Audio = &at
	}
	return src
}

func ytSABRTrack(f yt.Format) media.SABRTrack {
	return media.SABRTrack{
		Itag: f.Itag, LastModified: f.LastModified, Xtags: f.Xtags, MimeType: f.MimeType, Codecs: f.Codecs,
		Width: f.Width, Height: f.Height, FPS: f.FPS, Bitrate: f.Bitrate, AudioChannels: f.AudioChannels,
		AudioTrackID: f.AudioTrackID, IsHDR: f.IsHDR, IsDRC: f.IsDRC,
	}
}

func isChineseLang(lang string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "zh")
}

// subtitles registers every caption track, and before them a bilingual one:
// the best track (a human Chinese one, else English, else any) with its
// Chinese translation over it, unless it is Chinese already. The translation
// is YouTube's own, as its player's 自动翻译 to 中文（简体）, when there is a
// web sign-in to ask it with; else a translator's.
func (m *ytMode) subtitles(scope *PlayScope, tracks []yt.SubtitleTrack) []Subtitle {
	out := []Subtitle{}
	if len(tracks) == 0 {
		return out
	}
	cues := make([]func(context.Context) ([]yt.SubtitleCue, error), len(tracks))
	for i, tr := range tracks {
		var mu sync.Mutex
		var got []yt.SubtitleCue // kept once fetched: the plain and the bilingual track share it
		cues[i] = func(ctx context.Context) ([]yt.SubtitleCue, error) {
			mu.Lock()
			defer mu.Unlock()
			if got != nil {
				return got, nil
			}
			cs, err := m.svc.FetchSubtitles(ctx, tr)
			if err == nil {
				got = cs
			}
			return cs, err
		}
	}
	best := ytPickTrack(tracks)
	if tr := tracks[best]; !isChineseLang(tr.Lang) {
		fetch := cues[best]
		zh := tr
		zh.TranslateTo = "zh-Hans"
		bi := Subtitle{ID: "zh-bilingual", Label: "中文双语（自动翻译）", Lang: "zh-Hans", Format: "vtt", Bilingual: true}
		bi.URL = scope.Subtitle("vtt", func(ctx context.Context) (string, error) {
			cs, err := fetch(ctx)
			if err != nil {
				return "", m.err(err)
			}
			if zcs, err := m.svc.FetchSubtitles(ctx, zh); err == nil && len(zcs) > 0 {
				return ytVTT(cs, ytAlignTranslation(cs, zcs)), nil
			}
			tcs, err := m.svc.TranslateSubtitles(ctx, cs, "zh-CN")
			if err != nil || len(tcs) != len(cs) {
				return ytVTT(cs, nil), nil // the original rather than nothing
			}
			return ytVTT(cs, tcs), nil
		})
		out = append(out, bi)
	}
	for i, tr := range tracks {
		label := tr.Name
		if label == "" {
			label = tr.Lang
		}
		if tr.Auto && !strings.Contains(label, "自动") {
			label += "（自动生成）"
		}
		fetch := cues[i]
		out = append(out, Subtitle{
			ID: "yt-" + strconv.Itoa(i), Label: label, Lang: tr.Lang, Format: "vtt",
			URL: scope.Subtitle("vtt", func(ctx context.Context) (string, error) {
				cs, err := fetch(ctx)
				if err != nil {
					return "", m.err(err)
				}
				return ytVTT(cs, nil), nil
			}),
		})
	}
	return out
}

// ytAlignTranslation gives each cue the text of the translated cue it starts
// within. YouTube's translation keeps the cues' times but merges some of
// them, so a merged translation shows over each original it covers.
func ytAlignTranslation(cues, translated []yt.SubtitleCue) []yt.SubtitleCue {
	out := make([]yt.SubtitleCue, len(cues))
	j := 0
	for i, c := range cues {
		for j < len(translated) && translated[j].End <= c.Start {
			j++
		}
		if j < len(translated) && translated[j].Start <= c.Start {
			out[i].Translated = translated[j].Text
		}
	}
	return out
}

// ytPickTrack is the track to translate, as the desktop picks it.
func ytPickTrack(tracks []yt.SubtitleTrack) int {
	for _, want := range []func(yt.SubtitleTrack) bool{
		func(t yt.SubtitleTrack) bool { return !t.Auto && isChineseLang(t.Lang) },
		func(t yt.SubtitleTrack) bool { return !t.Auto && strings.HasPrefix(strings.ToLower(t.Lang), "en") },
		func(t yt.SubtitleTrack) bool { return !t.Auto },
	} {
		for i, t := range tracks {
			if want(t) {
				return i
			}
		}
	}
	return 0
}

// ytVTT writes cues as WebVTT; with translated (aligned with cues) each cue
// shows its translation over the original.
func ytVTT(cues, translated []yt.SubtitleCue) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for i, c := range cues {
		text := strings.TrimSpace(c.Text)
		if translated != nil {
			if t := strings.TrimSpace(translated[i].Translated); t != "" && t != text {
				text = t + "\n" + text
			}
		}
		if text == "" {
			continue
		}
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", vttStamp(c.Start), vttStamp(c.End), text)
	}
	return b.String()
}

func vttStamp(d time.Duration) string {
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

func (m *ytMode) Interact(ctx context.Context, in Interaction) (PlayActions, error) {
	if !m.svc.HasSession() {
		return PlayActions{}, ErrNeedLogin("登录 YouTube 后才能点赞、订阅")
	}
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	act := PlayActions{CanLike: true, CanCollect: true, CanFollow: true}
	var err error
	switch in.Action {
	case "like":
		err = m.svc.SetLiked(ctx, in.ID, in.On)
		act.Liked = in.On
	case "follow":
		ch := in.AuthorID
		if ch == "" {
			d, derr := m.svc.WatchDetail(ctx, in.ID, "", false)
			if derr != nil {
				return PlayActions{}, m.err(derr)
			}
			ch = d.ChannelID
		}
		if ch == "" {
			return PlayActions{}, errBadRequest("缺少频道")
		}
		err = m.svc.SetSubscribed(ctx, ch, in.On)
		act.Followed = in.On
	case "collect":
		if !in.On {
			return PlayActions{}, ErrUnsupported("YouTube 的稍后观看暂不能在电视上移除")
		}
		err = m.svc.AddToWatchLater(ctx, in.ID)
		act.Collected = true
	default:
		return PlayActions{}, ErrUnsupported("YouTube 没有这个操作：" + in.Action)
	}
	if err != nil {
		return PlayActions{}, m.err(err)
	}
	return act, nil
}

func (m *ytMode) profileDir() string {
	if m.e.exposeMediaHTTP {
		return m.e.profileDirFor("youtube")
	}
	return m.e.profileDir
}

func (m *ytMode) Auth(context.Context) AuthState {
	return AuthState{SignedIn: m.svc.HasSession(), Account: m.svc.CurrentAccount().Name, CanQR: true, CanImport: true}
}

func (m *ytMode) ImportAuth(ctx context.Context, raw []byte) (AuthState, error) {
	formatted, err := yt.ParseImportedWebCookies(string(raw))
	if err != nil {
		return AuthState{}, errBadRequest(err.Error())
	}
	dir := m.profileDir()
	if dir == "" {
		return AuthState{}, errBadRequest("服务端未配置数据目录，无法保存 YouTube Cookie")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return AuthState{}, err
	}
	tmp := filepath.Join(dir, ytWebCookiesFile+".tmp")
	dst := filepath.Join(dir, ytWebCookiesFile)
	if err := os.WriteFile(tmp, []byte(formatted+"\n"), 0o600); err != nil {
		return AuthState{}, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return AuthState{}, err
	}
	if hp := m.e.headlessPool(); hp != nil {
		hp.reset(m.e.profileDirFor("youtube"), "youtube", false)
	}
	actx, cancel := context.WithTimeout(ctx, 8*time.Second)
	acc, _ := m.svc.Account(actx)
	cancel()
	name := acc.Name
	if name == "" {
		name = acc.Handle
	}
	return AuthState{SignedIn: true, Account: name, CanQR: true, CanImport: true}, nil
}

func (m *ytMode) QRStart(ctx context.Context) (QRStart, error) {
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	code, err := m.svc.StartDeviceLogin(ctx)
	if err != nil {
		return QRStart{}, m.err(err)
	}
	sid := "yt-" + randHex(8)
	m.mu.Lock()
	m.devCodes = map[string]string{sid: code.DeviceCode} // one login at a time
	m.mu.Unlock()
	return QRStart{
		SessionID: sid, QRURL: code.ActivateURL, UserCode: code.UserCode, VerificationURL: code.VerificationURL,
		ExpiresInSec: code.ExpiresIn,
		Hint:         "用手机扫码，或在手机/电脑上打开 " + code.VerificationURL + " 输入代码 " + code.UserCode,
	}, nil
}

func (m *ytMode) QRPoll(ctx context.Context, sid string) (QRPoll, error) {
	m.mu.Lock()
	dc := m.devCodes[sid]
	m.mu.Unlock()
	if dc == "" {
		return QRPoll{Status: QRExpired, Message: "登录已失效，请重新开始"}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, ytTimeout)
	defer cancel()
	r, err := m.svc.PollDeviceLogin(ctx, dc)
	if err != nil {
		return QRPoll{}, m.err(err)
	}
	switch r.Status {
	case yt.DeviceAuthSuccess:
		m.mu.Lock()
		delete(m.devCodes, sid)
		m.mu.Unlock()
		return QRPoll{Status: QRConfirmed, Account: r.Account.Name, Message: r.Message}, nil
	case yt.DeviceAuthExpired:
		return QRPoll{Status: QRExpired, Message: r.Message}, nil
	case yt.DeviceAuthDenied:
		return QRPoll{Status: QRFailed, Message: r.Message}, nil
	}
	return QRPoll{Status: QRWaiting, Message: r.Message}, nil
}

func (m *ytMode) Logout(context.Context) error {
	if dir := m.profileDir(); dir != "" {
		_ = os.Remove(filepath.Join(dir, ytWebCookiesFile))
	}
	if hp := m.e.headlessPool(); hp != nil {
		hp.reset(m.e.profileDirFor("youtube"), "youtube", true)
	}
	return m.svc.Logout()
}

func (m *ytMode) Recent(ctx context.Context) ([]hub.Item, error) {
	if !m.svc.HasSession() {
		return nil, nil
	}
	p, err := m.svc.LibraryFeed(ctx, yt.BrowseHistory, "")
	if err != nil {
		return nil, err
	}
	out := make([]hub.Item, 0, len(p.Items))
	for _, v := range p.Items {
		if v.ID != "" {
			out = append(out, hub.Item{
				Source: hubSource(ModeYouTube), ID: v.ID, Title: v.Title, Author: v.Author, Cover: v.Cover,
				Live: v.IsLive, Duration: time.Duration(v.DurationSec) * time.Second,
			})
		}
	}
	return out, nil
}

func (m *ytMode) SetProxy(raw string) error { return m.svc.SetProxy(strings.TrimSpace(raw)) }

func (m *ytMode) Trim() {
	m.mu.Lock()
	clear(m.comments)
	m.mu.Unlock()
}

func (m *ytMode) Close() {
	m.sign.Close()
}
