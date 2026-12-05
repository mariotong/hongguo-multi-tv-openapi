package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/rr"
)

func init() { constructors[ModeRenren] = newRenrenMode }

// newRRService builds MyRenren's client; tests swap in a fake.
var newRRService = func(c rr.Config) rr.Service { return rr.New(c) }

// renrenMode is MyRenren: 人人视频's dramas through internal/rr, configured
// as the desktop's ensureRR does.
type renrenMode struct {
	base
	e   *env
	svc rr.Service

	details *adaptCache[rr.DramaDetail]
	danmaku *adaptCache[[]rr.Danmaku]

	mu         sync.Mutex
	categories []rr.Channel
	lastReport map[string]time.Time
}

func newRenrenMode(e *env) (adapter, error) {
	return &renrenMode{
		e:          e,
		svc:        newRRService(rr.Config{ProfileDir: e.profileDir, Direct: true, PreferAliCDN: true}),
		details:    newAdaptCache[rr.DramaDetail](16),
		danmaku:    newAdaptCache[[]rr.Danmaku](4),
		lastReport: map[string]time.Time{},
	}, nil
}

func (r *renrenMode) Info(context.Context) ModeInfo {
	return ModeInfo{Ready: true, SignedIn: r.svc.LoggedIn()}
}

const (
	rrChHome   = "home"
	rrChFilter = "filter"
	rrChRank   = "rank"
	rrChMine   = "mine"
	rrChCat    = "cat:" // and the category's HomePage position
)

// Channels are 精选, the site's own categories (read once), 片库, 榜单 and
// 追剧.
func (r *renrenMode) Channels(ctx context.Context) ([]ChannelTab, error) {
	out := []ChannelTab{{ID: rrChHome, Title: "精选", Kind: "shelves"}}
	for _, c := range r.loadCategories(ctx) {
		if c.Position == "" || c.Position == "CHANNEL_INDEX" {
			continue
		}
		out = append(out, ChannelTab{ID: rrChCat + c.Position, Title: c.Name, Kind: "shelves"})
	}
	return append(out,
		ChannelTab{ID: rrChFilter, Title: "片库", Kind: "grid"},
		ChannelTab{ID: rrChRank, Title: "榜单", Kind: "grid"},
		ChannelTab{ID: rrChMine, Title: "追剧", Kind: "mine"},
	), nil
}

func (r *renrenMode) loadCategories(ctx context.Context) []rr.Channel {
	r.mu.Lock()
	cs := r.categories
	r.mu.Unlock()
	if cs != nil {
		return cs
	}
	cctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cs, err := r.svc.Categories(cctx)
	if err != nil {
		return nil
	}
	r.mu.Lock()
	r.categories = cs
	r.mu.Unlock()
	return cs
}

func (r *renrenMode) Feed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	switch {
	case q.Channel == rrChHome || q.Channel == "":
		return r.home(ctx, "CHANNEL_INDEX", q.Cursor)
	case strings.HasPrefix(q.Channel, rrChCat):
		return r.home(ctx, strings.TrimPrefix(q.Channel, rrChCat), q.Cursor)
	case q.Channel == rrChFilter:
		return r.filter(ctx, q)
	case q.Channel == rrChRank:
		return r.rank(ctx, q)
	case q.Channel == rrChMine:
		return r.mine(ctx)
	}
	return FeedPage{}, errNotFound("未知频道：" + q.Channel)
}

// home pages a channel's shelves ("p:N"), then its 猜你喜欢 flow
// ("f:position:component:playlet"), whose items come as Items.
func (r *renrenMode) home(ctx context.Context, position, cursor string) (FeedPage, error) {
	if rest, ok := strings.CutPrefix(cursor, "f:"); ok {
		parts := strings.SplitN(rest, ":", 3)
		if len(parts) != 3 {
			return FeedPage{}, errBadRequest("cursor 无效")
		}
		flow := rr.InfoFlow{ComponentID: parts[1], Playlet: parts[2] == "1"}
		fp, err := r.svc.RecommendFlow(ctx, flow, adaptAtoi(parts[0]))
		if err != nil {
			return FeedPage{}, err
		}
		out := FeedPage{Items: r.cards(fp.Items)}
		if fp.HasMore && len(fp.Items) > 0 {
			out.NextCursor, out.HasMore = rrFlowCursor(fp.Next, flow), true
		}
		return out, nil
	}
	page := max(1, adaptAtoi(strings.TrimPrefix(cursor, "p:")))
	hp, err := r.svc.HomePage(ctx, position, page)
	if err != nil {
		return FeedPage{}, err
	}
	var out FeedPage
	if page == 1 && len(hp.Banners) > 0 {
		bn := hp.Banners[0]
		hero := r.card(rr.Drama{ID: adaptFirst(bn.DramaID, bn.ID), Title: bn.Title, Subtitle: bn.Subtitle, CoverURL: bn.CoverURL})
		hero.Aspect = Aspect16x9
		out.Hero = &hero
	}
	for _, s := range hp.Sections {
		if len(s.Items) == 0 {
			continue
		}
		out.Shelves = append(out.Shelves, Shelf{ID: adaptFirst(s.ID, s.Name), Title: s.Name, Aspect: Aspect2x3, Items: r.cards(s.Items)})
	}
	switch {
	case hp.HasMore && len(hp.Sections) > 0:
		out.NextCursor, out.HasMore = "p:"+strconv.Itoa(max(hp.Page, page)+1), true
	case hp.Flow != nil:
		out.NextCursor, out.HasMore = rrFlowCursor(0, *hp.Flow), true
	}
	return out, nil
}

func rrFlowCursor(pos int, f rr.InfoFlow) string {
	p := "0"
	if f.Playlet {
		p = "1"
	}
	return fmt.Sprintf("f:%d:%s:%s", pos, f.ComponentID, p)
}

const rrPageSize = 30

func (r *renrenMode) filter(ctx context.Context, q FeedQuery) (FeedPage, error) {
	var out FeedPage
	if rows, err := r.svc.FilterPanel(ctx); err == nil {
		for _, row := range rows {
			g := FilterGroup{Key: row.Type, Label: row.Name}
			for _, o := range row.Options {
				g.Options = append(g.Options, FilterOption{Value: o.Value, Label: o.Name})
			}
			out.Filters = append(out.Filters, g)
		}
	}
	page := max(1, adaptAtoi(q.Cursor))
	fq := rr.FilterQuery{Page: page, Rows: rrPageSize}
	for k, vs := range q.Filter {
		if len(vs) == 0 || vs[0] == "" {
			continue
		}
		v := vs[0]
		switch strings.ToLower(k) {
		case "dramatype", "type":
			fq.DramaType = v
		case "area", "region":
			fq.Area = v
		case "year":
			fq.Year = v
		case "plottype", "plot":
			fq.PlotType = v
		case "sort", "order":
			fq.Sort = v
		case "contentlabel", "label":
			fq.ContentLabel = v
		}
	}
	pg, err := r.svc.FilterSearch(ctx, fq)
	if err != nil {
		return FeedPage{}, err
	}
	out.Items = r.cards(pg.Items)
	if pg.HasMore {
		out.NextCursor, out.HasMore = strconv.Itoa(page+1), true
	}
	return out, nil
}

func (r *renrenMode) rank(ctx context.Context, q FeedQuery) (FeedPage, error) {
	cs, err := r.svc.RankHome(ctx)
	if err != nil {
		return FeedPage{}, err
	}
	g := FilterGroup{Key: "board", Label: "榜单"}
	for _, c := range cs {
		for _, b := range c.Boards {
			g.Options = append(g.Options, FilterOption{Value: strconv.FormatInt(b.ID, 10), Label: b.Name})
		}
	}
	if len(g.Options) == 0 {
		return FeedPage{Items: []MediaCard{}}, nil
	}
	board, _ := strconv.ParseInt(adaptFirst(q.Filter.Get("board"), g.Options[0].Value), 10, 64)
	page := max(1, adaptAtoi(q.Cursor))
	pg, err := r.svc.RankList(ctx, board, page, rrPageSize)
	if err != nil {
		return FeedPage{}, err
	}
	out := FeedPage{Filters: []FilterGroup{g}, Items: r.cards(pg.Items)}
	for i := range out.Items {
		out.Items[i].Badge = adaptFirst(strconv.Itoa((page-1)*rrPageSize+i+1), out.Items[i].Badge)
	}
	if pg.HasMore {
		out.NextCursor, out.HasMore = strconv.Itoa(page+1), true
	}
	return out, nil
}

// mine is 追剧: the account's favorites and its watch history.
func (r *renrenMode) mine(ctx context.Context) (FeedPage, error) {
	if !r.svc.LoggedIn() {
		return FeedPage{}, ErrNeedLogin("登录人人视频后查看追剧")
	}
	var (
		wg   sync.WaitGroup
		favs rr.Page[rr.Drama]
		hist rr.Page[rr.HistoryItem]
		ferr error
		herr error
	)
	wg.Add(2)
	go func() { defer wg.Done(); favs, ferr = r.svc.Favorites(ctx, 1, rrPageSize) }()
	go func() { defer wg.Done(); hist, herr = r.svc.History(ctx, 1, rrPageSize) }()
	wg.Wait()
	if ferr != nil && herr != nil {
		return FeedPage{}, rrError(ferr)
	}
	var hcards []MediaCard
	for _, it := range hist.Items {
		if it.DramaID == "" {
			continue
		}
		c := r.card(rr.Drama{ID: it.DramaID, Title: it.Title, CoverURL: it.CoverURL, DramaType: it.DramaType})
		c.Episode, c.Ref = it.EpisodeNo, rrRef(it.EpisodeSID)
		c.ProgressSec, c.DurationSec = int(it.Position.Seconds()), int(it.Duration.Seconds())
		if it.EpisodeNo > 0 {
			c.Subtitle = fmt.Sprintf("看到第%d集", it.EpisodeNo)
		}
		if !it.UpdatedAt.IsZero() {
			at := it.UpdatedAt.UTC()
			c.WatchedAt = &at
		}
		hcards = append(hcards, c)
	}
	return FeedPage{Shelves: []Shelf{
		{ID: "favorites", Title: "我的追剧", Aspect: Aspect2x3, Items: r.cards(favs.Items)},
		{ID: "history", Title: "观看历史", Aspect: Aspect2x3, Items: adaptCards(hcards)},
	}}, nil
}

func rrRef(sid string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(sid), 10, 64)
	return n
}

func (r *renrenMode) cards(ds []rr.Drama) []MediaCard {
	out := make([]MediaCard, 0, len(ds))
	for _, d := range ds {
		if d.ID != "" {
			out = append(out, r.card(d))
		}
	}
	return out
}

func rrMeta(d rr.Drama) string {
	var parts []string
	for _, v := range []string{d.Area, d.Year, d.DramaTypeLabel()} {
		if s := strings.TrimSpace(v); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}

func (r *renrenMode) card(d rr.Drama) MediaCard {
	return MediaCard{
		Source: ModeRenren, ID: d.ID, Title: d.Title, Subtitle: adaptFirst(d.Subtitle, rrMeta(d)),
		Author: d.Director, Cover: r.e.ImageURL(ModeRenren, rr.NormalizeImageURL(d.CoverURL, false)),
		CoverFormat: "auto", Aspect: Aspect2x3, Badge: adaptFirst(d.CornerMark, d.StatusText),
		Score: d.Score, TotalEpisodes: d.EpisodeTotal, Extra: map[string]any{"dramaType": d.DramaType},
	}
}

func (r *renrenMode) drama(ctx context.Context, id, quality string) (rr.DramaDetail, error) {
	if id == "" {
		return rr.DramaDetail{}, errBadRequest("缺少 id")
	}
	key := id + "|" + quality
	if d, ok := r.details.get(key); ok {
		return d, nil
	}
	d, err := r.svc.DramaPage(ctx, id, quality, true)
	if err != nil {
		return d, rrError(err)
	}
	r.details.put(key, d)
	return d, nil
}

// rrError maps the client's sentinels to the API's.
func rrError(err error) error {
	switch {
	case errors.Is(err, rr.ErrNeedLogin):
		return ErrNeedLogin("需要登录人人视频")
	case errors.Is(err, rr.ErrVIPRequired):
		return ErrNeedLogin("需要人人视频 VIP 会员")
	case errors.Is(err, rr.ErrPlayRestricted):
		return ErrUnsupported("该片源在网页端受限，暂不支持播放")
	}
	return err
}

func rrEpisodes(d rr.DramaDetail) []Episode {
	eps := make([]Episode, 0, len(d.Episodes))
	for i, ep := range d.Episodes {
		title := adaptFirst(ep.Title, ep.Text)
		if title == "" {
			title = fmt.Sprintf("第%d集", max(ep.EpisodeNo, i+1))
		}
		eps = append(eps, Episode{Index: i, ID: ep.SID, Title: title, Ref: rrRef(ep.SID), Extra: map[string]any{"feeMode": ep.FeeMode}})
	}
	return eps
}

const rrRoute = "route-0"

func (r *renrenMode) Detail(ctx context.Context, q DetailQuery) (Detail, error) {
	d, err := r.drama(ctx, q.ID, "")
	if err != nil {
		return Detail{}, err
	}
	if d.Drama.ID == "" {
		d.Drama.ID = q.ID
	}
	out := Detail{
		Card: r.card(d.Drama), Description: adaptFirst(d.Intro, d.Drama.Brief), Tags: d.Drama.Tags,
		Year: d.Drama.Year, Area: d.Drama.Area, Actors: rrSplitNames(d.Drama.Actors),
		Routes:        []Route{{ID: rrRoute, Name: "选集", Episodes: rrEpisodes(d)}},
		ResumeRouteID: rrRoute, CanCollect: true, Collected: d.Favorite,
	}
	for _, s := range d.Seasons {
		if s.DramaID == "" || s.DramaID == q.ID {
			continue
		}
		c := r.card(rr.Drama{ID: s.DramaID, Title: s.Title, CoverURL: s.CoverURL, DramaType: s.DramaType})
		c.Badge = s.Label
		out.Related = append(out.Related, c)
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if rec, err := r.svc.DramaRecommend(rctx, q.ID); err == nil {
		out.Related = append(out.Related, r.cards(rec)...)
	}
	return out, nil
}

func rrSplitNames(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(c rune) bool { return c == '/' || c == ',' || c == '，' || c == '、' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (r *renrenMode) Comments(ctx context.Context, id, cursor string) (CommentPage, error) {
	page := max(1, adaptAtoi(cursor))
	p, err := r.svc.Comments(ctx, id, page, 20, "")
	if err != nil {
		return CommentPage{}, rrError(err)
	}
	out := CommentPage{Items: []Comment{}}
	for _, c := range p.Items {
		out.Items = append(out.Items, Comment{
			ID: c.ID, Author: c.Author, Avatar: c.Avatar, Text: c.Content, TimeText: adaptTimeText(c.CreatedAt),
			LikeCount: int64(c.Likes), ReplyCount: int64(c.ReplyCount),
		})
	}
	if p.HasMore {
		out.NextCursor, out.HasMore = strconv.Itoa(page+1), true
	}
	return out, nil
}

func (r *renrenMode) Search(ctx context.Context, q, cursor string) (SearchSection, error) {
	pg, err := r.svc.Search(ctx, q, cursor, rrPageSize)
	if err != nil {
		return SearchSection{}, rrError(err)
	}
	out := SearchSection{Items: r.cards(pg.Items)}
	if pg.HasMore {
		out.NextCursor = pg.NextCursor
	}
	return out, nil
}

func (r *renrenMode) Suggest(ctx context.Context, q string) ([]string, error) {
	return r.svc.Suggest(ctx, q)
}

func (r *renrenMode) Hot(ctx context.Context) ([]string, error) {
	items, err := r.svc.HotSearch(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.Title != "" {
			out = append(out, it.Title)
		}
	}
	return out, nil
}

func (r *renrenMode) Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error) {
	d, err := r.drama(ctx, req.ID, req.Quality)
	if err != nil {
		return PlaySession{}, err
	}
	title := adaptFirst(d.Drama.Title, req.ID)
	s := PlaySession{
		ID: req.ID, Title: title, Author: d.Drama.Director, AspectRatio: 16.0 / 9,
		Cover:  r.e.ImageURL(ModeRenren, rr.NormalizeImageURL(d.Drama.CoverURL, false)),
		Routes: []RouteRef{{ID: rrRoute, Name: "选集", Active: true}}, Episodes: rrEpisodes(d),
		Actions: PlayActions{CanCollect: true, Collected: d.Favorite, Liked: d.Liked, LikeCount: int64(d.LikeCount), CommentCount: int64(d.DiscussionCount)},
	}
	// A drama the web may not play shows its trailer, as the desktop does.
	if d.AuthorityRestricted > 1 {
		if len(d.Trailers) == 0 || d.Trailers[0].URL == "" {
			return PlaySession{}, ErrUnsupported("该片源在网页端受限，暂无可播放预告片")
		}
		tr := d.Trailers[0]
		u, err := scope.Stream(ctx, tr.URL, media.StreamOptions{Headers: rrHeaders(r.svc.MediaHeaders(), nil), Client: r.svc.MediaClient()}, true)
		if err != nil {
			return PlaySession{}, err
		}
		s.Subtitle, s.StreamURL, s.StreamType, s.DurationSec = "预告·"+tr.Title, u, adaptStreamType(tr.URL), int(tr.Duration.Seconds())
		return s, nil
	}
	if len(d.Episodes) == 0 {
		return PlaySession{}, ErrUpstream(errors.New("未获取到剧集"))
	}
	idx := min(max(req.EpisodeIndex, 0), len(d.Episodes)-1)
	if req.EpisodeID != "" {
		if i := slices.IndexFunc(d.Episodes, func(e rr.Episode) bool { return e.SID == req.EpisodeID || e.ID == req.EpisodeID }); i >= 0 {
			idx = i
		}
	}
	ep := d.Episodes[idx]
	var pb rr.Playback
	fresh := func(p *rr.Playback) bool { return p.ExpiresAt.IsZero() || time.Until(p.ExpiresAt) > time.Minute }
	if ip := d.InitialPlay; ip != nil && ip.URL != "" && fresh(ip) && strings.EqualFold(strings.TrimSpace(ip.EpisodeSID), ep.SID) {
		pb = *ip
	} else if pb, err = r.svc.ResolvePlay(ctx, req.ID, ep.SID, req.Quality, false); err != nil {
		return PlaySession{}, rrError(err)
	}
	if pb.PlayRestricted > 1 {
		return PlaySession{}, ErrUnsupported("该集在网页端受限，暂不支持播放")
	}
	// The desktop retries a CDN that fails to open through Alibaba Cloud's;
	// the proxy opens nothing until the player asks, so ask the CDN here.
	if !r.reachable(ctx, pb) {
		if alt, err := r.svc.ResolvePlay(ctx, req.ID, ep.SID, req.Quality, true); err == nil && alt.URL != "" && alt.PlayRestricted <= 1 {
			pb = alt
		}
	}
	if pb.URL == "" {
		return PlaySession{}, ErrUpstream(errors.New("未返回可播放的视频地址"))
	}
	u, err := scope.Stream(ctx, pb.URL, media.StreamOptions{Headers: rrHeaders(r.svc.MediaHeaders(), pb.Headers), Client: r.svc.MediaClient()}, true)
	if err != nil {
		return PlaySession{}, err
	}
	s.StreamURL, s.StreamType = u, adaptStreamType(pb.URL)
	s.Subtitle, s.CurrentEpisodeIndex = s.Episodes[idx].Title, idx
	s.DurationSec = int(pb.Duration.Seconds())
	if pb.AspectRatio > 0 {
		s.AspectRatio = pb.AspectRatio
		s.IsVertical = pb.AspectRatio < 1
	}
	for _, q := range pb.Qualities {
		label := adaptFirst(q.Label, q.Code)
		if !q.CanPlay && q.CanShowVip {
			label += " VIP"
		}
		s.Qualities = append(s.Qualities, Quality{ID: q.Code, Label: label, Active: q.Code == pb.Quality})
	}
	if r.e.settings.Get().SkipIntroOutro {
		s.SkipIntroSec = int(pb.OpeningLength.Seconds())
	}
	s.ResumePositionSec = r.resume(ctx, req.ID, ep.SID)
	// A VIP starting fresh skips the baked-in pre-roll, as on the desktop.
	if s.ResumePositionSec == 0 && pb.StartingLength > 0 && r.svc.CurrentAccount().IsVIP {
		s.ResumePositionSec = int(pb.StartingLength.Seconds())
	}
	s.Danmaku = DanmakuInfo{Supported: true, Mode: "vod",
		Endpoint: "/api/v1/danmaku?" + url.Values{"source": {string(ModeRenren)}, "id": {req.ID}, "ep": {strconv.Itoa(idx)}}.Encode()}
	if idx+1 < len(d.Episodes) {
		next := r.card(d.Drama)
		next.Episode, next.Subtitle = idx+2, s.Episodes[idx+1].Title
		s.NextCard = &next
	}
	return s, nil
}

// reachable asks pb's CDN for its first bytes.
func (r *renrenMode) reachable(ctx context.Context, pb rr.Playback) bool {
	if pb.URL == "" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, pb.URL, nil)
	if err != nil {
		return false
	}
	for k, v := range rrHeaders(r.svc.MediaHeaders(), pb.Headers) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", "bytes=0-1")
	client := r.svc.MediaClient()
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return resp.StatusCode < 400
}

// resume is where the account's history left ep, 0 when it has none.
func (r *renrenMode) resume(ctx context.Context, dramaID, sid string) int {
	if !r.svc.LoggedIn() {
		return 0
	}
	hctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	pg, err := r.svc.History(hctx, 1, 50)
	if err != nil {
		return 0
	}
	for _, it := range pg.Items {
		if it.DramaID == dramaID && it.EpisodeSID == sid && !it.Finished {
			return int(it.Position.Seconds())
		}
	}
	return 0
}

func rrHeaders(base, extra map[string]string) map[string]string {
	out := map[string]string{"Referer": rr.DefaultWebReferer, "User-Agent": rr.DefaultUserAgent}
	for _, m := range []map[string]string{base, extra} {
		for k, v := range m {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				out[k] = v
			}
		}
	}
	return out
}

func (r *renrenMode) Danmaku(ctx context.Context, id string, ep, seg int) ([]DanmakuItem, error) {
	d, err := r.drama(ctx, id, "")
	if err != nil {
		return nil, err
	}
	if ep < 0 || ep >= len(d.Episodes) {
		return nil, errBadRequest("没有这一集")
	}
	sid := d.Episodes[ep].SID
	all, ok := r.danmaku.get(sid)
	if !ok {
		if all, err = r.svc.Danmaku(ctx, sid, false); err != nil {
			return nil, rrError(err)
		}
		r.danmaku.put(sid, all)
	}
	from, to := time.Duration(seg)*adaptDanmakuSeg, time.Duration(seg+1)*adaptDanmakuSeg
	out := []DanmakuItem{}
	for _, it := range all {
		text := strings.TrimSpace(it.Text)
		if text == "" || it.At < from || it.At >= to {
			continue
		}
		mode := it.Mode
		if mode != 4 && mode != 5 {
			mode = 1
		}
		size := it.FontSize
		if size <= 0 {
			size = 25
		}
		out = append(out, DanmakuItem{TimeSec: it.At.Seconds(), Text: text, Color: adaptColor(it.Color), Mode: mode, Size: size})
	}
	slices.SortStableFunc(out, func(a, b DanmakuItem) int {
		switch {
		case a.TimeSec < b.TimeSec:
			return -1
		case a.TimeSec > b.TimeSec:
			return 1
		}
		return 0
	})
	return out, nil
}

// Interact is 追剧 (collect), the one write the site's web API has.
func (r *renrenMode) Interact(ctx context.Context, in Interaction) (PlayActions, error) {
	if in.Action != "collect" {
		return PlayActions{}, ErrUnsupported("人人视频只支持追剧收藏")
	}
	if !r.svc.LoggedIn() {
		return PlayActions{}, ErrNeedLogin("登录人人视频后才能追剧")
	}
	if err := r.svc.SetFavorite(ctx, in.ID, in.On); err != nil {
		return PlayActions{}, rrError(err)
	}
	r.details.clear()
	return PlayActions{CanCollect: true, Collected: in.On}, nil
}

// rrReportEvery is how often an episode's progress goes to the account.
const rrReportEvery = 15 * time.Second

func (r *renrenMode) Report(ctx context.Context, p ProgressReport) error {
	if !r.svc.LoggedIn() || p.PositionSec <= 0 {
		return nil
	}
	sid := ""
	if p.Ref > 0 {
		sid = strconv.FormatInt(p.Ref, 10)
	}
	epNo := p.EpisodeIndex + 1
	if d, err := r.drama(ctx, p.ID, ""); err == nil && p.EpisodeIndex >= 0 && p.EpisodeIndex < len(d.Episodes) {
		ep := d.Episodes[p.EpisodeIndex]
		sid, epNo = adaptFirst(sid, ep.SID), max(ep.EpisodeNo, epNo)
		if p.Card.Title == "" {
			p.Card.Title = d.Drama.Title
		}
	}
	if sid == "" {
		return nil
	}
	now := time.Now()
	r.mu.Lock()
	last := r.lastReport[p.ID+"/"+sid]
	if !p.Finished && now.Sub(last) < rrReportEvery {
		r.mu.Unlock()
		return nil
	}
	r.lastReport[p.ID+"/"+sid] = now
	r.mu.Unlock()
	pos, dur := time.Duration(p.PositionSec)*time.Second, time.Duration(p.DurationSec)*time.Second
	return r.svc.SaveHistory(ctx, rr.HistoryItem{
		DramaID: p.ID, EpisodeSID: sid, EpisodeNo: epNo, Title: adaptFirst(p.Card.Title, p.ID),
		CoverURL: rawCover(p.Card.Cover), Position: pos, Duration: dur, UpdatedAt: now,
		Finished: p.Finished || (dur > 2*time.Second && pos >= dur-3*time.Second),
	})
}

func (r *renrenMode) Image(ctx context.Context, raw string) ([]byte, string, bool, error) {
	data, err := r.svc.Image(ctx, raw)
	if err != nil {
		return nil, "", false, err
	}
	return data, http.DetectContentType(data), true, nil
}

func (r *renrenMode) Auth(context.Context) AuthState {
	return AuthState{SignedIn: r.svc.LoggedIn(), Account: r.svc.CurrentAccount().Nickname, CanQR: true, CanImport: true}
}

func (r *renrenMode) QRStart(ctx context.Context) (QRStart, error) {
	qr, err := r.svc.QRStart(ctx)
	if err != nil {
		return QRStart{}, err
	}
	return QRStart{SessionID: qr.Mark, QRURL: qr.Content, ExpiresInSec: 120, Hint: "打开人人视频 App 扫码登录"}, nil
}

func (r *renrenMode) QRPoll(ctx context.Context, id string) (QRPoll, error) {
	if id == "" {
		return QRPoll{}, errBadRequest("缺少 sessionId")
	}
	res, err := r.svc.QRPoll(ctx, id)
	if errors.Is(err, rr.ErrQRExpired) {
		return QRPoll{Status: QRExpired, Message: "二维码已过期"}, nil
	}
	if err != nil {
		return QRPoll{}, err
	}
	switch res.Status {
	case rr.QRSuccess:
		r.details.clear()
		return QRPoll{Status: QRConfirmed, Account: res.Account.Nickname}, nil
	case rr.QRExpired:
		return QRPoll{Status: QRExpired, Message: adaptFirst(res.Message, "二维码已过期")}, nil
	}
	return QRPoll{Status: QRWaiting, Message: res.Message}, nil
}

// ImportAuth takes the account's token, as {"token": "..."} or a JSON
// string.
func (r *renrenMode) ImportAuth(ctx context.Context, raw []byte) (AuthState, error) {
	var tok string
	if json.Unmarshal(raw, &tok) != nil {
		var m struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return AuthState{}, errBadRequest("登录数据不是 JSON")
		}
		tok = m.Token
	}
	if tok = strings.TrimSpace(tok); tok == "" {
		return AuthState{}, errBadRequest("缺少 token")
	}
	if _, err := r.svc.SaveToken(ctx, tok); err != nil {
		return AuthState{}, rrError(err)
	}
	r.details.clear()
	return r.Auth(ctx), nil
}

func (r *renrenMode) Logout(ctx context.Context) error {
	r.details.clear()
	return r.svc.Logout(ctx)
}

func (r *renrenMode) Recent(ctx context.Context) ([]hub.Item, error) {
	if !r.svc.LoggedIn() {
		return nil, nil
	}
	pg, err := r.svc.History(ctx, 1, 50)
	if err != nil {
		return nil, err
	}
	out := make([]hub.Item, 0, len(pg.Items))
	for _, it := range pg.Items {
		if it.DramaID == "" {
			continue
		}
		out = append(out, hub.Item{
			Source: hub.Renren, ID: it.DramaID, Episode: it.EpisodeNo, Ref: rrRef(it.EpisodeSID),
			Title: it.Title, Cover: it.CoverURL, Duration: it.Duration, Progress: it.Position, WatchedAt: it.UpdatedAt,
		})
	}
	return out, nil
}

func (r *renrenMode) Trim() {
	r.details.clear()
	r.danmaku.clear()
}
