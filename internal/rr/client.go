package rr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxJSONBodyBytes  = 8 << 20
	maxImageBodyBytes = 16 << 20

	defaultPlayMinInterval  = 900 * time.Millisecond
	defaultRateLimitBackoff = 1200 * time.Millisecond
	clockOffsetTTL          = 5 * time.Minute
	defaultPlayURLExpiry    = 3 * time.Hour
)

var _ Service = (*Client)(nil)

// Client calls Renren Video Web PC APIs over pure Go net/http.
type Client struct {
	cfg               Config
	http              *http.Client
	mediaHTTP         *http.Client
	apiBase           string
	fallbackBase      string
	danmuBase         string
	fallbackDanmuBase string

	mu            sync.RWMutex
	deviceID      string
	token         string
	account       Account
	clockOffsetMs int64
	clockSyncedAt time.Time

	playGate    sync.Mutex
	nextPlayAt  time.Time
	playMinGap  time.Duration
	retry429Gap time.Duration

	nowFn func() time.Time
}

// New constructs a Renren Video client using cfg.
func New(cfg Config) *Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
	}
	if !cfg.Direct {
		tr.Proxy = http.ProxyFromEnvironment
	}
	hc := &http.Client{
		Transport: tr,
		Timeout:   20 * time.Second,
	}
	// Media streaming omits a total request timeout so long episodes stream
	// cleanly through internal/media's loopback proxy.
	mediaHC := &http.Client{Transport: tr}

	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	fallbackBase := strings.TrimRight(strings.TrimSpace(cfg.FallbackBase), "/")
	if fallbackBase == "" && apiBase == DefaultAPIBase {
		fallbackBase = FallbackAPIBase
	}
	danmuBase := strings.TrimRight(strings.TrimSpace(cfg.DanmuBase), "/")
	if danmuBase == "" {
		danmuBase = DefaultDanmuBase
	}
	fallbackDanmu := ""
	if danmuBase == DefaultDanmuBase {
		fallbackDanmu = FallbackDanmuBase
	}

	playGap := defaultPlayMinInterval
	retryGap := defaultRateLimitBackoff
	if isLoopbackURL(apiBase) {
		playGap = 0
		retryGap = 20 * time.Millisecond
	}

	c := &Client{
		cfg:               cfg,
		http:              hc,
		mediaHTTP:         mediaHC,
		apiBase:           apiBase,
		fallbackBase:      fallbackBase,
		danmuBase:         danmuBase,
		fallbackDanmuBase: fallbackDanmu,
		playMinGap:        playGap,
		retry429Gap:       retryGap,
	}
	c.loadSession()
	return c
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (c *Client) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *Client) adjustedTimestampMs() int64 {
	now := c.now()
	c.mu.RLock()
	offset := c.clockOffsetMs
	synced := c.clockSyncedAt
	c.mu.RUnlock()
	if !synced.IsZero() && now.Sub(synced) < clockOffsetTTL {
		return now.UnixMilli() + offset
	}
	return now.UnixMilli()
}

func (c *Client) recordServerTimestamp(hdr http.Header) {
	raw := strings.TrimSpace(hdr.Get("servertimestamp"))
	if raw == "" {
		return
	}
	serverMs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || serverMs <= 0 {
		return
	}
	now := c.now()
	c.mu.Lock()
	c.clockOffsetMs = serverMs - now.UnixMilli()
	c.clockSyncedAt = now
	c.mu.Unlock()
}

func (c *Client) waitPlaySlot(ctx context.Context) error {
	gap := c.playMinGap
	if gap <= 0 {
		return nil
	}
	c.playGate.Lock()
	now := c.now()
	var wait time.Duration
	if now.Before(c.nextPlayAt) {
		wait = c.nextPlayAt.Sub(now)
		c.nextPlayAt = c.nextPlayAt.Add(gap)
	} else {
		c.nextPlayAt = now.Add(gap)
	}
	slot := c.nextPlayAt
	c.playGate.Unlock()

	if wait <= 0 {
		return nil
	}
	err := sleepContext(ctx, wait)
	if err != nil {
		// A canceled wait (the viewer moved on) gives its slot back when no
		// later call queued behind it, so it does not delay the next play.
		c.playGate.Lock()
		if c.nextPlayAt.Equal(slot) {
			c.nextPlayAt = slot.Add(-gap)
		}
		c.playGate.Unlock()
	}
	return err
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type apiEnvelope struct {
	Code         flexString      `json:"code"`
	Msg          string          `json:"msg"`
	RecordsTotal flexInt64       `json:"recordsTotal"`
	Data         json.RawMessage `json:"data"`
}

type apiError struct {
	Code string
	Msg  string
}

func (e *apiError) Error() string {
	if msg := strings.TrimSpace(e.Msg); msg != "" {
		return fmt.Sprintf("rr api (%s): %s", e.Code, msg)
	}
	return fmt.Sprintf("rr api (%s)", e.Code)
}

func (e *apiError) Unwrap() error {
	switch e.Code {
	case "1024", "10032":
		return ErrNeedLogin
	case "2002":
		return ErrQRExpired
	}
	return nil
}

// doAPI executes a signed Renren API request with servertimestamp clock sync,
// optional play-endpoint pacing, single 429 retry, primary->fallback failover
// on transport/5xx errors, and AES-128-ECB response decryption.
func (c *Client) doAPI(ctx context.Context, method, path string, query url.Values, body any, pacePlay bool, tokenOverride string) (apiEnvelope, error) {
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return apiEnvelope{}, err
		}
		bodyBytes = b
	}

	if pacePlay {
		if err := c.waitPlaySlot(ctx); err != nil {
			return apiEnvelope{}, err
		}
	}

	bases := []string{c.apiBase}
	if c.fallbackBase != "" && c.fallbackBase != c.apiBase {
		bases = append(bases, c.fallbackBase)
	}

	var lastErr error
	for baseIdx, base := range bases {
		status, raw, err := c.doSignedHTTP(ctx, base, method, path, query, bodyBytes, tokenOverride)
		if err == nil && status == http.StatusTooManyRequests {
			if serr := sleepContext(ctx, c.retry429Gap); serr != nil {
				return apiEnvelope{}, serr
			}
			status, raw, err = c.doSignedHTTP(ctx, base, method, path, query, bodyBytes, tokenOverride)
			if err == nil && status == http.StatusTooManyRequests {
				return apiEnvelope{}, ErrRateLimited
			}
		}

		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return apiEnvelope{}, err
			}
			if baseIdx+1 < len(bases) {
				continue
			}
			return apiEnvelope{}, err
		}
		if status >= 500 && status <= 599 {
			lastErr = fmt.Errorf("rr HTTP %d", status)
			if baseIdx+1 < len(bases) {
				continue
			}
			return apiEnvelope{}, lastErr
		}
		if status < 200 || status >= 300 {
			return apiEnvelope{}, fmt.Errorf("rr HTTP %d", status)
		}

		plain, err := DecryptResponse(raw)
		if err != nil {
			return apiEnvelope{}, err
		}
		var env apiEnvelope
		if err := json.Unmarshal(plain, &env); err != nil {
			return apiEnvelope{}, fmt.Errorf("rr: decode api envelope: %w", err)
		}
		code := env.Code.String()
		if code == "" || code == "0000" || code == "00000" {
			return env, nil
		}
		return env, &apiError{Code: code, Msg: env.Msg}
	}
	if lastErr != nil {
		return apiEnvelope{}, lastErr
	}
	return apiEnvelope{}, errors.New("rr: request failed")
}

func (c *Client) doSignedHTTP(ctx context.Context, base, method, path string, query url.Values, bodyBytes []byte, tokenOverride string) (int, []byte, error) {
	sortedQ := encodeSortedQuery(query)
	fullURL := base + path
	if sortedQ != "" {
		fullURL += "?" + sortedQ
	}

	c.mu.RLock()
	aliID := c.deviceID
	tok := c.token
	c.mu.RUnlock()
	if tokenOverride != "" {
		tok = tokenOverride
	}

	ts := strconv.FormatInt(c.adjustedTimestampMs(), 10)
	sig := SignRequest(method, aliID, ts, path, sortedQ)

	var bodyReader io.Reader
	if bodyBytes != nil {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("Origin", DefaultWebOrigin)
	req.Header.Set("Referer", DefaultWebReferer)
	req.Header.Set("clientType", clientType)
	req.Header.Set("ct", clientType)
	req.Header.Set("clientVersion", clientVersion)
	req.Header.Set("cv", clientVersion)
	req.Header.Set("deviceId", aliID)
	req.Header.Set("umid", aliID)
	req.Header.Set("aliId", aliID)
	req.Header.Set("uet", "9")
	req.Header.Set("token", tok)
	req.Header.Set("t", ts)
	req.Header.Set("x-ca-sign", sig)
	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	c.recordServerTimestamp(resp.Header)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// --- Discovery & Catalog ---

// Categories fetches top-level navigation channels from /m-station/app/category.
func (c *Client) Categories(ctx context.Context) ([]Channel, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/app/category", nil, nil, false, "")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID     flexString `json:"id"`
		Name   string     `json:"name"`
		Target string     `json:"target"`
	}
	if err := json.Unmarshal(env.Data, &raw); err != nil {
		return nil, fmt.Errorf("rr: parse categories: %w", err)
	}
	out := make([]Channel, 0, len(raw))
	for _, it := range raw {
		name := strings.TrimSpace(it.Name)
		if name == "" {
			continue
		}
		target := strings.TrimSpace(it.Target)
		pos := target
		if pos == "" {
			pos = "CHANNEL_INDEX"
		}
		out = append(out, Channel{
			ID:       it.ID.String(),
			Name:     name,
			Position: pos,
			Target:   target,
		})
	}
	return out, nil
}

// HomePage fetches one page of banners and curated shelves for position.
func (c *Client) HomePage(ctx context.Context, position string, pageNum int) (HomePage, error) {
	pos := strings.TrimSpace(position)
	if pos == "" {
		pos = "CHANNEL_INDEX"
	}
	if pageNum < 1 {
		pageNum = 1
	}
	q := url.Values{
		"position":          {pos},
		"pageNum":           {strconv.Itoa(pageNum)},
		"personalRecommend": {"0"},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/app/page", q, nil, false, "")
	if err != nil {
		return HomePage{}, err
	}
	var payload struct {
		BannerTop []struct {
			ID           flexString `json:"id"`
			Name         string     `json:"name"`
			Title        string     `json:"title"`
			FilmTitle    string     `json:"filmTitle"`
			FilmSubtitle string     `json:"filmSubtitle"`
			ImgURL       string     `json:"imgUrl"`
			WebImgURL    string     `json:"webImgUrl"`
			MobileImgURL string     `json:"mobileImgUrl"`
			Cover        string     `json:"cover"`
			TargetURL    flexString `json:"targetUrl"`
			RedirectURL  string     `json:"redirectUrl"`
			DramaID      flexString `json:"dramaId"`
			Type         string     `json:"type"`
		} `json:"bannerTop"`
		Sections []struct {
			ID              flexString        `json:"id"`
			Name            string            `json:"name"`
			SectionType     string            `json:"sectionType"`
			SectionContents []json.RawMessage `json:"sectionContents"`
			Content         []rawDrama        `json:"content"`
			DramaList       []rawDrama        `json:"dramaList"`
		} `json:"sections"`
		IsEnd flexBool `json:"isEnd"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return HomePage{}, fmt.Errorf("rr: parse home page: %w", err)
	}

	banners := make([]Banner, 0, len(payload.BannerTop))
	for _, b := range payload.BannerTop {
		dramaID := extractBannerDramaID(b.DramaID.String(), b.TargetURL.String(), b.RedirectURL, b.Type)
		title := firstNonEmpty(b.Name, b.FilmTitle, b.Title)
		subtitle := ""
		if strings.TrimSpace(b.Title) != "" && strings.TrimSpace(b.Title) != title {
			subtitle = strings.TrimSpace(b.Title)
		} else {
			subtitle = strings.TrimSpace(b.FilmSubtitle)
		}
		cover := NormalizeImageURL(firstNonEmpty(b.WebImgURL, b.ImgURL, b.Cover, b.MobileImgURL), false)
		if title == "" && cover == "" {
			continue
		}
		banners = append(banners, Banner{
			ID:       b.ID.String(),
			DramaID:  dramaID,
			Title:    title,
			Subtitle: subtitle,
			CoverURL: cover,
		})
	}

	var flow *InfoFlow
	sections := make([]Section, 0, len(payload.Sections))
	for _, s := range payload.Sections {
		if s.SectionType == "INFO_FLOW" || s.SectionType == "PLAYLET_INFO_FLOW" {
			flow = &InfoFlow{
				ComponentID: s.ID.String(),
				Name:        strings.TrimSpace(s.Name),
				Playlet:     s.SectionType == "PLAYLET_INFO_FLOW",
			}
			continue
		}
		var items []Drama
		seen := make(map[string]bool)
		addDrama := func(d Drama) {
			if d.ID == "" || d.Title == "" || seen[d.ID] {
				return
			}
			seen[d.ID] = true
			items = append(items, d)
		}
		for _, rawItem := range s.SectionContents {
			// TOP sections wrap drama lists inside each tab's `series` field.
			var nested struct {
				Series []rawDrama `json:"series"`
			}
			if json.Unmarshal(rawItem, &nested) == nil && len(nested.Series) > 0 {
				for _, rd := range nested.Series {
					addDrama(rd.toDrama())
				}
				continue
			}
			var rd rawDrama
			if json.Unmarshal(rawItem, &rd) == nil {
				addDrama(rd.toDrama())
			}
		}
		for _, rd := range s.Content {
			addDrama(rd.toDrama())
		}
		for _, rd := range s.DramaList {
			addDrama(rd.toDrama())
		}
		if len(items) == 0 {
			continue
		}
		sections = append(sections, Section{
			ID:    s.ID.String(),
			Name:  strings.TrimSpace(s.Name),
			Items: items,
		})
	}

	return HomePage{
		Banners:  banners,
		Sections: sections,
		Flow:     flow,
		Page:     pageNum,
		HasMore:  !bool(payload.IsEnd) && len(sections) > 0,
	}, nil
}

const flowPageSize = 20

// RecommendFlow fetches the batch of flow's dramas starting at position, as
// web_pc's 猜你喜欢 does: /m-station/group/recommend, moving on by
// nextPosition, or by the page size where the response leaves it out.
func (c *Client) RecommendFlow(ctx context.Context, flow InfoFlow, position int) (FlowPage, error) {
	q := url.Values{
		"position":    {strconv.Itoa(max(0, position))},
		"pageSize":    {strconv.Itoa(flowPageSize)},
		"componentId": {flow.ComponentID},
	}
	if flow.Playlet {
		q.Set("componentType", "PLAYLET_INFO_FLOW")
	} else {
		q.Set("onlyDrama", "true")
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/group/recommend", q, nil, false, "")
	if err != nil {
		return FlowPage{}, err
	}
	var payload struct {
		Content []struct {
			RecommendType    string    `json:"recommendType"`
			RecommendContent *rawDrama `json:"recommendContent"`
		} `json:"content"`
		NextPosition *int     `json:"nextPosition"`
		End          flexBool `json:"end"`
		HasMore      *bool    `json:"hasMore"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return FlowPage{}, fmt.Errorf("rr: parse recommend flow: %w", err)
	}
	var items []Drama
	for _, it := range payload.Content {
		if it.RecommendContent == nil || (it.RecommendType != "" && it.RecommendType != "DRAMA") {
			continue
		}
		if d := it.RecommendContent.toDrama(); d.ID != "" && d.Title != "" {
			items = append(items, d)
		}
	}
	next := position + flowPageSize
	if payload.NextPosition != nil {
		next = *payload.NextPosition
	}
	return FlowPage{
		Items:   items,
		Next:    next,
		HasMore: len(payload.Content) > 0 && !bool(payload.End) && (payload.HasMore == nil || *payload.HasMore) && next > position,
	}, nil
}

func extractBannerDramaID(dramaID, targetURL, redirectURL, bannerType string) string {
	if s := strings.TrimSpace(dramaID); s != "" {
		return s
	}
	if s := strings.TrimSpace(targetURL); s != "" && isAllDigits(s) {
		return s
	}
	if s := strings.TrimSpace(redirectURL); s != "" {
		if u, err := url.Parse(s); err == nil {
			if sid := strings.TrimSpace(u.Query().Get("seasonId")); sid != "" {
				return sid
			}
			if did := strings.TrimSpace(u.Query().Get("dramaId")); did != "" {
				return did
			}
		}
	}
	if strings.EqualFold(bannerType, "season") && strings.TrimSpace(targetURL) != "" {
		return strings.TrimSpace(targetURL)
	}
	return ""
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// FilterPanel fetches the multi-dimensional filter options from /m-station/drama/get_drama_filter.
func (c *Client) FilterPanel(ctx context.Context) ([]FilterRow, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/get_drama_filter", nil, nil, false, "")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		FilterType string `json:"filterType"`
		Items      []struct {
			DisplayName string `json:"displayName"`
			Value       string `json:"value"`
		} `json:"dramaFilterItemList"`
	}
	if err := json.Unmarshal(env.Data, &raw); err != nil {
		return nil, fmt.Errorf("rr: parse filter panel: %w", err)
	}
	out := make([]FilterRow, 0, len(raw))
	for _, r := range raw {
		ft := strings.TrimSpace(r.FilterType)
		if ft == "" {
			continue
		}
		opts := make([]FilterOption, 0, len(r.Items))
		for _, it := range r.Items {
			name := strings.TrimSpace(it.DisplayName)
			if name == "" {
				continue
			}
			opts = append(opts, FilterOption{
				Name:  name,
				Value: strings.TrimSpace(it.Value),
			})
		}
		out = append(out, FilterRow{
			Type:    ft,
			Name:    filterTypeLabel(ft),
			Options: opts,
		})
	}
	return out, nil
}

func filterTypeLabel(ft string) string {
	switch ft {
	case "dramaType":
		return "类型"
	case "area":
		return "地区"
	case "plotType":
		return "剧情"
	case "year":
		return "年代"
	case "sort":
		return "排序"
	case "contentLabel":
		return "标签"
	default:
		return ft
	}
}

// FilterSearch queries filtered dramas via POST /m-station/drama/drama_filter_search.
func (c *Client) FilterSearch(ctx context.Context, q FilterQuery) (Page[Drama], error) {
	sortBy := strings.TrimSpace(q.Sort)
	if sortBy == "" {
		sortBy = "hot"
	}
	page := q.Page
	if page < 1 {
		page = 1
	}
	rows := q.Rows
	if rows < 1 {
		rows = 30
	}
	reqBody := map[string]any{
		"area":         strings.TrimSpace(q.Area),
		"sort":         sortBy,
		"year":         strings.TrimSpace(q.Year),
		"dramaType":    strings.TrimSpace(q.DramaType),
		"plotType":     strings.TrimSpace(q.PlotType),
		"contentLabel": strings.TrimSpace(q.ContentLabel),
		"page":         page,
		"rows":         rows,
	}
	env, err := c.doAPI(ctx, http.MethodPost, "/m-station/drama/drama_filter_search", nil, reqBody, false, "")
	if err != nil {
		return Page[Drama]{}, err
	}
	var raw []rawDrama
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &raw); err != nil {
			return Page[Drama]{}, fmt.Errorf("rr: parse filter search: %w", err)
		}
	}
	items := make([]Drama, 0, len(raw))
	for _, r := range raw {
		d := r.toDrama()
		if d.ID == "" {
			continue
		}
		items = append(items, d)
	}
	total := int(env.RecordsTotal)
	hasMore := len(items) >= rows && (total == 0 || page*rows < total)
	return Page[Drama]{
		Items:   items,
		Page:    page,
		Total:   total,
		HasMore: hasMore,
	}, nil
}

// RankHome fetches leaderboard containers and tabs from /m-station/top/home.
func (c *Client) RankHome(ctx context.Context) ([]RankContainer, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/top/home", nil, nil, false, "")
	if err != nil {
		return nil, err
	}
	var payload struct {
		ContainerList []struct {
			ID      flexInt64 `json:"id"`
			Name    string    `json:"name"`
			TopList []struct {
				ID        flexInt64 `json:"id"`
				Name      string    `json:"name"`
				Type      string    `json:"type"`
				ShowRules string    `json:"showRules"`
			} `json:"topList"`
		} `json:"containerList"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, fmt.Errorf("rr: parse rank home: %w", err)
	}
	out := make([]RankContainer, 0, len(payload.ContainerList))
	for _, ct := range payload.ContainerList {
		boards := make([]RankBoard, 0, len(ct.TopList))
		for _, tb := range ct.TopList {
			boards = append(boards, RankBoard{
				ID:    int64(tb.ID),
				Name:  strings.TrimSpace(tb.Name),
				Type:  strings.TrimSpace(tb.Type),
				Rules: strings.TrimSpace(tb.ShowRules),
			})
		}
		out = append(out, RankContainer{
			ID:     int64(ct.ID),
			Name:   strings.TrimSpace(ct.Name),
			Boards: boards,
		})
	}
	return out, nil
}

// RankList fetches one page of ranked dramas from /m-station/top/drama/list.
func (c *Client) RankList(ctx context.Context, topID int64, pageNum, pageSize int) (Page[Drama], error) {
	if pageNum < 1 {
		pageNum = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	q := url.Values{
		"topId":    {strconv.FormatInt(topID, 10)},
		"pageNum":  {strconv.Itoa(pageNum)},
		"pageSize": {strconv.Itoa(pageSize)},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/top/drama/list", q, nil, false, "")
	if err != nil {
		return Page[Drama]{}, err
	}
	var payload struct {
		Content []rawDrama `json:"content"`
		Total   flexInt64  `json:"total"`
		IsEnd   *flexBool  `json:"isEnd"`
		End     *flexBool  `json:"end"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return Page[Drama]{}, fmt.Errorf("rr: parse rank list: %w", err)
	}
	items := make([]Drama, 0, len(payload.Content))
	for _, r := range payload.Content {
		d := r.toDrama()
		if d.ID == "" {
			continue
		}
		items = append(items, d)
	}
	hasMore := len(items) >= pageSize
	if payload.IsEnd != nil {
		hasMore = !bool(*payload.IsEnd) && len(items) > 0
	} else if payload.End != nil {
		hasMore = !bool(*payload.End) && len(items) > 0
	}
	return Page[Drama]{
		Items:   items,
		Page:    pageNum,
		Total:   int(payload.Total),
		HasMore: hasMore,
	}, nil
}

// HotSearch fetches trending searches from /m-station/top/hot/search.
func (c *Client) HotSearch(ctx context.Context) ([]HotSearchItem, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/top/hot/search", nil, nil, false, "")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Content []struct {
			DramaID        flexString `json:"dramaId"`
			Title          string     `json:"title"`
			Cover          string     `json:"cover"`
			CoverURL       string     `json:"coverUrl"`
			Score          flexString `json:"score"`
			CornerMark     string     `json:"cornerMark"`
			Year           flexString `json:"year"`
			SpecialTagList []string   `json:"specialTagList"`
			SortValue      flexString `json:"sortValue"`
		} `json:"content"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, fmt.Errorf("rr: parse hot search: %w", err)
	}
	out := make([]HotSearchItem, 0, len(payload.Content))
	for _, it := range payload.Content {
		if it.DramaID.String() == "" && strings.TrimSpace(it.Title) == "" {
			continue
		}
		out = append(out, HotSearchItem{
			DramaID:    it.DramaID.String(),
			Title:      stripHTML(it.Title),
			CoverURL:   NormalizeImageURL(firstNonEmpty(it.Cover, it.CoverURL), false),
			Score:      it.Score.String(),
			CornerMark: strings.TrimSpace(it.CornerMark),
			Year:       it.Year.String(),
			Tags:       cleanStrings(it.SpecialTagList),
			Heat:       it.SortValue.String(),
		})
	}
	return out, nil
}

// Search queries dramas by keyword via /m-station/search/drama using cursor pagination.
func (c *Client) Search(ctx context.Context, keyword, searchAfter string, size int) (Page[Drama], error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return Page[Drama]{}, nil
	}
	if size < 1 {
		size = 20
	}
	q := url.Values{
		"keywords":             {kw},
		"size":                 {strconv.Itoa(size)},
		"order":                {"match"},
		"isExecuteVipActivity": {"true"},
	}
	if cur := strings.TrimSpace(searchAfter); cur != "" {
		q.Set("search_after", cur)
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/search/drama", q, nil, false, "")
	if err != nil {
		return Page[Drama]{}, err
	}
	var payload struct {
		SearchDramaList []struct {
			ID           flexString `json:"id"`
			DramaID      flexString `json:"dramaId"`
			Title        string     `json:"title"`
			Subtitle     string     `json:"subtitle"`
			Cover        string     `json:"cover"`
			Cover3       string     `json:"cover3"`
			Area         string     `json:"area"`
			Year         flexString `json:"year"`
			Score        flexString `json:"score"`
			Classify     string     `json:"classify"`
			DramaType    string     `json:"dramaType"`
			Cat          string     `json:"cat"`
			Actor        string     `json:"actor"`
			Director     string     `json:"director"`
			FeeMode      string     `json:"feeMode"`
			Brief        string     `json:"brief"`
			EpisodeTotal flexInt64  `json:"episodeTotal"`
			CornerMark   string     `json:"cornerMark"`
			SearchAfter  string     `json:"search_after"`
			TagSpecial   []struct {
				Name string `json:"name"`
			} `json:"tag_special"`
		} `json:"searchDramaList"`
	}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			return Page[Drama]{}, fmt.Errorf("rr: parse search results: %w", err)
		}
	}
	items := make([]Drama, 0, len(payload.SearchDramaList))
	var nextCursor string
	for _, it := range payload.SearchDramaList {
		id := firstNonEmpty(it.ID.String(), it.DramaID.String())
		if id == "" {
			continue
		}
		if cur := strings.TrimSpace(it.SearchAfter); cur != "" {
			nextCursor = cur
		}
		dt := strings.TrimSpace(it.DramaType)
		if dt == "" {
			dt = classifyToDramaType(it.Classify)
		}
		var tags []string
		for _, t := range it.TagSpecial {
			if name := strings.TrimSpace(t.Name); name != "" {
				tags = append(tags, name)
			}
		}
		items = append(items, Drama{
			ID:           id,
			Title:        stripHTML(it.Title),
			Subtitle:     stripHTML(it.Subtitle),
			CoverURL:     NormalizeImageURL(firstNonEmpty(it.Cover, it.Cover3), false),
			DramaType:    dt,
			Area:         strings.TrimSpace(it.Area),
			Year:         it.Year.String(),
			Score:        it.Score.String(),
			PlotType:     strings.TrimSpace(it.Cat),
			FeeMode:      strings.TrimSpace(it.FeeMode),
			CornerMark:   strings.TrimSpace(it.CornerMark),
			Brief:        stripHTML(it.Brief),
			Actors:       strings.TrimSpace(it.Actor),
			Director:     strings.TrimSpace(it.Director),
			EpisodeTotal: int(it.EpisodeTotal),
			Tags:         tags,
		})
	}
	hasMore := len(items) >= size && nextCursor != "" && nextCursor != strings.TrimSpace(searchAfter)
	return Page[Drama]{
		Items:      items,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

func classifyToDramaType(classify string) string {
	switch strings.TrimSpace(classify) {
	case "电视剧":
		return "TV"
	case "电影":
		return "MOVIE"
	case "短剧":
		return "PLAYLET"
	case "动漫":
		return "COMIC"
	case "综艺":
		return "VARIETY"
	case "纪录片":
		return "DOCUMENTARY"
	default:
		return strings.TrimSpace(classify)
	}
}

// Suggest fetches autocomplete suggestions from /m-station/search/lenovo.
func (c *Client) Suggest(ctx context.Context, prefix string) ([]string, error) {
	kw := strings.TrimSpace(prefix)
	if kw == "" {
		return nil, nil
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/search/lenovo", url.Values{"keywords": {kw}}, nil, false, "")
	if err != nil {
		return nil, err
	}
	var payload struct {
		SearchTips []struct {
			Title string `json:"title"`
		} `json:"searchTips"`
	}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			return nil, fmt.Errorf("rr: parse suggest: %w", err)
		}
	}
	out := make([]string, 0, len(payload.SearchTips))
	seen := make(map[string]bool, len(payload.SearchTips))
	for _, tip := range payload.SearchTips {
		t := stripHTML(tip.Title)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out, nil
}

// --- Detail & Playback ---

type rawM3U8 struct {
	URL            string      `json:"url"`
	CurrentQuality string      `json:"currentQuality"`
	StartingLength flexInt64   `json:"startingLength"`
	OpeningLength  flexInt64   `json:"openingLength"`
	EpisodeSID     flexString  `json:"episodeSid"`
	IsHaveRawMeat  flexBool    `json:"isHaveRawMeat"`
	IsHaveCooked   flexBool    `json:"isHaveCookedMeat"`
	MainDuration   flexFloat64 `json:"mainDuration"`
	AspectRatio    flexFloat64 `json:"aspectRatio"`
}

type rawQualityItem struct {
	QualityCode        string   `json:"qualityCode"`
	QualityDescription string   `json:"qualityDescription"`
	CanPlay            flexBool `json:"canPlay"`
	CanShowLogin       flexBool `json:"canShowLogin"`
	CanShowVip         flexBool `json:"canShowVip"`
	InitialQuality     flexBool `json:"initialQuality"`
}

func toQualityOptions(raw []rawQualityItem) []QualityOption {
	if len(raw) == 0 {
		return nil
	}
	out := make([]QualityOption, 0, len(raw))
	for _, q := range raw {
		code := strings.TrimSpace(q.QualityCode)
		if code == "" {
			continue
		}
		out = append(out, QualityOption{
			Code:         code,
			Label:        strings.TrimSpace(q.QualityDescription),
			CanPlay:      bool(q.CanPlay),
			CanShowLogin: bool(q.CanShowLogin),
			CanShowVip:   bool(q.CanShowVip),
			Initial:      bool(q.InitialQuality),
		})
	}
	return out
}

func qualityDescFor(code string, opts []QualityOption) string {
	for _, o := range opts {
		if strings.EqualFold(o.Code, code) && o.Label != "" {
			return o.Label
		}
	}
	switch strings.ToUpper(code) {
	case "AI4K", "UHD4K":
		return "AI 4K"
	case "AI_OD", "OD":
		return "原画"
	case "HD":
		return "高清"
	case "SD":
		return "标清"
	default:
		return code
	}
}

func extractURLExpiry(rawURL string, now time.Time) time.Time {
	u, err := url.Parse(rawURL)
	if err == nil {
		if authKey := strings.TrimSpace(u.Query().Get("auth_key")); authKey != "" {
			first := authKey
			if idx := strings.IndexByte(first, '-'); idx > 0 {
				first = first[:idx]
			}
			if sec, err := strconv.ParseInt(first, 10, 64); err == nil && sec > 0 {
				return time.Unix(sec, 0)
			}
		}
	}
	return now.Add(defaultPlayURLExpiry)
}

func (c *Client) hevcFlag() string {
	if c.cfg.AllowHEVC {
		return "1"
	}
	return "0"
}

// DramaPage fetches drama metadata, episode list, trailers, and the initial
// playable stream from /m-station/drama/page.
func (c *Client) DramaPage(ctx context.Context, dramaID, quality string, forceAliCDN bool) (DramaDetail, error) {
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return DramaDetail{}, errors.New("rr: empty drama id")
	}
	qCode := strings.TrimSpace(quality)
	if qCode == "" {
		qCode = "AI4K"
	}
	q := url.Values{
		"dramaId":    {id},
		"hsdrOpen":   {"0"},
		"isAgeLimit": {"0"},
		"hevcOpen":   {c.hevcFlag()},
		"quality":    {qCode},
		"tria4k":     {"0"},
	}
	if forceAliCDN || c.cfg.PreferAliCDN {
		q.Set("retryFlag", "3")
	}

	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/page", q, nil, true, "")
	if err != nil {
		return DramaDetail{}, err
	}
	var payload struct {
		DramaInfo     rawDrama `json:"dramaInfo"`
		AuthorityInfo struct {
			PlayRestricted    flexInt64 `json:"playRestricted"`
			CommentRestricted flexBool  `json:"commentRestricted"`
		} `json:"authorityInfo"`
		EpisodeList []struct {
			ID        flexString `json:"id"`
			SID       flexString `json:"sid"`
			EpisodeNo flexInt64  `json:"episodeNo"`
			Title     string     `json:"title"`
			Text      string     `json:"text"`
			FeeMode   string     `json:"feeMode"`
		} `json:"episodeList"`
		TrailerList []struct {
			ID            flexString  `json:"id"`
			Title         string      `json:"title"`
			Name          string      `json:"name"`
			URL           string      `json:"url"`
			PlayURL       string      `json:"playUrl"`
			VideoPlayLink string      `json:"videoPlayLink"`
			Cover         string      `json:"cover"`
			CoverURL      string      `json:"coverUrl"`
			ImgURL        string      `json:"imgUrl"`
			Duration      flexFloat64 `json:"duration"`
		} `json:"trailerList"`
		WatchInfo *struct {
			M3U8        *rawM3U8         `json:"m3u8"`
			SortedItems []rawQualityItem `json:"sortedItems"`
			NewSign     string           `json:"newSign"`
		} `json:"watchInfo"`
		SortedItems        []rawQualityItem `json:"sortedItems"`
		NewSign            string           `json:"newSign"`
		FiveMinutePlayInfo *struct {
			FiveMinutePlayURL string      `json:"fiveMinutePlayUrl"`
			CurrentQuality    string      `json:"currentQuality"`
			StartingLength    flexInt64   `json:"startingLength"`
			Duration          flexFloat64 `json:"duration"`
		} `json:"fiveMinutePlayInfo"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return DramaDetail{}, fmt.Errorf("rr: parse drama page: %w", err)
	}

	drama := payload.DramaInfo.toDrama()
	if drama.ID == "" {
		drama.ID = id
	}

	episodes := make([]Episode, 0, len(payload.EpisodeList))
	for i, ep := range payload.EpisodeList {
		sid := firstNonEmpty(ep.SID.String(), ep.ID.String())
		epNo := int(ep.EpisodeNo)
		if epNo == 0 {
			epNo = i + 1
		}
		episodes = append(episodes, Episode{
			ID:        firstNonEmpty(ep.ID.String(), sid),
			SID:       sid,
			EpisodeNo: epNo,
			Title:     strings.TrimSpace(ep.Title),
			Text:      strings.TrimSpace(ep.Text),
			FeeMode:   strings.TrimSpace(ep.FeeMode),
		})
	}

	newSign := strings.TrimSpace(payload.NewSign)
	if newSign == "" && payload.WatchInfo != nil {
		newSign = strings.TrimSpace(payload.WatchInfo.NewSign)
	}

	trailers := make([]Trailer, 0, len(payload.TrailerList))
	for _, tr := range payload.TrailerList {
		rawURL := firstNonEmpty(tr.URL, tr.PlayURL, tr.VideoPlayLink)
		if rawURL != "" && !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") && newSign != "" {
			if dec, derr := DecryptPlayURL(rawURL, newSign); derr == nil && dec != "" {
				rawURL = dec
			}
		}
		trailers = append(trailers, Trailer{
			ID:       tr.ID.String(),
			Title:    firstNonEmpty(tr.Title, tr.Name),
			URL:      rawURL,
			CoverURL: NormalizeImageURL(firstNonEmpty(tr.CoverURL, tr.Cover, tr.ImgURL), false),
			Duration: time.Duration(float64(tr.Duration) * float64(time.Second)),
		})
	}

	rawSorted := payload.SortedItems
	if payload.WatchInfo != nil && len(payload.WatchInfo.SortedItems) > 0 {
		rawSorted = payload.WatchInfo.SortedItems
	}
	qualities := toQualityOptions(rawSorted)

	var m3u8 rawM3U8
	hasM3U8 := payload.WatchInfo != nil && payload.WatchInfo.M3U8 != nil
	if hasM3U8 {
		m3u8 = *payload.WatchInfo.M3U8
	}

	fiveMinutePreview := false
	rawPlayURL := strings.TrimSpace(m3u8.URL)
	if !c.LoggedIn() && drama.DramaType != "PLAYLET" && payload.FiveMinutePlayInfo != nil && strings.TrimSpace(payload.FiveMinutePlayInfo.FiveMinutePlayURL) != "" {
		fiveMinutePreview = true
		fp := payload.FiveMinutePlayInfo
		// Match live web_pc behavior: guest sessions on non-PLAYLET dramas with
		// fiveMinutePlayInfo play the 5-minute preview URL.
		rawPlayURL = strings.TrimSpace(fp.FiveMinutePlayURL)
		if fp.CurrentQuality != "" {
			m3u8.CurrentQuality = fp.CurrentQuality
		}
		if fp.StartingLength > 0 {
			m3u8.StartingLength = fp.StartingLength
		}
		if fp.Duration > 0 {
			m3u8.MainDuration = fp.Duration
		}
	}

	var initialPlay *Playback
	if rawPlayURL != "" {
		decURL, err := DecryptPlayURL(rawPlayURL, newSign)
		if err != nil {
			return DramaDetail{}, err
		}
		epSID := m3u8.EpisodeSID.String()
		if epSID == "" && len(episodes) > 0 {
			epSID = episodes[0].SID
		}
		curQ := strings.TrimSpace(m3u8.CurrentQuality)
		initialPlay = &Playback{
			DramaID:           drama.ID,
			EpisodeSID:        epSID,
			Quality:           curQ,
			QualityDesc:       qualityDescFor(curQ, qualities),
			URL:               decURL,
			Duration:          time.Duration(float64(m3u8.MainDuration) * float64(time.Second)),
			StartingLength:    time.Duration(m3u8.StartingLength) * time.Millisecond,
			OpeningLength:     time.Duration(m3u8.OpeningLength) * time.Millisecond,
			AspectRatio:       float64(m3u8.AspectRatio),
			Headers:           c.MediaHeaders(),
			Qualities:         qualities,
			FiveMinutePreview: fiveMinutePreview,
			PlayRestricted:    int(payload.AuthorityInfo.PlayRestricted),
			RawMeat:           bool(m3u8.IsHaveRawMeat),
			CookedMeat:        bool(m3u8.IsHaveCooked),
			ExpiresAt:         extractURLExpiry(decURL, c.now()),
		}
	}

	return DramaDetail{
		Drama:               drama,
		Episodes:            episodes,
		Trailers:            trailers,
		InitialPlay:         initialPlay,
		AuthorityRestricted: int(payload.AuthorityInfo.PlayRestricted),
		CommentRestricted:   bool(payload.AuthorityInfo.CommentRestricted),
	}, nil
}

// DramaIntro fetches the full synopsis text from /m-station/drama/intro.
func (c *Client) DramaIntro(ctx context.Context, dramaID string) (string, error) {
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return "", nil
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/intro", url.Values{"dramaId": {id}}, nil, false, "")
	if err != nil {
		return "", err
	}
	var payload struct {
		Intro string `json:"intro"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return "", fmt.Errorf("rr: parse drama intro: %w", err)
	}
	return strings.TrimSpace(payload.Intro), nil
}

// DramaSecondary fetches sibling seasons, favorite state, and like count from /m-station/drama/secondary.
func (c *Client) DramaSecondary(ctx context.Context, dramaID string) ([]Season, bool, int, error) {
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return nil, false, 0, nil
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/secondary", url.Values{"dramaId": {id}}, nil, false, "")
	if err != nil {
		return nil, false, 0, err
	}
	var payload struct {
		DramaSeriesList []struct {
			DramaID    flexString `json:"dramaId"`
			SeriesName string     `json:"seriesName"`
			Name       string     `json:"name"`
			Cover      string     `json:"cover"`
			CoverURL   string     `json:"coverUrl"`
			DramaType  string     `json:"dramaType"`
		} `json:"dramaSeriesList"`
		Favorite       flexBool  `json:"favorite"`
		FavoriteStatus string    `json:"favoriteStatus"`
		LikeCount      flexInt64 `json:"likeCount"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, false, 0, fmt.Errorf("rr: parse drama secondary: %w", err)
	}
	seasons := make([]Season, 0, len(payload.DramaSeriesList))
	for _, s := range payload.DramaSeriesList {
		if s.DramaID.String() == "" {
			continue
		}
		seasons = append(seasons, Season{
			DramaID:   s.DramaID.String(),
			Label:     strings.TrimSpace(s.SeriesName),
			Title:     strings.TrimSpace(s.Name),
			CoverURL:  NormalizeImageURL(firstNonEmpty(s.Cover, s.CoverURL), false),
			DramaType: strings.TrimSpace(s.DramaType),
		})
	}
	favStatus := strings.TrimSpace(payload.FavoriteStatus)
	fav := bool(payload.Favorite) || strings.EqualFold(favStatus, "FAVORITE") || (favStatus != "" && !strings.EqualFold(favStatus, "NONE"))
	return seasons, fav, int(payload.LikeCount), nil
}

// DramaRecommend fetches related drama recommendations from /m-station/drama/recommend.
func (c *Client) DramaRecommend(ctx context.Context, dramaID string) ([]Drama, error) {
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return nil, nil
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/recommend", url.Values{"dramaId": {id}}, nil, false, "")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Content []rawDrama `json:"content"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, fmt.Errorf("rr: parse drama recommend: %w", err)
	}
	out := make([]Drama, 0, len(payload.Content))
	for _, r := range payload.Content {
		d := r.toDrama()
		if d.ID == "" {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

// ResolvePlay resolves and decrypts the playable stream URL for (dramaID, episodeSID, quality).
func (c *Client) ResolvePlay(ctx context.Context, dramaID, episodeSID, quality string, retryAliCDN bool) (Playback, error) {
	id := strings.TrimSpace(dramaID)
	sid := strings.TrimSpace(episodeSID)
	if id == "" || sid == "" {
		return Playback{}, errors.New("rr: dramaID and episodeSID are required")
	}
	qCode := strings.TrimSpace(quality)
	if qCode == "" {
		qCode = "AI4K"
	}
	q := url.Values{
		"dramaId":    {id},
		"episodeSid": {sid},
		"quality":    {qCode},
		"hsdrOpen":   {"0"},
		"hevcOpen":   {c.hevcFlag()},
		"tria4k":     {"0"},
	}
	if retryAliCDN || c.cfg.PreferAliCDN {
		q.Set("retryFlag", "3")
	}

	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/drama/play", q, nil, true, "")
	if err != nil {
		return Playback{}, err
	}
	var payload struct {
		M3U8        *rawM3U8         `json:"m3u8"`
		NewSign     string           `json:"newSign"`
		SortedItems []rawQualityItem `json:"sortedItems"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return Playback{}, fmt.Errorf("rr: parse play response: %w", err)
	}
	qualities := toQualityOptions(payload.SortedItems)
	if payload.M3U8 == nil || strings.TrimSpace(payload.M3U8.URL) == "" {
		return Playback{}, classifyMissingPlayErr(qCode, qualities)
	}
	decURL, err := DecryptPlayURL(payload.M3U8.URL, strings.TrimSpace(payload.NewSign))
	if err != nil {
		return Playback{}, err
	}
	curQ := strings.TrimSpace(payload.M3U8.CurrentQuality)
	epSID := firstNonEmpty(payload.M3U8.EpisodeSID.String(), sid)
	return Playback{
		DramaID:        id,
		EpisodeSID:     epSID,
		Quality:        curQ,
		QualityDesc:    qualityDescFor(curQ, qualities),
		URL:            decURL,
		Duration:       time.Duration(float64(payload.M3U8.MainDuration) * float64(time.Second)),
		StartingLength: time.Duration(payload.M3U8.StartingLength) * time.Millisecond,
		OpeningLength:  time.Duration(payload.M3U8.OpeningLength) * time.Millisecond,
		AspectRatio:    float64(payload.M3U8.AspectRatio),
		Headers:        c.MediaHeaders(),
		Qualities:      qualities,
		RawMeat:        bool(payload.M3U8.IsHaveRawMeat),
		CookedMeat:     bool(payload.M3U8.IsHaveCooked),
		ExpiresAt:      extractURLExpiry(decURL, c.now()),
	}, nil
}

func classifyMissingPlayErr(requested string, opts []QualityOption) error {
	for _, o := range opts {
		if strings.EqualFold(o.Code, requested) && !o.CanPlay {
			if o.CanShowVip {
				return ErrVIPRequired
			}
			if o.CanShowLogin {
				return ErrNeedLogin
			}
		}
	}
	return ErrPlayRestricted
}

// --- Comments ---

type rawComment struct {
	ID         flexString   `json:"id"`
	CreateTime flexInt64    `json:"createTime"`
	AuthorID   flexString   `json:"authorId"`
	AuthorName string       `json:"authorName"`
	Content    string       `json:"content"`
	Liked      flexBool     `json:"liked"`
	LikeCount  flexInt64    `json:"likeCount"`
	ReplyCount flexInt64    `json:"replyCount"`
	Author     *rawUserInfo `json:"author"`
	Replies    []rawComment `json:"replies"`
}

func (r rawComment) toComment() Comment {
	authorID := r.AuthorID.String()
	authorName := strings.TrimSpace(r.AuthorName)
	avatar := ""
	if r.Author != nil {
		if id := r.Author.ID.String(); id != "" {
			authorID = id
		}
		if name := strings.TrimSpace(r.Author.NickName); name != "" {
			authorName = name
		}
		avatar = NormalizeImageURL(r.Author.HeadImgURL, false)
	}
	var created time.Time
	if ts := int64(r.CreateTime); ts > 0 {
		if ts >= 1e12 {
			created = time.UnixMilli(ts)
		} else {
			created = time.Unix(ts, 0)
		}
	}
	var replies []Comment
	if len(r.Replies) > 0 {
		replies = make([]Comment, 0, len(r.Replies))
		for _, sub := range r.Replies {
			replies = append(replies, sub.toComment())
		}
	}
	return Comment{
		ID:         r.ID.String(),
		AuthorID:   authorID,
		Author:     authorName,
		Avatar:     avatar,
		Content:    strings.TrimSpace(r.Content),
		CreatedAt:  created,
		Likes:      int(r.LikeCount),
		ReplyCount: int(r.ReplyCount),
		Liked:      bool(r.Liked),
		Replies:    replies,
	}
}

// Comments fetches drama comments from /m-station/comment/list.
func (c *Client) Comments(ctx context.Context, dramaID string, page, rows int, sortBy string) (CommentPage, error) {
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return CommentPage{}, nil
	}
	if page < 1 {
		page = 1
	}
	if rows < 1 {
		rows = 20
	}
	sortBy = strings.TrimSpace(sortBy)
	if sortBy == "" {
		sortBy = "likeCount"
	}
	q := url.Values{
		"type":   {"DRAMA"},
		"typeId": {id},
		"page":   {strconv.Itoa(page)},
		"rows":   {strconv.Itoa(rows)},
		"sort":   {sortBy},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/comment/list", q, nil, false, "")
	if err != nil {
		return CommentPage{}, err
	}
	return parseCommentPage(env.Data, page, rows)
}

// CommentReplies fetches replies under commentID from /m-station/comment/replies.
func (c *Client) CommentReplies(ctx context.Context, commentID string, page, rows int) (CommentPage, error) {
	id := strings.TrimSpace(commentID)
	if id == "" {
		return CommentPage{}, nil
	}
	if page < 1 {
		page = 1
	}
	if rows < 1 {
		rows = 20
	}
	q := url.Values{
		"id":   {id},
		"page": {strconv.Itoa(page)},
		"rows": {strconv.Itoa(rows)},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/comment/replies", q, nil, false, "")
	if err != nil {
		return CommentPage{}, err
	}
	return parseCommentPage(env.Data, page, rows)
}

func parseCommentPage(data json.RawMessage, page, rows int) (CommentPage, error) {
	if len(data) == 0 || string(data) == "null" {
		return CommentPage{Page: page}, nil
	}
	var payload struct {
		Content []rawComment `json:"content"`
		Total   flexInt64    `json:"total"`
		IsEnd   *flexBool    `json:"isEnd"`
		End     *flexBool    `json:"end"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return CommentPage{}, fmt.Errorf("rr: parse comments: %w", err)
	}
	items := make([]Comment, 0, len(payload.Content))
	for _, rc := range payload.Content {
		cm := rc.toComment()
		if cm.ID == "" && cm.Content == "" {
			continue
		}
		items = append(items, cm)
	}
	hasMore := len(items) >= rows
	if payload.IsEnd != nil {
		hasMore = !bool(*payload.IsEnd) && len(items) > 0
	} else if payload.End != nil {
		hasMore = !bool(*payload.End) && len(items) > 0
	}
	return CommentPage{
		Items:   items,
		Page:    page,
		Total:   int(payload.Total),
		HasMore: hasMore,
	}, nil
}

// --- Images & Media ---

// Image downloads a Renren cover or avatar image, upgrading http://img.bwcgee.cn
// to https:// with WebP thumbnail resizing and injecting the required Referer.
func (c *Client) Image(ctx context.Context, rawURL string) ([]byte, error) {
	u := NormalizeImageURL(rawURL, true)
	if u == "" {
		return nil, errors.New("rr: empty image url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("Referer", DefaultWebReferer)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("rr image HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxImageBodyBytes))
}

// MediaHeaders returns a fresh header map required by Renren media CDNs.
func (c *Client) MediaHeaders() map[string]string {
	return map[string]string{
		"Referer":    DefaultWebReferer,
		"User-Agent": DefaultUserAgent,
	}
}

// MediaClient returns an HTTP client without a total request timeout for
// streaming media through internal/media's loopback proxy.
func (c *Client) MediaClient() *http.Client {
	return c.mediaHTTP
}

// --- Shared JSON Decoding Helpers ---

type rawDrama struct {
	DramaID          flexString `json:"dramaId"`
	ID               flexString `json:"id"`
	Title            string     `json:"title"`
	EnName           string     `json:"enName"`
	Subtitle         string     `json:"subtitle"`
	SubTitle         string     `json:"subTitle"`
	ShortDesc        string     `json:"shortDesc"`
	Description      string     `json:"description"`
	Brief            string     `json:"brief"`
	CoverURL         string     `json:"coverUrl"`
	Cover            string     `json:"cover"`
	VerticalURL      string     `json:"verticalUrl"`
	Cover3URL        string     `json:"cover3Url"`
	DramaType        string     `json:"dramaType"`
	Area             string     `json:"area"`
	Year             flexString `json:"year"`
	Score            flexString `json:"score"`
	PlayStatus       string     `json:"playStatus"`
	SerialStatus     string     `json:"serialStatus"`
	PlotType         string     `json:"plotType"`
	PlotTypeList     []string   `json:"plotTypeList"`
	FeeMode          string     `json:"feeMode"`
	CornerMark       string     `json:"cornerMark"`
	EpisodeCount     flexInt64  `json:"episodeCount"`
	EpisodeTotal     flexInt64  `json:"episodeTotal"`
	SpecialTagList   []string   `json:"specialTagList"`
	SpecialLabelList []string   `json:"specialLabelList"`
	SpecificTagList  []string   `json:"specificTagList"`
	NormalTagList    []string   `json:"normalTagList"`
}

func (r rawDrama) toDrama() Drama {
	id := firstNonEmpty(r.DramaID.String(), r.ID.String())
	cover := NormalizeImageURL(firstNonEmpty(r.CoverURL, r.Cover, r.VerticalURL, r.Cover3URL), false)
	subtitle := firstNonEmpty(r.Subtitle, r.SubTitle, r.ShortDesc)
	brief := firstNonEmpty(r.Brief, r.Description)
	plotType := strings.TrimSpace(r.PlotType)
	if plotType == "" && len(r.PlotTypeList) > 0 {
		plotType = strings.Join(cleanStrings(r.PlotTypeList), "/")
	}
	epTotal := int(r.EpisodeTotal)
	if epTotal == 0 {
		epTotal = int(r.EpisodeCount)
	}
	var tags []string
	switch {
	case len(r.SpecialTagList) > 0:
		tags = cleanStrings(r.SpecialTagList)
	case len(r.SpecialLabelList) > 0:
		tags = cleanStrings(r.SpecialLabelList)
	case len(r.SpecificTagList) > 0:
		tags = cleanStrings(r.SpecificTagList)
	case len(r.NormalTagList) > 0:
		tags = cleanStrings(r.NormalTagList)
	}
	return Drama{
		ID:           id,
		Title:        stripHTML(r.Title),
		EnName:       strings.TrimSpace(r.EnName),
		Subtitle:     stripHTML(subtitle),
		CoverURL:     cover,
		DramaType:    strings.TrimSpace(r.DramaType),
		Area:         strings.TrimSpace(r.Area),
		Year:         r.Year.String(),
		Score:        r.Score.String(),
		StatusText:   strings.TrimSpace(r.PlayStatus),
		SerialStatus: strings.TrimSpace(r.SerialStatus),
		PlotType:     plotType,
		FeeMode:      strings.TrimSpace(r.FeeMode),
		CornerMark:   strings.TrimSpace(r.CornerMark),
		Brief:        stripHTML(brief),
		EpisodeTotal: epTotal,
		Tags:         tags,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func cleanStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	return out
}
