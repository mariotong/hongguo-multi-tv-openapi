package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hgopenapi"
	"douyin/internal/hub"
	"douyin/internal/media"
)

func init() { constructors[ModeHongguo] = newHongguoMode }

// hgOpenAPIService abstracts the Hongguo OpenAPI client so tests can swap a fake.
type hgOpenAPIService interface {
	BaseURL() string
	HasKey() bool
	MediaClient() *http.Client
	Known(id string) (hgopenapi.Series, bool)
	Remember(s hgopenapi.Series)
	Catalog(ctx context.Context, page int, contentType string) (hgopenapi.CatalogPage, error)
	Search(ctx context.Context, query string, page int, contentType string) (hgopenapi.CatalogPage, error)
	Recommendations(ctx context.Context, offset int, sessionID string, shownIDs []string, personalized bool) (hgopenapi.RecommendationPage, error)
	Detail(ctx context.Context, seriesID string) (hgopenapi.SeriesDetail, error)
	Engagement(ctx context.Context, seriesID, videoID string) (hgopenapi.Engagement, error)
	Playback(ctx context.Context, videoID string, maxQuality int) (hgopenapi.Playback, error)
	EpisodeComments(ctx context.Context, seriesID, videoID, cursor string, count int) (hgopenapi.EpisodeCommentsPage, error)
	Danmaku(ctx context.Context, seriesID, videoID string, durationMs, startMs int64) (hgopenapi.DanmakuWindow, error)
	AccountStatus(ctx context.Context) (hgopenapi.AccountStatus, error)
	AccountFavoriteIDs(ctx context.Context) ([]string, error)
	AccountFavoriteState(ctx context.Context, seriesID string) (bool, error)
	SetAccountFavorite(ctx context.Context, seriesID string, favorited bool) (bool, error)
	AccountLikes(ctx context.Context, offset, count int) (hgopenapi.AccountLikesPage, error)
	AccountHistory(ctx context.Context, offset, limit int) (hgopenapi.AccountHistoryPage, error)
}

var newHGOpenAPIService = func(baseURL, apiKey string) (hgOpenAPIService, error) {
	return hgopenapi.New(baseURL, apiKey, nil)
}

// hongguoMode delegates all Hongguo functionality to our custom Hongguo OpenAPI
// (e.g. https://hongguo.example.com), keeping upstream signing, shared account session,
// high-definition playback resolution and media decryption on the OpenAPI server.
type hgCachedPlayback struct {
	pb hgopenapi.Playback
	at time.Time
}

type hgCachedFav struct {
	fav bool
	at  time.Time
}

type hgCachedComments struct {
	page CommentPage
	at   time.Time
}

type hgCachedDanmaku struct {
	items []DanmakuItem
	at    time.Time
}

type hongguoMode struct {
	base
	e *env
	// svc is replaced by ImportAuth while requests run: read it through api().
	svc  hgOpenAPIService
	hist *hgLocalHistory

	details       *adaptCache[hgopenapi.SeriesDetail]
	engCache      *adaptCache[hgopenapi.Engagement]
	playCache     *adaptCache[hgCachedPlayback]
	favCache      *adaptCache[hgCachedFav]
	commentCache  *adaptCache[hgCachedComments]
	danmakuCache  *adaptCache[hgCachedDanmaku]
	imgHTTP       *http.Client
	ranks         hgRankCache
	mu            sync.Mutex
	acctInfo      *hgopenapi.AccountStatus
	acctAt        time.Time
	// metaFlight holds the running warmMeta per series:episode.
	metaFlight    map[string]chan struct{}
	danmakuFlight map[string]chan struct{}
	recAhead      hgRecAhead
}

func newHongguoMode(e *env) (adapter, error) {
	baseURL, apiKey := e.settings.EffectiveHongguo()
	svc, err := newHGOpenAPIService(baseURL, apiKey)
	if err != nil {
		return nil, err
	}
	histPath := ""
	if e.profileDir != "" {
		histPath = filepath.Join(e.profileDir, "hongguo-openapi-history.json")
	}
	return &hongguoMode{
		e:            e,
		svc:          gateAccount(svc),
		hist:         openHGLocalHistory(histPath),
		details:      newAdaptCache[hgopenapi.SeriesDetail](64),
		engCache:     newAdaptCache[hgopenapi.Engagement](128),
		playCache:    newAdaptCache[hgCachedPlayback](64),
		favCache:     newAdaptCache[hgCachedFav](128),
		commentCache: newAdaptCache[hgCachedComments](64),
		danmakuCache: newAdaptCache[hgCachedDanmaku](128),
		imgHTTP:      &http.Client{Timeout: 20 * time.Second},
	}, nil
}

const (
	hgChAccountRec = "recommend_account"
	hgChRecommend  = "recommend"
	hgChShort      = "short"
	hgChComic      = "comic"
	hgChRank       = "rank"
	hgChFavorites  = "favorites"
	hgChLikes      = "likes"
	hgChHistory    = "history"
)

func (h *hongguoMode) api() hgOpenAPIService {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.svc
}

func (h *hongguoMode) Info(ctx context.Context) ModeInfo {
	st := h.Auth(ctx)
	return ModeInfo{
		Ready:      true,
		SignedIn:   st.SignedIn,
		NeedsLogin: !h.api().HasKey(),
	}
}

func (h *hongguoMode) Channels(context.Context) ([]ChannelTab, error) {
	// The TV asks for the channels and then the first one's feed: start that
	// feed now, when the account is known to be signed in (it fails else).
	h.mu.Lock()
	signedIn := h.acctInfo != nil && h.acctInfo.LoggedIn
	h.mu.Unlock()
	if signedIn {
		h.warmRecHead(true)
	}
	return []ChannelTab{
		{ID: hgChAccountRec, Title: "登录推荐", Kind: "grid"},
		{ID: hgChRecommend, Title: "推荐", Kind: "grid"},
		{ID: hgChShort, Title: "短剧", Kind: "grid"},
		{ID: hgChComic, Title: "漫剧", Kind: "grid"},
		{ID: hgChRank, Title: "榜单", Kind: "grid"},
		{ID: hgChFavorites, Title: "账号收藏", Kind: "mine"},
		{ID: hgChLikes, Title: "账号点赞", Kind: "grid"},
		{ID: hgChHistory, Title: "观看历史", Kind: "mine"},
	}, nil
}

func (h *hongguoMode) Feed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	ch := q.Channel
	if ch == "" {
		ch = hgChAccountRec
	}
	switch ch {
	case hgChAccountRec:
		return h.recommendations(ctx, q.Cursor, true)
	case hgChRecommend:
		return h.recommendations(ctx, q.Cursor, false)
	case hgChShort:
		return h.catalog(ctx, q.Cursor, "short")
	case hgChComic:
		return h.catalog(ctx, q.Cursor, "comic")
	case hgChRank:
		return h.rankFeed(ctx, q.Cursor, q.Filter)
	case hgChFavorites:
		return h.favoritesFeed(ctx, q.Cursor)
	case hgChLikes:
		return h.likesFeed(ctx, q.Cursor)
	case hgChHistory:
		return h.historyFeed(ctx, q.Cursor)
	default:
		return FeedPage{}, errNotFound("未知红果频道：" + ch)
	}
}

// fetchRecommendations asks the upstream for the page at cursor.
func (h *hongguoMode) fetchRecommendations(ctx context.Context, cursor string, personalized bool) (FeedPage, error) {
	offset, sessionID, shown := decodeRecCursor(cursor)
	// Never mask personalized account failure with anonymous results.
	page, err := h.api().Recommendations(ctx, offset, sessionID, shown, personalized)
	if err != nil {
		return FeedPage{}, hgOpenAPIError(err)
	}
	for _, s := range page.Items {
		if s.ID != "" && !slices.Contains(shown, s.ID) {
			shown = append(shown, s.ID)
		}
	}
	if len(shown) > 120 {
		shown = shown[len(shown)-120:]
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = encodeRecCursor(page.NextOffset, page.SessionID, shown)
	}
	return FeedPage{
		Items:      h.cards(page.Items),
		NextCursor: nextCursor,
		HasMore:    page.HasMore && nextCursor != "",
	}, nil
}

func (h *hongguoMode) catalog(ctx context.Context, cursor, contentType string) (FeedPage, error) {
	pageNo := 1
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil && n >= 1 {
			pageNo = n
		}
	}
	page, err := h.api().Catalog(ctx, pageNo, contentType)
	if err != nil {
		return FeedPage{}, hgOpenAPIError(err)
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = strconv.Itoa(pageNo + 1)
	}
	return FeedPage{
		Items:      h.cards(page.Items),
		NextCursor: nextCursor,
		HasMore:    page.HasMore,
	}, nil
}

func (h *hongguoMode) favoritesFeed(ctx context.Context, cursor string) (FeedPage, error) {
	pageNo := 1
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil && n >= 1 {
			pageNo = n
		}
	}
	const pageSize = 15
	ids, err := h.api().AccountFavoriteIDs(ctx)
	if err != nil {
		return FeedPage{}, hgOpenAPIError(err)
	}
	start := (pageNo - 1) * pageSize
	if start > len(ids) {
		start = len(ids)
	}
	end := min(start+pageSize, len(ids))
	selected := ids[start:end]

	resolved := make([]hgopenapi.Series, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for i, id := range selected {
		wg.Add(1)
		go func(idx int, seriesID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if s, ok := h.api().Known(seriesID); ok {
				resolved[idx] = s
				return
			}
			det, derr := h.getDetail(ctx, seriesID)
			if derr != nil {
				resolved[idx] = hgopenapi.Series{
					ID:          seriesID,
					Title:       "暂不可用的收藏",
					Description: "作品 " + seriesID + " 的详情暂时不可用",
					Badge:       "详情暂不可用",
				}
				return
			}
			resolved[idx] = det.Series
		}(i, id)
	}
	wg.Wait()

	hasMore := end < len(ids)
	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(pageNo + 1)
	}
	cards := adaptCards(h.cards(resolved))
	if cursor != "" {
		return FeedPage{
			Items:      cards,
			NextCursor: nextCursor,
			HasMore:    hasMore,
		}, nil
	}

	localFavs := h.localCards(h.hist.Favorites())
	return FeedPage{
		Shelves: []Shelf{
			{ID: "account_favorites", Title: fmt.Sprintf("红果账号收藏（%d）", len(ids)), Aspect: Aspect3x4, Items: cards, HasMore: hasMore, Cursor: nextCursor},
			{ID: "local_favorites", Title: "本机追剧", Aspect: Aspect3x4, Items: adaptCards(localFavs)},
		},
	}, nil
}

func (h *hongguoMode) likesFeed(ctx context.Context, cursor string) (FeedPage, error) {
	offset := 0
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil && n >= 0 {
			offset = n
		}
	}
	page, err := h.api().AccountLikes(ctx, offset, 20)
	if err != nil {
		return FeedPage{}, hgOpenAPIError(err)
	}
	cards := h.cards(page.Items)
	for i := range cards {
		if vid := page.LikedVideoIDs[cards[i].ID]; vid != "" {
			if cards[i].Extra == nil {
				cards[i].Extra = map[string]any{}
			}
			cards[i].Extra["likedVideoId"] = vid
		}
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = strconv.Itoa(page.NextOffset)
	}
	return FeedPage{
		Items:      cards,
		NextCursor: nextCursor,
		HasMore:    page.HasMore,
	}, nil
}

func (h *hongguoMode) historyFeed(ctx context.Context, cursor string) (FeedPage, error) {
	offset := 0
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil && n >= 0 {
			offset = n
		}
	}
	page, err := h.api().AccountHistory(ctx, offset, 30)
	if err != nil {
		return FeedPage{}, hgOpenAPIError(err)
	}
	remoteCards := make([]MediaCard, 0, len(page.Items))
	for _, it := range page.Items {
		c := h.card(it.Series)
		c.Episode = it.EpisodeIndex
		c.ProgressSec = it.ProgressSec
		if it.EpisodeIndex > 0 {
			c.Subtitle = fmt.Sprintf("看到第 %d 集", it.EpisodeIndex)
		}
		if it.EpisodeID != "" {
			c.Extra["resumeVideoId"] = it.EpisodeID
		}
		if !it.WatchedAt.IsZero() {
			t := it.WatchedAt
			c.WatchedAt = &t
		}
		remoteCards = append(remoteCards, c)
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = strconv.Itoa(page.NextOffset)
	}
	cards := adaptCards(remoteCards)
	if cursor != "" {
		return FeedPage{
			Items:      cards,
			NextCursor: nextCursor,
			HasMore:    page.HasMore,
		}, nil
	}
	return FeedPage{
		Shelves: []Shelf{
			{ID: "account_history", Title: "红果账号观看历史", Aspect: Aspect3x4, Items: cards, HasMore: page.HasMore, Cursor: nextCursor},
			{ID: "local_recent", Title: "本机最近观看", Aspect: Aspect3x4, Items: adaptCards(h.localCards(h.hist.Recent()))},
		},
	}, nil
}

func (h *hongguoMode) getDetail(ctx context.Context, id string) (hgopenapi.SeriesDetail, error) {
	if det, ok := h.details.get(id); ok {
		return det, nil
	}
	det, err := h.api().Detail(ctx, id)
	if err != nil {
		return hgopenapi.SeriesDetail{}, hgOpenAPIError(err)
	}
	h.details.put(id, det)
	return det, nil
}

const hgRoute = "route-0"

func (h *hongguoMode) Detail(ctx context.Context, q DetailQuery) (Detail, error) {
	det, err := h.getDetail(ctx, q.ID)
	if err != nil {
		return Detail{}, err
	}
	eps := make([]Episode, 0, len(det.Episodes))
	for i, vid := range det.Episodes {
		eps = append(eps, Episode{
			Index: i,
			ID:    vid,
			Title: fmt.Sprintf("第 %d 集", i+1),
		})
	}
	firstVid := ""
	if len(det.Episodes) > 0 {
		firstVid = det.Episodes[0]
	}

	// The detail page waits briefly for counts; Play warms the same
	// caches, so a slow upstream costs the page its counts, not the wait.
	select {
	case <-h.warmMeta(ctx, det.Series.ID, firstVid):
	case <-time.After(hgMetaWait):
	case <-ctx.Done():
	}
	eng, engOK, cloudFav, cloudOK := h.metaState(det.Series.ID, firstVid)

	tags := []string{}
	if det.Series.Category != "" {
		tags = append(tags, det.Series.Category)
	}
	if det.Series.ContentType == "comic" {
		tags = append(tags, "漫剧")
	} else if det.Series.ContentType == "short" {
		tags = append(tags, "短剧")
	}
	if engOK {
		if eng.Favorites != nil {
			tags = append(tags, "收藏 "+formatCount(*eng.Favorites))
		}
		if eng.Likes != nil {
			tags = append(tags, "点赞 "+formatCount(*eng.Likes))
		}
	}

	collected := h.hist.IsFavorited(det.Series.ID)
	if cloudOK {
		collected = cloudFav
	}

	d := Detail{
		Card:          h.card(det.Series),
		Description:   det.Series.Description,
		Tags:          tags,
		Routes:        []Route{{ID: hgRoute, Name: "选集", Episodes: eps}},
		ResumeRouteID: hgRoute,
		CanCollect:    true,
		Collected:     collected,
	}

	// Resume episode from local history, or from likedVideoId / resumeVideoId in Extra.
	if e, ok := h.hist.Get(det.Series.ID); ok && len(det.Episodes) > 0 {
		idx := -1
		if i := slices.Index(det.Episodes, e.EpisodeID); i >= 0 {
			idx = i
		} else if e.EpisodeIndex > 0 && e.EpisodeIndex <= len(det.Episodes) {
			idx = e.EpisodeIndex - 1
		}
		if idx >= 0 {
			if e.Completed {
				d.ResumeEpisodeIndex = min(idx+1, len(det.Episodes)-1)
				d.ResumePositionSec = 0
			} else {
				d.ResumeEpisodeIndex = idx
				d.ResumePositionSec = e.PositionSec
			}
		}
	}
	for _, key := range []string{"likedVideoId", "resumeVideoId"} {
		if raw, ok := q.Extra[key].(string); ok && raw != "" {
			if i := slices.Index(det.Episodes, raw); i >= 0 {
				if i != d.ResumeEpisodeIndex {
					// The local position belongs to another episode.
					d.ResumePositionSec = 0
				}
				d.ResumeEpisodeIndex = i
				break
			}
		}
	}
	return d, nil
}

// Comments reads paginated episode comments via /v1/series/{seriesId}/episodes/{videoId}/comments.
// id accepts either "<seriesId>" (uses episode 1) or "<seriesId>:<videoId>".
func (h *hongguoMode) Comments(ctx context.Context, id, cursor string) (CommentPage, error) {
	seriesID, videoID, hasColon := strings.Cut(id, ":")
	if !hasColon || videoID == "" {
		det, err := h.getDetail(ctx, seriesID)
		if err != nil {
			return CommentPage{}, err
		}
		if len(det.Episodes) == 0 {
			return CommentPage{Items: []Comment{}}, nil
		}
		videoID = det.Episodes[0]
	}
	cacheKey := seriesID + ":" + videoID + ":" + cursor
	if cached, ok := h.commentCache.get(cacheKey); ok && time.Since(cached.at) < 2*time.Minute {
		return cached.page, nil
	}
	// hgAccountGate waits out a busy account; cap each attempt and retry once
	// on transient 5xx so opening comments never hangs 25+ s.
	var (
		page hgopenapi.EpisodeCommentsPage
		err  error
	)
	for attempt := range 2 {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		page, err = h.api().EpisodeComments(cctx, seriesID, videoID, cursor, 20)
		cancel()
		if err == nil || ctx.Err() != nil {
			break
		}
		if attempt == 0 {
			time.Sleep(350 * time.Millisecond)
		}
	}
	if err != nil {
		return CommentPage{}, hgOpenAPIError(err)
	}
	items := make([]Comment, 0, len(page.Items))
	for _, c := range page.Items {
		var createdAt time.Time
		if c.CreatedAt > 0 {
			if c.CreatedAt > 1_000_000_000_000 {
				createdAt = time.UnixMilli(c.CreatedAt)
			} else {
				createdAt = time.Unix(c.CreatedAt, 0)
			}
		}
		items = append(items, Comment{
			ID:         c.ID,
			Author:     c.Author,
			Text:       c.Text,
			TimeText:   adaptTimeText(createdAt),
			LikeCount:  c.Likes,
			ReplyCount: c.ReplyCount,
		})
	}
	var total int64
	if page.Total != nil && *page.Total > 0 {
		total = *page.Total
	}
	res := CommentPage{
		Items:      items,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore && page.NextCursor != "",
		Total:      total,
	}
	h.commentCache.put(cacheKey, hgCachedComments{page: res, at: time.Now()})
	return res, nil
}

func (h *hongguoMode) Search(ctx context.Context, q, cursor string) (SearchSection, error) {
	pageNo := 1
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil && n >= 1 {
			pageNo = n
		}
	}
	var (
		shortPage hgopenapi.CatalogPage
		comicPage hgopenapi.CatalogPage
		shortErr  error
		comicErr  error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); shortPage, shortErr = h.api().Search(ctx, q, pageNo, "short") }()
	go func() { defer wg.Done(); comicPage, comicErr = h.api().Search(ctx, q, pageNo, "comic") }()
	wg.Wait()

	if shortErr != nil && comicErr != nil {
		return SearchSection{}, hgOpenAPIError(shortErr)
	}
	seen := map[string]bool{}
	merged := make([]hgopenapi.Series, 0, len(shortPage.Items)+len(comicPage.Items))
	for _, list := range [][]hgopenapi.Series{shortPage.Items, comicPage.Items} {
		for _, s := range list {
			if s.ID == "" || seen[s.ID] {
				continue
			}
			seen[s.ID] = true
			merged = append(merged, s)
		}
	}
	nextCursor := ""
	if shortPage.HasMore || comicPage.HasMore {
		nextCursor = strconv.Itoa(pageNo + 1)
	}
	return SearchSection{Items: h.cards(merged), NextCursor: nextCursor}, nil
}

func (h *hongguoMode) Play(ctx context.Context, scope *PlayScope, req PlayRequest) (PlaySession, error) {
	det, err := h.getDetail(ctx, req.ID)
	if err != nil {
		return PlaySession{}, err
	}
	if len(det.Episodes) == 0 {
		return PlaySession{}, ErrUpstream(errors.New("该剧暂无可播放分集"))
	}
	idx := min(max(req.EpisodeIndex, 0), len(det.Episodes)-1)
	autoResumed := false
	resumePos := 0
	if req.EpisodeID != "" {
		if i := slices.Index(det.Episodes, req.EpisodeID); i >= 0 {
			idx = i
		}
	} else if raw, ok := req.Extra["likedVideoId"].(string); ok && raw != "" && req.EpisodeIndex == 0 {
		if i := slices.Index(det.Episodes, raw); i >= 0 {
			idx = i
		}
	} else if raw, ok := req.Extra["resumeVideoId"].(string); ok && raw != "" && req.EpisodeIndex == 0 {
		if i := slices.Index(det.Episodes, raw); i >= 0 {
			idx = i
		}
	} else if ar, ok := req.Extra["autoResume"].(bool); ok && ar && req.EpisodeIndex == 0 {
		if e, ok := h.hist.Get(det.Series.ID); ok {
			histIdx := -1
			if i := slices.Index(det.Episodes, e.EpisodeID); i >= 0 {
				histIdx = i
			} else if e.EpisodeIndex > 0 && e.EpisodeIndex <= len(det.Episodes) {
				histIdx = e.EpisodeIndex - 1
			}
			if histIdx >= 0 {
				autoResumed = true
				if e.Completed {
					idx = min(histIdx+1, len(det.Episodes)-1)
					resumePos = 0
				} else {
					idx = histIdx
					resumePos = e.PositionSec
				}
			}
		}
	}
	vid := det.Episodes[idx]
	maxQ := parseQualityChoice(req.Quality)

	// Counts and the cloud favorite never hold up the stream: Play answers
	// with what is cached and warms the rest; the TV asks for them again
	// with the "state" interaction once the video is playing.
	h.warmMeta(ctx, det.Series.ID, vid)

	playKey := fmt.Sprintf("%s:%d", vid, maxQ)
	var pb hgopenapi.Playback
	if cached, ok := h.playCache.get(playKey); ok && time.Since(cached.at) < 4*time.Minute && cached.pb.MediaURL != "" {
		pb = cached.pb
	} else {
		var perr error
		pb, perr = h.api().Playback(ctx, vid, maxQ)
		if perr != nil {
			return PlaySession{}, hgOpenAPIError(perr)
		}
		h.playCache.put(playKey, hgCachedPlayback{pb: pb, at: time.Now()})
	}
	streamURL, err := scope.Stream(ctx, pb.MediaURL, media.StreamOptions{Client: h.api().MediaClient(), SkipPreflight: true}, true)
	if err != nil {
		return PlaySession{}, ErrUpstream(err)
	}

	eps := make([]Episode, 0, len(det.Episodes))
	for i, epID := range det.Episodes {
		eps = append(eps, Episode{Index: i, ID: epID, Title: fmt.Sprintf("第 %d 集", i+1)})
	}

	isVertical := true
	aspectRatio := 9.0 / 16.0
	if pb.Width > 0 && pb.Height > 0 {
		aspectRatio = float64(pb.Width) / float64(pb.Height)
		isVertical = pb.Height > pb.Width
	}

	tags := []string{}
	if det.Series.Category != "" {
		tags = append(tags, det.Series.Category)
	}
	if det.Series.ContentType == "comic" {
		tags = append(tags, "漫剧")
	} else if det.Series.ContentType == "short" {
		tags = append(tags, "短剧")
	}
	if det.Series.Heat != "" {
		tags = append(tags, det.Series.Heat)
	}

	out := PlaySession{
		ID:                  det.Series.ID,
		Title:               det.Series.Title,
		Subtitle:            eps[idx].Title,
		Cover:               h.e.ImageURL(ModeHongguo, hgCompatibleCoverURL(det.Series.CoverURL)),
		Description:         det.Series.Description,
		Tags:                tags,
		Score:               det.Series.Score,
		Badge:               det.Series.Badge,
		IsVertical:          isVertical,
		AspectRatio:         aspectRatio,
		StreamURL:           streamURL,
		StreamType:          "progressive",
		DurationSec:         int(pb.DurationMs / 1000),
		Routes:              []RouteRef{{ID: hgRoute, Name: "选集", Active: true}},
		Episodes:            eps,
		CurrentEpisodeIndex: idx,
		Qualities: []Quality{
			{ID: "1080", Label: "1080P 高清", Active: maxQ == 1080},
			{ID: "720", Label: "720P 标清", Active: maxQ == 720},
			{ID: "480", Label: "480P 流畅", Active: maxQ == 480},
		},
		Danmaku: DanmakuInfo{
			Supported: true,
			Mode:      "vod",
			Endpoint: "/api/v1/danmaku?" + url.Values{
				"source": {string(ModeHongguo)},
				"id":     {det.Series.ID},
				"ep":     {strconv.Itoa(idx)},
			}.Encode(),
		},
		Actions: h.actions(det.Series.ID, vid),
	}
	if autoResumed {
		out.ResumePositionSec = resumePos
	} else if e, ok := h.hist.Get(det.Series.ID); ok && e.EpisodeID == vid && !e.Completed {
		out.ResumePositionSec = e.PositionSec
	}
	if idx+1 < len(eps) {
		next := h.card(det.Series)
		next.Episode = idx + 2
		next.Subtitle = eps[idx+1].Title
		out.NextCard = &next
	}
	return out, nil
}

func (h *hongguoMode) Danmaku(ctx context.Context, id string, ep, seg int) ([]DanmakuItem, error) {
	det, err := h.getDetail(ctx, id)
	if err != nil {
		return nil, err
	}
	if ep < 0 || ep >= len(det.Episodes) {
		return nil, errBadRequest("没有这一集")
	}
	vid := det.Episodes[ep]
	fromMs := int64(seg) * adaptDanmakuSeg.Milliseconds()
	toMs := int64(seg+1) * adaptDanmakuSeg.Milliseconds()

	cacheKey := fmt.Sprintf("%s:%d", vid, seg)
	if cached, ok := h.danmakuCache.get(cacheKey); ok && time.Since(cached.at) < 10*time.Minute {
		return cached.items, nil
	}

	h.mu.Lock()
	if h.danmakuFlight == nil {
		h.danmakuFlight = map[string]chan struct{}{}
	}
	if wait, inflight := h.danmakuFlight[cacheKey]; inflight {
		h.mu.Unlock()
		select {
		case <-wait:
			if cached, ok := h.danmakuCache.get(cacheKey); ok {
				return cached.items, nil
			}
		case <-ctx.Done():
			return []DanmakuItem{}, nil
		}
		h.mu.Lock()
	}
	done := make(chan struct{})
	h.danmakuFlight[cacheKey] = done
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.danmakuFlight, cacheKey)
		h.mu.Unlock()
		close(done)
	}()

	dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	out := []DanmakuItem{}
	seen := map[string]bool{}
	startMs := fromMs

	for range 2 {
		win, err := h.api().Danmaku(dctx, det.Series.ID, vid, adaptDanmakuSeg.Milliseconds(), startMs)
		if err != nil {
			// Danmaku is an optional overlay: degrade gracefully to what we have
			// instead of returning 502/503 when upstream comments are busy.
			break
		}
		for _, c := range win.Comments {
			text := strings.TrimSpace(c.Text)
			if text == "" || c.OffsetMs < fromMs || c.OffsetMs >= toMs {
				continue
			}
			key := c.ID + "|" + text
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, DanmakuItem{
				TimeSec: float64(c.OffsetMs) / 1000.0,
				Text:    text,
				Color:   "#FFFFFF",
				Mode:    1,
				Size:    25,
			})
		}
		if win.NextStartMs <= startMs || win.NextStartMs >= toMs || len(win.Comments) == 0 {
			break
		}
		startMs = win.NextStartMs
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
	h.danmakuCache.put(cacheKey, hgCachedDanmaku{items: out, at: time.Now()})
	return out, nil
}

// Interact writes Hongguo account favorites via PUT /v1/account/favorites/{seriesId}
// and updates local favorite records.
func (h *hongguoMode) Interact(ctx context.Context, in Interaction) (PlayActions, error) {
	if in.Action != "collect" && in.Action != "state" {
		return PlayActions{}, ErrUnsupported("红果短剧只支持追剧收藏")
	}
	det, err := h.getDetail(ctx, in.ID)
	if err != nil {
		return PlayActions{}, err
	}
	vid := ""
	if in.EpisodeIndex >= 0 && in.EpisodeIndex < len(det.Episodes) {
		vid = det.Episodes[in.EpisodeIndex]
	}
	if in.Action == "state" {
		select {
		case <-h.warmMeta(ctx, det.Series.ID, vid):
		case <-ctx.Done():
			return PlayActions{}, ctx.Err()
		}
		return h.actions(det.Series.ID, vid), nil
	}
	fav, err := h.api().SetAccountFavorite(ctx, det.Series.ID, in.On)
	if err != nil {
		return PlayActions{}, hgOpenAPIError(err)
	}
	h.favCache.put(det.Series.ID, hgCachedFav{fav: fav, at: time.Now()})
	h.hist.SetFavorite(det.Series, fav)
	return h.actions(det.Series.ID, vid), nil
}

// hgMetaWait bounds how long Detail waits for an episode's counts and the
// cloud favorite. Play does not wait at all.
const hgMetaWait = 600 * time.Millisecond

// warmMeta fetches an episode's counts and its series' cloud favorite into
// their caches, skipping what is cached. The returned channel closes when
// both are done. One fetch per episode runs at a time (Play warms it and the
// TV's "state" call right after joins it), and it outlives ctx's cancel so
// Play can answer first.
func (h *hongguoMode) warmMeta(ctx context.Context, seriesID, vid string) <-chan struct{} {
	key := seriesID + ":" + vid
	_, engOK := h.engCache.get(key)
	_, favOK := h.cloudFav(seriesID)
	h.mu.Lock()
	defer h.mu.Unlock()
	if ch, ok := h.metaFlight[key]; ok {
		return ch
	}
	ch := make(chan struct{})
	if engOK && favOK {
		close(ch)
		return ch
	}
	if h.metaFlight == nil {
		h.metaFlight = map[string]chan struct{}{}
	}
	h.metaFlight[key] = ch
	ctx = hgBackground(context.WithoutCancel(ctx))
	go func() {
		var wg sync.WaitGroup
		if !engOK {
			wg.Go(func() {
				ectx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if e, err := h.api().Engagement(ectx, seriesID, vid); err == nil {
					h.engCache.put(key, e)
				}
			})
		}
		if !favOK {
			wg.Go(func() {
				fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if f, err := h.api().AccountFavoriteState(fctx, seriesID); err == nil {
					h.favCache.put(seriesID, hgCachedFav{fav: f, at: time.Now()})
				}
			})
		}
		wg.Wait()
		h.mu.Lock()
		delete(h.metaFlight, key)
		h.mu.Unlock()
		close(ch)
	}()
	return ch
}

// cloudFav is the account's favorite state for a series, if fetched in the
// last two minutes.
func (h *hongguoMode) cloudFav(seriesID string) (bool, bool) {
	if f, ok := h.favCache.get(seriesID); ok && time.Since(f.at) < 2*time.Minute {
		return f.fav, true
	}
	return false, false
}

// metaState reads what warmMeta cached.
func (h *hongguoMode) metaState(seriesID, vid string) (eng hgopenapi.Engagement, engOK, fav, favOK bool) {
	eng, engOK = h.engCache.get(seriesID + ":" + vid)
	fav, favOK = h.cloudFav(seriesID)
	return
}

// actions is the player's action state from the caches, the local
// favorite standing in for an unfetched cloud one.
func (h *hongguoMode) actions(seriesID, vid string) PlayActions {
	eng, engOK, fav, favOK := h.metaState(seriesID, vid)
	a := PlayActions{CanCollect: true, Collected: h.hist.IsFavorited(seriesID)}
	if favOK {
		a.Collected = fav
	}
	if engOK {
		if eng.Likes != nil && *eng.Likes > 0 {
			a.LikeCount = *eng.Likes
		}
		if eng.Favorites != nil && *eng.Favorites > 0 {
			a.CollectCount = *eng.Favorites
		}
	}
	return a
}

func (h *hongguoMode) Report(ctx context.Context, r ProgressReport) error {
	det, err := h.getDetail(ctx, r.ID)
	if err != nil {
		return err
	}
	epID := ""
	if r.EpisodeIndex >= 0 && r.EpisodeIndex < len(det.Episodes) {
		epID = det.Episodes[r.EpisodeIndex]
	}
	h.hist.RecordProgress(det.Series, epID, r.EpisodeIndex+1, r.PositionSec, r.Finished)
	return nil
}

func (h *hongguoMode) Image(ctx context.Context, raw string) ([]byte, string, bool, error) {
	var lastErr error
	for _, target := range hgImageFetchCandidates(raw) {
		data, ct, err := h.fetchImageURL(ctx, target)
		if err == nil {
			return data, ct, true, nil
		}
		lastErr = err
	}
	return nil, "", false, lastErr
}

func (h *hongguoMode) fetchImageURL(ctx context.Context, target string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := h.imgHTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("image HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 {
		return nil, "", errors.New("empty image body")
	}
	return data, hgImageType(data), nil
}

// hgCompatibleCoverURL rewrites signed Hongguo HEIC covers (fqnovelpic.com /
// byteimg.com /novel-pic/<id>~...heic) to the unsigned JPEG variant on
// ByteDance's image CDN so Android TVs without HEIC still-image decoding render
// every cover natively.
func hgCompatibleCoverURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	lowerPath := strings.ToLower(u.Path)
	if !strings.HasSuffix(lowerPath, ".heic") && !strings.HasSuffix(lowerPath, ".heif") && !strings.HasSuffix(lowerPath, ".avif") {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".fqnovelpic.com") && !strings.HasSuffix(host, ".byteimg.com") {
		return raw
	}
	if !strings.HasPrefix(u.Path, "/novel-pic/") || !strings.Contains(u.Path, "~") {
		return raw
	}
	return "https://p3-novel.byteimg.com" + strings.SplitN(u.Path, "~", 2)[0] + "~tplv-shrink:640:0.jpeg"
}

// hgSmallCoverURL is a Hongguo cover at about the width the TV shows it,
// "" for an address it cannot resize. Covers come 640 wide (158 KB as JPEG,
// measured 2026-12-05) for cards some 280 px wide; 480-wide WebP is 83 KB.
func hgSmallCoverURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".fqnovelpic.com") && !strings.HasSuffix(host, ".byteimg.com") {
		return ""
	}
	if !strings.HasPrefix(u.Path, "/novel-pic/") || !strings.Contains(u.Path, "~") {
		return ""
	}
	return "https://p3-novel.byteimg.com" + strings.SplitN(u.Path, "~", 2)[0] + "~tplv-shrink:480:0.webp"
}

// hgImageFetchCandidates are the addresses to try for a cover, best first.
func hgImageFetchCandidates(raw string) []string {
	out := hgCoverAddresses(raw)
	if small := hgSmallCoverURL(raw); small != "" {
		out = append([]string{small}, out...)
	}
	return out
}

func hgCoverAddresses(raw string) []string {
	alt := hgCompatibleCoverURL(raw)
	if alt != raw {
		out := []string{alt}
		if strings.HasSuffix(alt, ".jpeg") {
			out = append(out, strings.TrimSuffix(alt, ".jpeg")+".image")
		}
		return append(out, raw)
	}
	if strings.HasSuffix(raw, "~tplv-shrink:640:0.jpeg") {
		return []string{raw, strings.TrimSuffix(raw, ".jpeg") + ".image"}
	}
	return []string{raw}
}

func hgImageType(data []byte) string {
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx", "mif1", "msf1":
			return "image/heic"
		case "avif", "avis":
			return "image/avif"
		}
	}
	return http.DetectContentType(data)
}

func (h *hongguoMode) Auth(ctx context.Context) AuthState {
	if !h.api().HasKey() {
		return AuthState{SignedIn: false, Account: "未配置红果 OpenAPI Key", CanQR: false}
	}
	h.mu.Lock()
	if h.acctInfo != nil && time.Since(h.acctAt) < 30*time.Second {
		st := *h.acctInfo
		h.mu.Unlock()
		return AuthState{SignedIn: st.LoggedIn, Account: st.DisplayName, CanQR: false}
	}
	h.mu.Unlock()

	actx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	st, err := h.api().AccountStatus(actx)
	if err != nil {
		return AuthState{SignedIn: false, Account: err.Error(), CanQR: false}
	}
	h.mu.Lock()
	h.acctInfo = &st
	h.acctAt = time.Now()
	h.mu.Unlock()
	return AuthState{SignedIn: st.LoggedIn, Account: st.DisplayName, CanQR: false}
}

func (h *hongguoMode) QRStart(context.Context) (QRStart, error) {
	return QRStart{}, ErrUnsupported("红果账号由 OpenAPI 服务端托管，请在设置中配置 OpenAPI 地址和 Key")
}

// ImportAuth allows configuring Hongguo OpenAPI baseUrl/apiKey via JSON or raw key string.
func (h *hongguoMode) ImportAuth(ctx context.Context, raw []byte) (AuthState, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return AuthState{}, errBadRequest("缺少 OpenAPI Key 或配置 JSON")
	}
	var cfg struct {
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
		Key     string `json:"key"`
	}
	baseURL, apiKey := "", ""
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &cfg) == nil {
		baseURL = strings.TrimSpace(cfg.BaseURL)
		apiKey = strings.TrimSpace(cfg.APIKey)
		if apiKey == "" {
			apiKey = strings.TrimSpace(cfg.Key)
		}
	} else {
		apiKey = trimmed
	}
	if apiKey == "" {
		return AuthState{}, errBadRequest("缺少 apiKey")
	}
	if baseURL == "" {
		baseURL, _ = h.e.settings.EffectiveHongguo()
	}
	svc, err := newHGOpenAPIService(baseURL, apiKey)
	if err != nil {
		return AuthState{}, errBadRequest(err.Error())
	}
	if err := h.e.settings.SetHongguo(baseURL, apiKey); err != nil {
		return AuthState{}, err
	}
	h.mu.Lock()
	h.svc = gateAccount(svc)
	h.acctInfo = nil
	h.mu.Unlock()
	// Favorite state belongs to the old account; playback URLs to the old base.
	h.favCache.clear()
	h.playCache.clear()
	h.recAhead.reset()
	return h.Auth(ctx), nil
}

func (h *hongguoMode) Recent(context.Context) ([]hub.Item, error) {
	entries := h.hist.Recent()
	out := make([]hub.Item, 0, len(entries))
	for _, e := range entries {
		out = append(out, hub.Item{
			Source:    hub.Hongguo,
			ID:        e.SeriesID,
			Episode:   e.EpisodeIndex,
			Title:     e.Title,
			Cover:     hgCompatibleCoverURL(e.CoverURL),
			Progress:  time.Duration(e.PositionSec) * time.Second,
			WatchedAt: e.UpdatedAt,
		})
	}
	return out, nil
}

func (h *hongguoMode) Trim() {
	h.details.clear()
	h.engCache.clear()
	h.playCache.clear()
	h.favCache.clear()
	h.commentCache.clear()
	h.danmakuCache.clear()
}

func (h *hongguoMode) Close() {
	_ = h.hist.Flush()
}

// --- card & cursor helpers ---

func (h *hongguoMode) cards(ss []hgopenapi.Series) []MediaCard {
	out := make([]MediaCard, 0, len(ss))
	for _, s := range ss {
		if s.ID != "" {
			out = append(out, h.card(s))
		}
	}
	return out
}

func (h *hongguoMode) card(s hgopenapi.Series) MediaCard {
	subtitle := s.Badge
	if subtitle == "" && s.EpisodeCount > 0 {
		subtitle = fmt.Sprintf("全 %d 集", s.EpisodeCount)
	}
	badge := s.Badge
	if badge == "" {
		badge = s.Category
	}
	if s.Heat != "" && badge != "" && !strings.Contains(badge, s.Heat) {
		subtitle = s.Heat
	}
	coverURL := hgCompatibleCoverURL(s.CoverURL)
	return MediaCard{
		Source:        ModeHongguo,
		ID:            s.ID,
		Title:         s.Title,
		Subtitle:      subtitle,
		Cover:         h.e.ImageURL(ModeHongguo, coverURL),
		CoverFormat:   hgCoverFormat(coverURL),
		Aspect:        Aspect3x4,
		Badge:         badge,
		Score:         s.Score,
		TotalEpisodes: s.EpisodeCount,
		IsVertical:    true,
		Extra:         map[string]any{"contentType": s.ContentType},
	}
}

func (h *hongguoMode) localCards(entries []hgLocalEntry) []MediaCard {
	out := make([]MediaCard, 0, len(entries))
	for _, e := range entries {
		c := h.card(hgopenapi.Series{
			ID:           e.SeriesID,
			Title:        e.Title,
			CoverURL:     e.CoverURL,
			EpisodeCount: e.EpisodeCount,
		})
		c.Episode = e.EpisodeIndex
		c.ProgressSec = e.PositionSec
		if e.EpisodeIndex > 0 {
			c.Subtitle = fmt.Sprintf("看到第 %d 集", e.EpisodeIndex)
		}
		if !e.UpdatedAt.IsZero() {
			t := e.UpdatedAt.UTC()
			c.WatchedAt = &t
		}
		out = append(out, c)
	}
	return out
}

func hgCoverFormat(u string) string {
	if strings.Contains(strings.ToLower(u), "heic") {
		return "heic"
	}
	return "auto"
}

func hgOpenAPIError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *hgopenapi.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized:
			return &Error{Status: http.StatusUnauthorized, Code: "need_login", Message: apiErr.Message, Action: ActionLogin}
		case http.StatusForbidden:
			return &Error{Status: http.StatusForbidden, Code: "forbidden", Message: apiErr.Message, Action: ActionNone}
		case http.StatusTooManyRequests:
			return &Error{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: apiErr.Message, Action: ActionRetry}
		case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return &Error{Status: apiErr.Status, Code: "upstream", Message: apiErr.Message, Action: ActionRetry}
		default:
			return &Error{Status: http.StatusBadGateway, Code: "upstream", Message: apiErr.Message, Action: ActionRetry}
		}
	}
	if strings.Contains(err.Error(), "未配置 TV OpenAPI Key") {
		return &Error{Status: http.StatusUnauthorized, Code: "need_login", Message: err.Error(), Action: ActionLogin}
	}
	return ErrUpstream(err)
}

func parseQualityChoice(raw string) int {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "480", "480p", "sd":
		return 480
	case "720", "720p", "hd":
		return 720
	default:
		return 1080
	}
}

func formatCount(n int64) string {
	if n >= 10000 {
		return fmt.Sprintf("%.1f万", float64(n)/10000.0)
	}
	return strconv.FormatInt(n, 10)
}

type recCursor struct {
	Offset    int      `json:"o"`
	SessionID string   `json:"s,omitempty"`
	Shown     []string `json:"i,omitempty"`
}

func encodeRecCursor(offset int, sessionID string, shown []string) string {
	b, _ := json.Marshal(recCursor{Offset: offset, SessionID: sessionID, Shown: shown})
	return string(b)
}

func decodeRecCursor(raw string) (int, string, []string) {
	if raw == "" {
		return 0, "", nil
	}
	var c recCursor
	if json.Unmarshal([]byte(raw), &c) == nil {
		return c.Offset, c.SessionID, c.Shown
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n, "", nil
	}
	return 0, "", nil
}

// --- lightweight local history / favorites store (no dependency on internal/hg) ---

type hgLocalEntry struct {
	SeriesID     string    `json:"seriesId"`
	Title        string    `json:"title"`
	CoverURL     string    `json:"coverUrl"`
	EpisodeCount int       `json:"episodeCount"`
	EpisodeID    string    `json:"episodeId"`
	EpisodeIndex int       `json:"episodeIndex"`
	PositionSec  int       `json:"positionSec"`
	Completed    bool      `json:"completed,omitempty"`
	Favorited    bool      `json:"favorited"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

type hgLocalHistory struct {
	path    string
	mu      sync.Mutex
	entries map[string]hgLocalEntry
	dirty   bool
	timer   *time.Timer // pending write, hgHistoryWriteDelay after a change
	saveMu  sync.Mutex  // one write at a time: a stale snapshot never lands last
}

// hgHistoryWriteDelay batches the writes: every playing TV reports progress
// each 5 s, and each write is the whole history.
const hgHistoryWriteDelay = 1500 * time.Millisecond

func openHGLocalHistory(path string) *hgLocalHistory {
	s := &hgLocalHistory{path: path, entries: map[string]hgLocalEntry{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			var list []hgLocalEntry
			if json.Unmarshal(b, &list) == nil {
				for _, e := range list {
					if e.SeriesID != "" {
						s.entries[e.SeriesID] = e
					}
				}
			}
		}
	}
	return s
}

func (s *hgLocalHistory) Get(id string) (hgLocalEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	return e, ok
}

func (s *hgLocalHistory) IsFavorited(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id].Favorited
}

func (s *hgLocalHistory) SetFavorite(series hgopenapi.Series, fav bool) {
	s.mu.Lock()
	e := s.entries[series.ID]
	e.SeriesID = series.ID
	if series.Title != "" {
		e.Title = series.Title
	}
	if series.CoverURL != "" {
		e.CoverURL = series.CoverURL
	}
	if series.EpisodeCount > 0 {
		e.EpisodeCount = series.EpisodeCount
	}
	e.Favorited = fav
	e.UpdatedAt = time.Now().UTC()
	s.entries[series.ID] = e
	s.changedLocked()
	s.mu.Unlock()
}

func (s *hgLocalHistory) RecordProgress(series hgopenapi.Series, epID string, epIdx, posSec int, completed bool) {
	s.mu.Lock()
	e := s.entries[series.ID]
	e.SeriesID = series.ID
	if series.Title != "" {
		e.Title = series.Title
	}
	if series.CoverURL != "" {
		e.CoverURL = series.CoverURL
	}
	if series.EpisodeCount > 0 {
		e.EpisodeCount = series.EpisodeCount
	}
	if epID != "" {
		e.EpisodeID = epID
	}
	if epIdx > 0 {
		e.EpisodeIndex = epIdx
	}
	e.PositionSec = posSec
	e.Completed = completed
	e.UpdatedAt = time.Now().UTC()
	s.entries[series.ID] = e
	s.changedLocked()
	s.mu.Unlock()
}

// changedLocked schedules a write; the caller holds mu.
func (s *hgLocalHistory) changedLocked() {
	s.dirty = true
	if s.path == "" || s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(hgHistoryWriteDelay, func() {
		s.mu.Lock()
		s.timer = nil
		s.mu.Unlock()
		_ = s.Flush()
	})
}

func (s *hgLocalHistory) Favorites() []hgLocalEntry {
	return s.sorted(func(e hgLocalEntry) bool { return e.Favorited })
}

func (s *hgLocalHistory) Recent() []hgLocalEntry {
	return s.sorted(func(e hgLocalEntry) bool { return e.EpisodeIndex > 0 || e.PositionSec > 0 })
}

func (s *hgLocalHistory) sorted(pred func(hgLocalEntry) bool) []hgLocalEntry {
	s.mu.Lock()
	out := make([]hgLocalEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if pred(e) {
			out = append(out, e)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b hgLocalEntry) int {
		if a.UpdatedAt.After(b.UpdatedAt) {
			return -1
		}
		if a.UpdatedAt.Before(b.UpdatedAt) {
			return 1
		}
		return strings.Compare(a.SeriesID, b.SeriesID)
	})
	return out
}

// Flush writes what is still owed to disk.
func (s *hgLocalHistory) Flush() error {
	if s.path == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	list := make([]hgLocalEntry, 0, len(s.entries))
	for _, e := range s.entries {
		list = append(list, e)
	}
	s.dirty = false
	s.mu.Unlock()
	b, err := json.MarshalIndent(list, "", "  ")
	if err == nil {
		err = writeFileAtomic(s.path, b)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true // still owed
		s.mu.Unlock()
	}
	return err
}
