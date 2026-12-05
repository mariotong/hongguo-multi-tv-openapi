package core

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"douyin/internal/media"
	"douyin/internal/tvbox"
)

// --- detail ---

func (t *tvboxMode) Detail(ctx context.Context, q DetailQuery) (Detail, error) {
	siteKey, vodID, err := splitTVBoxID(q.ID, q.SiteKey)
	if err != nil {
		return Detail{}, err
	}
	switch {
	case strings.HasPrefix(siteKey, tvboxLivePrefix):
		return t.liveDetail(ctx, siteKey, vodID)
	case strings.HasPrefix(siteKey, tvboxRemotePrefix):
		return t.diskDetail(strings.TrimPrefix(siteKey, tvboxRemotePrefix), vodID)
	case strings.HasPrefix(siteKey, tvboxSearchPrefix):
		v, err := t.find(ctx, vodID)
		if err != nil {
			return Detail{}, err
		}
		siteKey, vodID = v.SiteKey, v.ID
	}
	site, err := t.site(ctx, siteKey)
	if err != nil {
		return Detail{}, err
	}
	d, err := t.vodDetail(ctx, site, vodID)
	if err != nil {
		return Detail{}, err
	}
	v := d.Vod
	v.SiteKey, v.SiteName = site.Key, tvFirst(v.SiteName, site.Name)
	out := Detail{
		Card: t.vodCard(v), Description: v.Content, Tags: tvboxSplit(v.TypeName), Year: v.Year, Area: v.Area,
		Actors: tvboxSplit(v.Actor), Routes: tvboxRoutes(d.Routes), Related: []MediaCard{},
		CanCollect: true, Collected: t.store.IsFavorite(site.Key, vodID),
	}
	ri, ei, pos := tvbox.PickDefaultRoute(d.Routes, ""), 0, 0
	if h, ok := t.store.LookupHistory(site.Key, vodID); ok {
		ri = tvbox.PickDefaultRoute(d.Routes, h.RouteFlag)
		if ri < len(d.Routes) && h.EpisodeIdx >= 0 && h.EpisodeIdx < len(d.Routes[ri].Episodes) {
			ei, pos = h.EpisodeIdx, int(h.Position.Seconds())
		}
	}
	if ri < len(out.Routes) {
		out.ResumeRouteID, out.ResumeEpisodeIndex, out.ResumePositionSec = out.Routes[ri].ID, ei, pos
		out.Card.TotalEpisodes = len(out.Routes[ri].Episodes)
	}
	return out, nil
}

// vodDetail is site's detail of vodID, kept a while: play asks for it again.
func (t *tvboxMode) vodDetail(ctx context.Context, site tvbox.Site, vodID string) (*tvbox.VodDetail, error) {
	key := tvboxID(site.Key, vodID)
	t.mu.Lock()
	c, ok := t.details[key]
	t.mu.Unlock()
	if ok && time.Since(c.at) < tvboxCacheTTL {
		return c.d, nil
	}
	ctx, cancel := context.WithTimeout(ctx, siteTimeout(site))
	defer cancel()
	d, err := t.svc.Detail(ctx, site, vodID)
	if err == nil && d == nil {
		err = tvbox.ErrNoPlayableURL
	}
	if err != nil {
		return nil, t.siteErr(site, err)
	}
	if len(d.Routes) == 0 {
		return nil, ErrUnsupported("这部影片没有可播放的剧集")
	}
	t.mu.Lock()
	if len(t.details) >= tvboxDetailCache {
		var oldest string
		for k, v := range t.details {
			if oldest == "" || v.at.Before(t.details[oldest].at) {
				oldest = k
			}
		}
		delete(t.details, oldest)
	}
	t.details[key] = tvboxDetail{d: d, at: time.Now()}
	t.mu.Unlock()
	return d, nil
}

// find is the title on the subscription's sites: the first hit named so,
// else the first hit. Douban's and TMDB's cards open this way.
func (t *tvboxMode) find(ctx context.Context, title string) (tvbox.Vod, error) {
	cfg, err := t.config(ctx)
	if err != nil {
		return tvbox.Vod{}, err
	}
	if cfg == nil {
		return tvbox.Vod{}, errTVBoxNoSource()
	}
	ctx, cancel := context.WithTimeout(ctx, tvboxSearchTimeout)
	defer cancel()
	want := tvboxNorm(title)
	var best tvbox.Vod
	exact := false
	t.svc.SearchSites(ctx, t.searchSites(cfg), title, func(h tvbox.SearchHit) {
		for _, v := range h.Items {
			if exact || v.ID == "" || v.Action != "" || v.Folder {
				continue
			}
			v.SiteKey = tvFirst(v.SiteKey, h.SiteKey)
			if tvboxNorm(v.Title) == want {
				best, exact = v, true
				cancel() // found: the other sites need not finish
			} else if best.ID == "" {
				best = v
			}
		}
	})
	if best.ID == "" {
		return tvbox.Vod{}, errNotFound("片源里没有找到「" + title + "」")
	}
	return best, nil
}

func tvboxNorm(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

func tvboxSplit(s string) []string {
	out := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '，' || r == '/' || r == '、' || r == ' ' || r == '|'
	})
	if out == nil {
		return []string{}
	}
	return out
}

func tvboxRoutes(routes []tvbox.PlayRoute) []Route {
	out := make([]Route, 0, len(routes))
	for i, r := range routes {
		rt := Route{ID: "route-" + strconv.Itoa(i), Name: tvFirst(r.Flag, fmt.Sprintf("线路 %d", i+1)), Episodes: make([]Episode, 0, len(r.Episodes))}
		for j, ep := range r.Episodes {
			rt.Episodes = append(rt.Episodes, Episode{Index: j, ID: strconv.Itoa(j), Title: tvFirst(ep.Name, fmt.Sprintf("第%d集", j+1)), Extra: map[string]any{}})
		}
		out = append(out, rt)
	}
	return out
}

func (t *tvboxMode) diskDetail(libID, filePath string) (Detail, error) {
	lib, ok := t.library(libID)
	if !ok {
		return Detail{}, errNotFound("网盘已被移除")
	}
	card := t.diskCard(lib, filePath)
	out := Detail{
		Card: card, Tags: []string{}, Actors: []string{}, Related: []MediaCard{},
		Routes:        []Route{{ID: "route-0", Name: lib.Kind.Label(), Episodes: []Episode{{Index: 0, ID: "0", Title: path.Base(filePath), Extra: map[string]any{}}}}},
		ResumeRouteID: "route-0", CanCollect: true, Collected: t.store.IsFavorite(tvboxRemotePrefix+lib.ID, filePath),
	}
	if h, ok := t.store.LookupHistory(tvboxRemotePrefix+lib.ID, filePath); ok {
		out.ResumePositionSec = int(h.Position.Seconds())
	}
	return out, nil
}

func (t *tvboxMode) diskCard(lib tvbox.RemoteLibrary, filePath string) MediaCard {
	name := path.Base(filePath)
	return MediaCard{
		Source: ModeTVBox, ID: tvboxID(tvboxRemotePrefix+lib.ID, filePath), Title: strings.TrimSuffix(name, path.Ext(name)),
		Subtitle: lib.Name, Author: lib.Name, AuthorID: tvboxRemotePrefix + lib.ID, CoverFormat: "auto", Aspect: Aspect16x9,
		Extra: map[string]any{"sourceId": lib.ID, "path": filePath},
	}
}

func (t *tvboxMode) library(id string) (tvbox.RemoteLibrary, bool) {
	libs := t.store.LoadState().Libraries
	for _, l := range libs {
		if l.ID == id {
			return l, true
		}
	}
	if id == "" && len(libs) > 0 {
		return libs[0], true
	}
	return tvbox.RemoteLibrary{}, false
}

// --- play ---

func (t *tvboxMode) Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error) {
	siteKey, vodID, err := splitTVBoxID(req.ID, "")
	if err != nil {
		return PlaySession{}, err
	}
	switch {
	case strings.HasPrefix(siteKey, tvboxLivePrefix):
		return t.playLive(ctx, scope, req, siteKey, vodID)
	case strings.HasPrefix(siteKey, tvboxRemotePrefix):
		return t.playDisk(ctx, scope, strings.TrimPrefix(siteKey, tvboxRemotePrefix), vodID)
	case strings.HasPrefix(siteKey, tvboxSearchPrefix):
		v, err := t.find(ctx, vodID)
		if err != nil {
			return PlaySession{}, err
		}
		siteKey, vodID = v.SiteKey, v.ID
	}
	site, err := t.site(ctx, siteKey)
	if err != nil {
		return PlaySession{}, err
	}
	d, err := t.vodDetail(ctx, site, vodID)
	if err != nil {
		return PlaySession{}, err
	}
	hist, seen := t.store.LookupHistory(site.Key, vodID)
	ri := tvboxRouteIndex(d.Routes, req.RouteID, hist.RouteFlag)
	ei := req.EpisodeIndex
	if n, err := strconv.Atoi(req.EpisodeID); err == nil {
		ei = n
	}
	if ei < 0 || ei >= len(d.Routes[ri].Episodes) {
		return PlaySession{}, errBadRequest("这条线路没有第 " + strconv.Itoa(ei+1) + " 集")
	}
	res, ri, err := t.resolve(ctx, site, d.Routes, ri, ei)
	if err != nil {
		return PlaySession{}, err
	}
	if res.Message != "" {
		t.e.events.Emit(EvToast, map[string]string{"message": res.Message, "level": "info"})
	}
	route := d.Routes[ri]
	ep := route.Episodes[min(ei, len(route.Episodes)-1)]
	src, qualities := tvboxStream(res, req.Quality)
	opts := media.StreamOptions{Headers: res.Headers, Client: t.svc.MediaClient(), FilterAds: t.store.LoadState().AdsFiltered()}
	streamHeaders := map[string]string{}
	u, err := scope.Stream(ctx, src, opts, true)
	if err != nil {
		// Some VOD CDNs block cloud server IPs (HTTP 403) when running in remote OpenAPI server mode.
		// Fall back to handing the direct stream URL + headers to the TV player so it plays from the TV's own IP.
		if t.e.exposeMediaHTTP && tvbox.IsDirectMediaURL(src) {
			u = src
			for k, hv := range res.Headers {
				streamHeaders[k] = hv
			}
		} else {
			return PlaySession{}, ErrUpstream(fmt.Errorf("视频流打不开：%w", err))
		}
	}
	v := d.Vod
	s := PlaySession{
		ID: tvboxID(site.Key, vodID), Title: v.Title, Subtitle: tvJoin(ep.Name, route.Flag), Author: site.Name,
		Cover: t.e.ImageURL(ModeTVBox, v.CoverURL), AspectRatio: 16.0 / 9, StreamURL: u, StreamType: tvboxStreamType(u),
		Headers: streamHeaders, Qualities: qualities, Episodes: tvboxRoutes([]tvbox.PlayRoute{route})[0].Episodes,
		CurrentEpisodeIndex: ei, Subtitles: t.subtitles(scope, res), Danmaku: DanmakuInfo{Mode: "vod"},
		Actions: PlayActions{CanCollect: true, Collected: t.store.IsFavorite(site.Key, vodID)},
	}
	for i, r := range d.Routes {
		s.Routes = append(s.Routes, RouteRef{ID: "route-" + strconv.Itoa(i), Name: tvFirst(r.Flag, fmt.Sprintf("线路 %d", i+1)), Active: i == ri})
	}
	if seen && hist.EpisodeIdx == ei && (hist.Duration == 0 || hist.Position < hist.Duration-15*time.Second) {
		s.ResumePositionSec = int(hist.Position.Seconds())
	}
	rule := t.store.GetSkipRule(site.Key, vodID)
	s.SkipIntroSec, s.SkipOutroSec = rule.IntroSec, rule.OutroSec
	t.remember(scope, tvboxSession{siteName: site.Name, flag: route.Flag, epName: ep.Name, title: v.Title, cover: v.CoverURL})
	return s, nil
}

// tvboxRouteIndex is the route asked for (route-N, or its flag), else the
// one last watched, else the best direct one.
func tvboxRouteIndex(routes []tvbox.PlayRoute, id, lastFlag string) int {
	if n, ok := strings.CutPrefix(id, "route-"); ok {
		if i, err := strconv.Atoi(n); err == nil && i >= 0 && i < len(routes) && len(routes[i].Episodes) > 0 {
			return i
		}
	}
	if id != "" {
		lastFlag = id
	}
	return tvbox.PickDefaultRoute(routes, lastFlag)
}

// resolve asks site for episode ei of route ri. A route whose address needs
// a web parse gives way, as on the desktop, to one with direct addresses.
func (t *tvboxMode) resolve(ctx context.Context, site tvbox.Site, routes []tvbox.PlayRoute, ri, ei int) (*tvbox.PlayResult, int, error) {
	res, err := t.play(ctx, site, routes[ri], ei)
	if err != nil {
		return nil, ri, err
	}
	if res.URL != "" && (!res.Parse || tvbox.IsDirectMediaURL(res.URL)) {
		return res, ri, nil
	}
	for i, r := range routes {
		if i != ri && len(r.Episodes) > 0 && tvbox.IsDirectMediaURL(r.Episodes[0].URL) {
			if alt, err := t.play(ctx, site, r, min(ei, len(r.Episodes)-1)); err == nil && alt.URL != "" {
				return alt, i, nil
			}
		}
	}
	if res.URL == "" {
		return nil, ri, tvboxErr(tvbox.ErrNoPlayableURL)
	}
	return nil, ri, tvboxErr(tvbox.ErrNeedWebSniff)
}

func (t *tvboxMode) play(ctx context.Context, site tvbox.Site, route tvbox.PlayRoute, ei int) (*tvbox.PlayResult, error) {
	ctx, cancel := context.WithTimeout(ctx, siteTimeout(site))
	defer cancel()
	res, err := t.svc.Play(ctx, site, route.Flag, route.Episodes[ei].URL)
	if err == nil && res == nil {
		err = tvbox.ErrNoPlayableURL
	}
	if err != nil {
		return nil, t.siteErr(site, err)
	}
	return res, nil
}

// tvboxStream is the address to open, the quality picked by its index in
// res.Streams, and the qualities to pick from.
func tvboxStream(res *tvbox.PlayResult, quality string) (string, []Quality) {
	pick := 0
	if n, err := strconv.Atoi(quality); err == nil && n >= 0 && n < len(res.Streams) && res.Streams[n].URL != "" {
		pick = n
	}
	qs := make([]Quality, 0, len(res.Streams))
	for i, st := range res.Streams {
		qs = append(qs, Quality{ID: strconv.Itoa(i), Label: tvFirst(st.Label, fmt.Sprintf("画质 %d", i+1)), Active: i == pick})
	}
	if pick < len(res.Streams) && res.Streams[pick].URL != "" {
		return res.Streams[pick].URL, qs
	}
	return res.URL, qs
}

// tvboxStreamType is what the proxy serves, which its address's extension
// tells.
func tvboxStreamType(proxied string) string {
	p := proxied
	if u, err := url.Parse(proxied); err == nil {
		p = u.Path
	}
	switch strings.ToLower(path.Ext(p)) {
	case ".m3u8":
		return "hls"
	case ".mpd":
		return "dash"
	}
	return "progressive"
}

// subtitles registers res's external tracks as WebVTT, whatever their
// format (the client parses SRT, VTT and ASS into cues).
func (t *tvboxMode) subtitles(scope *PlayScope, res *tvbox.PlayResult) []Subtitle {
	out := make([]Subtitle, 0, len(res.Subs))
	for i, track := range res.Subs {
		headers := res.Headers
		fetch := func(ctx context.Context) (string, error) {
			cues, err := t.svc.FetchSubtitle(ctx, track, headers)
			if err != nil {
				return "", ErrUpstream(err)
			}
			return tvboxVTT(cues), nil
		}
		out = append(out, Subtitle{
			ID: strconv.Itoa(i), Label: tvFirst(track.Name, track.Lang, fmt.Sprintf("字幕 %d", i+1)), Lang: track.Lang,
			URL: scope.Subtitle("vtt", fetch), Format: "vtt",
		})
	}
	return out
}

func tvboxVTT(cues []tvbox.SubtitleCue) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, c := range cues {
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", tvboxVTTTime(c.Start), tvboxVTTTime(c.End), c.Text)
	}
	return b.String()
}

func tvboxVTTTime(d time.Duration) string {
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

func (t *tvboxMode) playDisk(ctx context.Context, scope *PlayScope, libID, filePath string) (PlaySession, error) {
	lib, ok := t.library(libID)
	if !ok {
		return PlaySession{}, errNotFound("网盘已被移除")
	}
	rctx, cancel := context.WithTimeout(ctx, tvboxRequestTimeout)
	r, err := t.svc.PlayRemote(rctx, lib, filePath)
	cancel()
	if err != nil {
		return PlaySession{}, tvboxErr(err)
	}
	res := &tvbox.PlayResult{URL: r.URL, Headers: r.Headers, Subs: r.Subs}
	opts := media.StreamOptions{Headers: r.Headers, Client: t.svc.MediaClient(), FilterAds: t.store.LoadState().AdsFiltered()}
	u, err := scope.Stream(ctx, r.URL, opts, true)
	if err != nil {
		return PlaySession{}, ErrUpstream(fmt.Errorf("视频流打不开：%w", err))
	}
	card := t.diskCard(lib, filePath)
	key := tvboxRemotePrefix + lib.ID
	s := PlaySession{
		ID: card.ID, Title: card.Title, Subtitle: lib.Name, Author: lib.Name, AspectRatio: 16.0 / 9,
		StreamURL: u, StreamType: tvboxStreamType(u), Headers: map[string]string{}, Qualities: []Quality{},
		Routes: []RouteRef{{ID: "route-0", Name: lib.Kind.Label(), Active: true}}, Episodes: []Episode{},
		Subtitles: t.subtitles(scope, res), Danmaku: DanmakuInfo{Mode: "vod"},
		Actions: PlayActions{CanCollect: true, Collected: t.store.IsFavorite(key, filePath)},
	}
	if h, ok := t.store.LookupHistory(key, filePath); ok {
		s.ResumePositionSec = int(h.Position.Seconds())
	}
	t.remember(scope, tvboxSession{siteName: lib.Name, flag: lib.Kind.Label(), epName: path.Base(filePath), title: card.Title})
	return s, nil
}

func (t *tvboxMode) remember(scope *PlayScope, s tvboxSession) {
	t.mu.Lock()
	t.sessions[scope.id] = s
	t.mu.Unlock()
	scope.OnRelease(func() {
		t.mu.Lock()
		delete(t.sessions, scope.id)
		t.mu.Unlock()
	})
}

// Report keeps the TV's progress in MyTV's own history, which the desktop
// resumes from too.
func (t *tvboxMode) Report(_ context.Context, r ProgressReport) error {
	siteKey, vodID, err := splitTVBoxID(r.ID, "")
	if err != nil || strings.HasPrefix(siteKey, tvboxLivePrefix) || strings.HasPrefix(siteKey, tvboxSearchPrefix) {
		return nil
	}
	t.mu.Lock()
	s := t.sessions[r.SessionID]
	t.mu.Unlock()
	return t.store.SaveHistory(tvbox.HistoryEntry{
		SiteKey: siteKey, SiteName: tvFirst(s.siteName, r.Card.Author), VodID: vodID,
		Title: tvFirst(s.title, r.Card.Title), CoverURL: tvFirst(s.cover, rawCover(r.Card.Cover)),
		RouteFlag: s.flag, EpisodeIdx: r.EpisodeIndex, EpisodeName: s.epName,
		Position: time.Duration(r.PositionSec) * time.Second, Duration: time.Duration(r.DurationSec) * time.Second,
		UpdatedAt: time.Now(),
	})
}

// Interact keeps favorites (collect) in MyTV's store.
func (t *tvboxMode) Interact(ctx context.Context, in Interaction) (PlayActions, error) {
	if in.Action != "collect" {
		return PlayActions{}, ErrUnsupported("MyTV 只能收藏")
	}
	siteKey, vodID, err := splitTVBoxID(in.ID, "")
	if err != nil {
		return PlayActions{}, err
	}
	if t.store.IsFavorite(siteKey, vodID) != in.On {
		e := tvbox.FavoriteEntry{SiteKey: siteKey, VodID: vodID, Title: vodID}
		t.mu.Lock()
		if c, ok := t.details[tvboxID(siteKey, vodID)]; ok {
			e.Title, e.CoverURL, e.Remarks, e.SiteName = c.d.Vod.Title, c.d.Vod.CoverURL, c.d.Vod.Remarks, c.d.Vod.SiteName
		}
		t.mu.Unlock()
		if _, err := t.store.ToggleFavorite(e); err != nil {
			return PlayActions{}, err
		}
	}
	return PlayActions{CanCollect: true, Collected: in.On}, nil
}
