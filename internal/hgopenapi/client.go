package hgopenapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const DefaultBaseURL = "http://127.0.0.1:18868"

const maxJSONBytes = 16 << 20

var reNumericID = regexp.MustCompile(`^[0-9]{1,30}$`)

// APIError is a non-2xx error from the Hongguo OpenAPI server.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

type Series struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	CoverURL     string `json:"coverUrl"`
	Description  string `json:"description"`
	Badge        string `json:"badge"`
	EpisodeCount int    `json:"episodeCount"`
	Category     string `json:"category"`
	Score        string `json:"score"`
	ContentType  string `json:"contentType"`
	Heat         string `json:"heat"`
	Rank         *int   `json:"rank,omitempty"`
}

type RankPosition struct {
	Rank *int   `json:"rank"`
	Heat string `json:"heat"`
}

type Ranking struct {
	Positions   map[string]RankPosition `json:"positions"`
	TotalPages  int                     `json:"totalPages"`
	UpdatedText string                  `json:"updatedText"`
}

type CatalogPage struct {
	Items   []Series `json:"items"`
	HasMore bool     `json:"hasMore"`
	Ranking *Ranking `json:"ranking,omitempty"`
}

type RecommendationPage struct {
	Items      []Series `json:"items"`
	NextOffset int      `json:"nextOffset"`
	SessionID  string   `json:"sessionId"`
	HasMore    bool     `json:"hasMore"`
}

type SeriesDetail struct {
	Series   Series   `json:"series"`
	Episodes []string `json:"episodes"`
}

type Engagement struct {
	Favorites *int64 `json:"favorites"`
	Likes     *int64 `json:"likes"`
}

type Playback struct {
	VideoID        string `json:"videoId"`
	Quality        string `json:"quality"`
	MediaURL       string `json:"mediaUrl"`
	MediaEncrypted bool   `json:"mediaEncrypted"`
	Encrypted      bool   `json:"encrypted"`
	DurationMs     int64  `json:"durationMs"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
}

type EpisodeComment struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Author     string `json:"author"`
	CreatedAt  int64  `json:"createdAt"`
	Likes      int64  `json:"likes"`
	ReplyCount int64  `json:"replyCount"`
}

type EpisodeCommentsPage struct {
	SeriesID   string           `json:"seriesId"`
	VideoID    string           `json:"videoId"`
	Items      []EpisodeComment `json:"items"`
	HasMore    bool             `json:"hasMore"`
	NextCursor string           `json:"nextCursor"`
	Total      *int64           `json:"total"`
}

type DanmakuComment struct {
	ID        string `json:"id"`
	OffsetMs  int64  `json:"offsetMs"`
	Text      string `json:"text"`
	DiggCount int    `json:"diggCount"`
}

type DanmakuWindow struct {
	Comments    []DanmakuComment `json:"comments"`
	NextStartMs int64            `json:"nextStartMs"`
}

type AccountStatus struct {
	LoggedIn    bool   `json:"loggedIn"`
	Account     string `json:"account"`
	Nickname    string `json:"nickname"`
	UserID      string `json:"userId"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	Reachable   bool   `json:"reachable"`
	DisplayName string `json:"-"`
}

type AccountFavoriteRecord struct {
	SeriesID string `json:"series_id"`
}

type AccountListResponse struct {
	Items      []json.RawMessage `json:"items"`
	HasMore    bool              `json:"hasMore"`
	NextOffset int               `json:"nextOffset"`
	Count      int               `json:"count"`
	Source     string            `json:"source"`
	Total      int               `json:"total"`
}

type AccountFavoriteResult struct {
	SeriesID  string `json:"seriesId"`
	Favorited bool   `json:"favorited"`
	Source    string `json:"source"`
}

type AccountLikesPage struct {
	Items         []Series
	LikedVideoIDs map[string]string
	HasMore       bool
	NextOffset    int
	RecordCount   int
}

type AccountHistoryItem struct {
	Series       Series
	EpisodeID    string
	EpisodeIndex int
	ProgressSec  int
	WatchedAt    time.Time
}

type AccountHistoryPage struct {
	Items      []AccountHistoryItem
	HasMore    bool
	NextOffset int
}

// Client talks to the user's self-hosted Hongguo OpenAPI server (e.g. https://hongguo.example.com).
// Upstream signing, parsing, account credentials and media decryption stay on the server.
type Client struct {
	base    *url.URL
	key     string
	http    *http.Client
	media   *http.Client
	mu      sync.RWMutex
	known   map[string]Series
}

// New constructs a Client validated to an HTTPS root URL (or loopback HTTP for tests).
func New(baseURL, apiKey string, transport http.RoundTripper) (*Client, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		raw = DefaultBaseURL
	}
	raw = strings.TrimRight(raw, "/")
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("OpenAPI 地址无效：%w", err)
	}
	isLoopback := u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
	if (!isLoopback && u.Scheme != "https") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return nil, errors.New("OpenAPI 必须是 HTTPS 根地址")
	}
	u.Path = ""
	if transport == nil {
		transport = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 35 * time.Second,
		}
	}
	c := &Client{
		base:  u,
		key:   strings.TrimSpace(apiKey),
		known: map[string]Series{},
	}
	authRT := &sameOriginAuthTransport{base: u, key: c.key, next: transport}
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		req.Header.Del("Authorization")
		if sameOrigin(u, req.URL) && c.key != "" {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
		return nil
	}
	c.http = &http.Client{
		Transport:     authRT,
		Timeout:       60 * time.Second,
		CheckRedirect: checkRedirect,
	}
	c.media = &http.Client{
		Transport:     authRT,
		CheckRedirect: checkRedirect,
	}
	return c, nil
}

type sameOriginAuthTransport struct {
	base *url.URL
	key  string
	next http.RoundTripper
}

func (t *sameOriginAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Del("Authorization")
	if sameOrigin(t.base, cloned.URL) {
		if t.key == "" {
			return nil, errors.New("未配置 TV OpenAPI Key")
		}
		cloned.Header.Set("Authorization", "Bearer "+t.key)
	}
	return t.next.RoundTrip(cloned)
}

func sameOrigin(base, target *url.URL) bool {
	if base == nil || target == nil {
		return false
	}
	return strings.EqualFold(base.Scheme, target.Scheme) &&
		strings.EqualFold(base.Hostname(), target.Hostname()) &&
		effectivePort(base) == effectivePort(target)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func (c *Client) BaseURL() string           { return c.base.String() }
func (c *Client) HasKey() bool              { return c.key != "" }
func (c *Client) MediaClient() *http.Client { return c.media }

func (c *Client) Remember(s Series) {
	if s.ID == "" {
		return
	}
	c.mu.Lock()
	if len(c.known) > 1000 {
		clear(c.known)
	}
	c.known[s.ID] = s
	c.mu.Unlock()
}

func (c *Client) Known(id string) (Series, bool) {
	c.mu.RLock()
	s, ok := c.known[id]
	c.mu.RUnlock()
	return s, ok
}

func (c *Client) endpoint(path string, params url.Values) string {
	u := *c.base
	u.Path = path
	if len(params) > 0 {
		u.RawQuery = params.Encode()
	}
	return u.String()
}

func (c *Client) doJSON(ctx context.Context, method, path string, params url.Values, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, params), bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapStatusError(method, path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxJSONBytes {
		return errors.New("OpenAPI 响应过大")
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("OpenAPI 数据格式异常：%w", err)
	}
	return nil
}

func mapStatusError(method, path string, code int) error {
	var msg string
	switch code {
	case http.StatusForbidden:
		if method == http.MethodPut {
			msg = "当前 Key 没有红果收藏写权限"
		} else {
			msg = "TV OpenAPI Key 无效或已撤销，请更新配置"
		}
	case http.StatusUnauthorized:
		msg = "TV OpenAPI Key 无效或已撤销，请更新配置"
	case http.StatusTooManyRequests:
		msg = "OpenAPI 请求过多，请稍后重试"
	case http.StatusServiceUnavailable:
		switch {
		case method == http.MethodPut:
			msg = "红果收藏状态尚未确认，请重新查询"
		case strings.HasPrefix(path, "/v1/account/"):
			msg = "红果账号暂不可用，请稍后重试"
		default:
			msg = "OpenAPI 服务暂不可用"
		}
	case http.StatusGatewayTimeout:
		if method == http.MethodPut {
			msg = "红果请求超时，请重新查询收藏状态"
		} else {
			msg = "OpenAPI 请求超时"
		}
	default:
		msg = fmt.Sprintf("OpenAPI 请求失败（HTTP %d）", code)
	}
	return &APIError{Status: code, Message: msg}
}

func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/health", nil), nil)
	if err != nil {
		return err
	}
	// /health requires no auth; use plain transport without failing on empty key.
	plain := &http.Client{Timeout: 10 * time.Second}
	if rt, ok := c.http.Transport.(*sameOriginAuthTransport); ok {
		plain.Transport = rt.next
	}
	resp, err := plain.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &APIError{Status: resp.StatusCode, Message: fmt.Sprintf("OpenAPI 健康检查失败（HTTP %d）", resp.StatusCode)}
	}
	return nil
}

func (c *Client) Catalog(ctx context.Context, page int, contentType string) (CatalogPage, error) {
	if page < 1 {
		page = 1
	}
	if contentType == "" {
		contentType = "short"
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "type": {contentType}}
	var raw rawCatalogPage
	if err := c.doJSON(ctx, http.MethodGet, "/v1/catalog", q, nil, &raw); err != nil {
		return CatalogPage{}, err
	}
	return c.decodeCatalogPage(raw, contentType), nil
}

func (c *Client) Search(ctx context.Context, query string, page int, contentType string) (CatalogPage, error) {
	if page < 1 {
		page = 1
	}
	if contentType == "" {
		contentType = "short"
	}
	q := url.Values{"q": {query}, "page": {strconv.Itoa(page)}, "type": {contentType}}
	var raw rawCatalogPage
	if err := c.doJSON(ctx, http.MethodGet, "/v1/search", q, nil, &raw); err != nil {
		return CatalogPage{}, err
	}
	return c.decodeCatalogPage(raw, contentType), nil
}

func (c *Client) Recommendations(ctx context.Context, offset int, sessionID string, shownIDs []string, personalized bool) (RecommendationPage, error) {
	path := "/v1/recommendations"
	if personalized {
		path = "/v1/account/recommendations"
	}
	q := url.Values{
		"offset":    {strconv.Itoa(max(offset, 0))},
		"sessionId": {sessionID},
		"shownIds":  {strings.Join(shownIDs, ",")},
	}
	var raw struct {
		Items      []rawSeries `json:"items"`
		NextOffset int         `json:"nextOffset"`
		SessionID  string      `json:"sessionId"`
		HasMore    bool        `json:"hasMore"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, &raw); err != nil {
		return RecommendationPage{}, err
	}
	items := make([]Series, 0, len(raw.Items))
	for _, r := range raw.Items {
		s := r.toSeries("")
		if s.ID != "" {
			c.Remember(s)
			items = append(items, s)
		}
	}
	return RecommendationPage{
		Items:      items,
		NextOffset: raw.NextOffset,
		SessionID:  raw.SessionID,
		HasMore:    raw.HasMore,
	}, nil
}

func (c *Client) Detail(ctx context.Context, seriesID string) (SeriesDetail, error) {
	if !reNumericID.MatchString(seriesID) {
		return SeriesDetail{}, errors.New("红果剧集 ID 无效")
	}
	var raw struct {
		Series   rawSeries `json:"series"`
		Episodes []string  `json:"episodes"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/series/"+seriesID, nil, nil, &raw); err != nil {
		return SeriesDetail{}, err
	}
	s := raw.Series.toSeries("")
	if s.ID == "" {
		s.ID = seriesID
	}
	if s.EpisodeCount == 0 && len(raw.Episodes) > 0 {
		s.EpisodeCount = len(raw.Episodes)
	}
	c.Remember(s)
	return SeriesDetail{Series: s, Episodes: raw.Episodes}, nil
}

func (c *Client) Engagement(ctx context.Context, seriesID, videoID string) (Engagement, error) {
	if !reNumericID.MatchString(seriesID) {
		return Engagement{}, errors.New("红果剧集 ID 无效")
	}
	q := url.Values{}
	if videoID != "" {
		q.Set("videoId", videoID)
	}
	var out Engagement
	if err := c.doJSON(ctx, http.MethodGet, "/v1/series/"+seriesID+"/engagement", q, nil, &out); err != nil {
		return Engagement{}, err
	}
	return out, nil
}

func (c *Client) Playback(ctx context.Context, videoID string, maxQuality int) (Playback, error) {
	if !reNumericID.MatchString(videoID) {
		return Playback{}, errors.New("红果分集 ID 无效")
	}
	if maxQuality <= 0 {
		maxQuality = 1080
	}
	q := url.Values{"maxQuality": {strconv.Itoa(maxQuality)}}
	var pb Playback
	if err := c.doJSON(ctx, http.MethodGet, "/v1/episodes/"+videoID+"/playback", q, nil, &pb); err != nil {
		return Playback{}, err
	}
	if pb.MediaEncrypted {
		return Playback{}, errors.New("OpenAPI 媒体协议不兼容")
	}
	mu, err := url.Parse(pb.MediaURL)
	if err != nil {
		return Playback{}, errors.New("OpenAPI 返回了异常媒体地址")
	}
	if !mu.IsAbs() {
		mu = c.base.ResolveReference(mu)
	}
	expectedPath := "/v1/episodes/" + videoID + "/media"
	if !sameOrigin(c.base, mu) || mu.Path != expectedPath {
		return Playback{}, errors.New("OpenAPI 返回了异常媒体地址")
	}
	pb.MediaURL = mu.String()
	return pb, nil
}

func (c *Client) EpisodeComments(ctx context.Context, seriesID, videoID, cursor string, count int) (EpisodeCommentsPage, error) {
	if !reNumericID.MatchString(seriesID) || !reNumericID.MatchString(videoID) {
		return EpisodeCommentsPage{}, errors.New("红果剧集或分集 ID 无效")
	}
	if count <= 0 || count > 50 {
		count = 20
	}
	if cursor == "" {
		cursor = "0"
	}
	q := url.Values{"cursor": {cursor}, "count": {strconv.Itoa(count)}}
	var out EpisodeCommentsPage
	path := fmt.Sprintf("/v1/series/%s/episodes/%s/comments", seriesID, videoID)
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out); err != nil {
		return EpisodeCommentsPage{}, err
	}
	if out.SeriesID != "" && out.SeriesID != seriesID {
		return EpisodeCommentsPage{}, errors.New("评论分集不匹配，请重新打开")
	}
	if out.VideoID != "" && out.VideoID != videoID {
		return EpisodeCommentsPage{}, errors.New("评论分集不匹配，请重新打开")
	}
	for i := range out.Items {
		if strings.TrimSpace(out.Items[i].Author) == "" {
			out.Items[i].Author = "红果用户"
		}
		if out.Items[i].Likes < 0 {
			out.Items[i].Likes = 0
		}
		if out.Items[i].ReplyCount < 0 {
			out.Items[i].ReplyCount = 0
		}
	}
	return out, nil
}

func (c *Client) Danmaku(ctx context.Context, seriesID, videoID string, durationMs, startMs int64) (DanmakuWindow, error) {
	if !reNumericID.MatchString(seriesID) || !reNumericID.MatchString(videoID) {
		return DanmakuWindow{}, errors.New("红果剧集或分集 ID 无效")
	}
	q := url.Values{
		"durationMs": {strconv.FormatInt(max(durationMs, 0), 10)},
		"startMs":    {strconv.FormatInt(max(startMs, 0), 10)},
	}
	var out DanmakuWindow
	path := fmt.Sprintf("/v1/series/%s/episodes/%s/danmaku", seriesID, videoID)
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out); err != nil {
		return DanmakuWindow{}, err
	}
	return out, nil
}

func (c *Client) AccountStatus(ctx context.Context) (AccountStatus, error) {
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/v1/account/status", nil, nil, &raw); err != nil {
		return AccountStatus{}, err
	}
	st := AccountStatus{
		LoggedIn:  asBool(raw["loggedIn"]) || asBool(raw["ok"]) || strings.EqualFold(asString(raw["status"]), "ok") || strings.EqualFold(asString(raw["status"]), "valid"),
		Account:   firstNonEmpty(asString(raw["account"]), asString(raw["nickname"]), asString(raw["userName"]), asString(raw["user_name"])),
		Nickname:  firstNonEmpty(asString(raw["nickname"]), asString(raw["userName"]), asString(raw["user_name"])),
		UserID:    firstNonEmpty(asString(raw["userId"]), asString(raw["user_id"]), asString(raw["uid"])),
		Source:    asString(raw["source"]),
		Status:    asString(raw["status"]),
		Reachable: true,
	}
	if !st.LoggedIn && (st.UserID != "" || st.Account != "") {
		st.LoggedIn = true
	}
	st.DisplayName = firstNonEmpty(st.Nickname, st.Account, st.UserID, "服务端共享红果账号")
	return st, nil
}

func (c *Client) AccountFavoriteIDs(ctx context.Context) ([]string, error) {
	var res AccountListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/account/favorites", nil, nil, &res); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(res.Items))
	for _, item := range res.Items {
		var m map[string]any
		if json.Unmarshal(item, &m) != nil {
			continue
		}
		id := firstNonEmpty(asString(m["series_id"]), asString(m["seriesId"]), asString(m["id"]))
		if !reNumericID.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func (c *Client) AccountFavoriteState(ctx context.Context, seriesID string) (bool, error) {
	if !reNumericID.MatchString(seriesID) {
		return false, errors.New("红果剧集 ID 无效")
	}
	var res AccountFavoriteResult
	if err := c.doJSON(ctx, http.MethodGet, "/v1/account/favorites/"+seriesID, nil, nil, &res); err != nil {
		return false, err
	}
	if res.SeriesID != "" && res.SeriesID != seriesID {
		return false, errors.New("红果收藏状态尚未确认")
	}
	return res.Favorited, nil
}

func (c *Client) SetAccountFavorite(ctx context.Context, seriesID string, favorited bool) (bool, error) {
	if !reNumericID.MatchString(seriesID) {
		return false, errors.New("红果剧集 ID 无效")
	}
	var res AccountFavoriteResult
	payload := map[string]bool{"favorited": favorited}
	if err := c.doJSON(ctx, http.MethodPut, "/v1/account/favorites/"+seriesID, nil, payload, &res); err != nil {
		return false, err
	}
	if res.SeriesID != seriesID || res.Favorited != favorited {
		return false, errors.New("红果收藏状态尚未确认")
	}
	return res.Favorited, nil
}

func (c *Client) AccountLikes(ctx context.Context, offset, count int) (AccountLikesPage, error) {
	if offset < 0 {
		offset = 0
	}
	if count <= 0 || count > 100 {
		count = 20
	}
	q := url.Values{"offset": {strconv.Itoa(offset)}, "count": {strconv.Itoa(count)}}
	var res AccountListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/account/likes", q, nil, &res); err != nil {
		return AccountLikesPage{}, err
	}
	order := []string{}
	byID := map[string]Series{}
	vids := map[string]string{}
	indices := map[string][]int{}
	for _, raw := range res.Items {
		var row map[string]any
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		video, _ := row["video_data"].(map[string]any)
		if video == nil {
			continue
		}
		info, _ := video["video_detail"].(map[string]any)
		id := firstNonEmpty(asString(info["series_id_str"]), asString(video["series_id"]), asString(info["series_id"]))
		if !reNumericID.MatchString(id) {
			continue
		}
		if _, exists := byID[id]; !exists {
			title := firstNonEmpty(asString(info["series_title"]), asString(info["series_name"]))
			cover := firstNonEmpty(asString(info["series_cover"]), asString(video["cover"]))
			intro := asString(info["series_intro"])
			epCnt := asInt(info["episode_cnt"])
			s := Series{ID: id, Title: title, CoverURL: cover, Description: intro, EpisodeCount: epCnt}
			if s.Title == "" {
				if cached, ok := c.Known(id); ok {
					s = cached
				} else if det, err := c.Detail(ctx, id); err == nil {
					s = det.Series
				}
			}
			if s.Title == "" {
				s.Title = "红果作品 " + id
			}
			byID[id] = s
			order = append(order, id)
			if vid := asString(video["vid"]); vid != "" {
				vids[id] = vid
			}
		}
		if idx := asInt(video["vid_index"]); idx > 0 {
			indices[id] = append(indices[id], idx)
		}
	}
	items := make([]Series, 0, len(order))
	for _, id := range order {
		s := byID[id]
		if eps := uniqueSortedInts(indices[id]); len(eps) > 0 {
			parts := make([]string, len(eps))
			for i, n := range eps {
				parts[i] = strconv.Itoa(n)
			}
			s.Badge = "已赞第 " + strings.Join(parts, "、") + " 集"
		} else {
			s.Badge = "已点赞"
		}
		c.Remember(s)
		items = append(items, s)
	}
	return AccountLikesPage{
		Items:         items,
		LikedVideoIDs: vids,
		HasMore:       res.HasMore && res.NextOffset > offset,
		NextOffset:    res.NextOffset,
		RecordCount:   len(res.Items),
	}, nil
}

func (c *Client) AccountHistory(ctx context.Context, offset, limit int) (AccountHistoryPage, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	q := url.Values{"offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}}
	var res AccountListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/account/history", q, nil, &res); err != nil {
		return AccountHistoryPage{}, err
	}
	out := make([]AccountHistoryItem, 0, len(res.Items))
	seen := map[string]bool{}
	for _, raw := range res.Items {
		var row map[string]any
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		id := firstNonEmpty(
			asString(row["series_id"]),
			asString(row["seriesId"]),
			asString(row["book_id"]),
			asString(row["id"]),
		)
		if !reNumericID.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		title := firstNonEmpty(asString(row["series_title"]), asString(row["series_name"]), asString(row["title"]), asString(row["book_name"]))
		cover := firstNonEmpty(asString(row["series_cover"]), asString(row["cover"]), asString(row["coverUrl"]), asString(row["thumb_url"]))
		intro := firstNonEmpty(asString(row["series_intro"]), asString(row["description"]), asString(row["abstract"]))
		epCnt := firstPositive(asInt(row["episode_cnt"]), asInt(row["episodeCount"]), asInt(row["serial_count"]))
		epIdx := firstPositive(asInt(row["vid_index"]), asInt(row["episode_index"]), asInt(row["episodeIndex"]), asInt(row["current_episode"]))
		epID := firstNonEmpty(asString(row["vid"]), asString(row["video_id"]), asString(row["episode_id"]))
		progSec := asInt(row["progress_sec"])
		if progSec == 0 {
			if ms := asInt(row["play_time_ms"]); ms > 0 {
				progSec = ms / 1000
			} else if ms := asInt(row["progress_ms"]); ms > 0 {
				progSec = ms / 1000
			}
		}
		var watchedAt time.Time
		if ts := asInt64(row["update_time"]); ts > 0 {
			watchedAt = unixMaybeMillis(ts)
		} else if ts := asInt64(row["watched_at"]); ts > 0 {
			watchedAt = unixMaybeMillis(ts)
		}
		s := Series{ID: id, Title: title, CoverURL: cover, Description: intro, EpisodeCount: epCnt}
		if s.Title == "" {
			if cached, ok := c.Known(id); ok {
				s = cached
			}
		}
		if s.Title == "" {
			s.Title = "红果作品 " + id
		}
		c.Remember(s)
		out = append(out, AccountHistoryItem{
			Series:       s,
			EpisodeID:    epID,
			EpisodeIndex: epIdx,
			ProgressSec:  progSec,
			WatchedAt:    watchedAt,
		})
	}
	return AccountHistoryPage{
		Items:      out,
		HasMore:    res.HasMore && res.NextOffset > offset,
		NextOffset: res.NextOffset,
	}, nil
}

// --- internal decoding helpers ---

type rawSeries struct {
	ID           string `json:"id"`
	SeriesID     string `json:"seriesId"`
	Title        string `json:"title"`
	Name         string `json:"name"`
	CoverURL     string `json:"coverUrl"`
	Cover        string `json:"cover"`
	Description  string `json:"description"`
	Badge        string `json:"badge"`
	EpisodeCount int    `json:"episodeCount"`
	Episodes     int    `json:"episodes"`
	Category     string `json:"category"`
	Score        string `json:"score"`
	ContentType  string `json:"contentType"`
}

func (r rawSeries) toSeries(fallbackType string) Series {
	ct := firstNonEmpty(r.ContentType, fallbackType)
	return Series{
		ID:           firstNonEmpty(r.ID, r.SeriesID),
		Title:        firstNonEmpty(r.Title, r.Name),
		CoverURL:     firstNonEmpty(r.CoverURL, r.Cover),
		Description:  r.Description,
		Badge:        r.Badge,
		EpisodeCount: firstPositive(r.EpisodeCount, r.Episodes),
		Category:     r.Category,
		Score:        r.Score,
		ContentType:  ct,
	}
}

type rawCatalogPage struct {
	Items   []rawSeries `json:"items"`
	HasMore bool        `json:"hasMore"`
	Ranking *Ranking    `json:"ranking"`
}

func (c *Client) decodeCatalogPage(raw rawCatalogPage, fallbackType string) CatalogPage {
	items := make([]Series, 0, len(raw.Items))
	for _, r := range raw.Items {
		s := r.toSeries(fallbackType)
		if s.ID == "" {
			continue
		}
		if raw.Ranking != nil {
			if pos, ok := raw.Ranking.Positions[s.ID]; ok {
				s.Rank = pos.Rank
				s.Heat = pos.Heat
				if pos.Rank != nil && *pos.Rank > 0 {
					s.Badge = fmt.Sprintf("TOP %d", *pos.Rank)
				}
			}
		}
		c.Remember(s)
		items = append(items, s)
	}
	return CatalogPage{Items: items, HasMore: raw.HasMore, Ranking: raw.Ranking}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

func firstPositive(ns ...int) int {
	for _, n := range ns {
		if n > 0 {
			return n
		}
	}
	return 0
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	}
	return ""
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	}
	return 0
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}

func unixMaybeMillis(ts int64) time.Time {
	if ts > 1_000_000_000_000 {
		return time.UnixMilli(ts).UTC()
	}
	return time.Unix(ts, 0).UTC()
}

func uniqueSortedInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := map[int]bool{}
	out := make([]int, 0, len(in))
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
