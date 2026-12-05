package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hgopenapi"
)

// The OpenAPI has no ranking route. Hongguo's website publishes its rankings
// at /rank/<board>?page=N, 20 series a page, with the list embedded in the
// page as JSON ("rankList", "totalPages"); no signing is needed to read them.

var hgRankSite = "https://hongguoduanju.com"

var hgRankBoards = []FilterOption{
	{Value: "hot-drama", Label: "热播榜"},
	{Value: "hot-real-drama", Label: "真人剧"},
	{Value: "hot-comic-drama", Label: "漫剧"},
	{Value: "hot-ai-drama", Label: "AI 剧"},
	{Value: "new-drama", Label: "新剧榜"},
	{Value: "new-real-drama", Label: "真人新剧"},
	{Value: "new-comic-drama", Label: "漫剧新剧"},
	{Value: "new-ai-drama", Label: "AI 新剧"},
}

// hgRankTTL bounds how long a fetched page is served: the site updates the
// rankings once a day.
const hgRankTTL = 10 * time.Minute

var hgRankTotalPages = regexp.MustCompile(`"totalPages":(\d+)`)

type hgRankPage struct {
	at         time.Time
	series     []hgopenapi.Series
	totalPages int
}

type hgRankCache struct {
	mu    sync.Mutex
	pages map[string]hgRankPage
}

func (h *hongguoMode) rankFeed(ctx context.Context, cursor string, filter url.Values) (FeedPage, error) {
	board := hgRankBoards[0].Value
	if b := filter.Get("board"); slices.ContainsFunc(hgRankBoards, func(o FilterOption) bool { return o.Value == b }) {
		board = b
	}
	pageNo := 1
	if n, err := strconv.Atoi(cursor); err == nil && n >= 1 {
		pageNo = n
	}
	p, err := h.rankPage(ctx, board, pageNo)
	if err != nil {
		return FeedPage{}, err
	}
	out := FeedPage{
		Items:   h.cards(p.series),
		Filters: []FilterGroup{{Key: "board", Label: "榜单", Options: hgRankBoards}},
		HasMore: pageNo < p.totalPages,
	}
	if out.HasMore {
		out.NextCursor = strconv.Itoa(pageNo + 1)
	}
	return out, nil
}

func (h *hongguoMode) rankPage(ctx context.Context, board string, pageNo int) (hgRankPage, error) {
	key := board + "/" + strconv.Itoa(pageNo)
	c := &h.ranks
	c.mu.Lock()
	p, ok := c.pages[key]
	c.mu.Unlock()
	if ok && time.Since(p.at) < hgRankTTL {
		return p, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/rank/%s?page=%d", hgRankSite, board, pageNo), nil)
	if err != nil {
		return hgRankPage{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36")
	resp, err := h.imgHTTP.Do(req)
	if err != nil {
		return hgRankPage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return hgRankPage{}, fmt.Errorf("hongguo rank %s: HTTP %d", board, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return hgRankPage{}, err
	}
	p, err = parseHGRankPage(string(body))
	if err != nil {
		return hgRankPage{}, fmt.Errorf("hongguo rank %s: %w", board, err)
	}
	for _, s := range p.series {
		h.api().Remember(s)
	}
	p.at = time.Now()
	c.mu.Lock()
	if c.pages == nil || len(c.pages) >= 64 {
		c.pages = map[string]hgRankPage{}
	}
	c.pages[key] = p
	c.mu.Unlock()
	return p, nil
}

func parseHGRankPage(html string) (hgRankPage, error) {
	const marker = `"rankList":`
	i := strings.Index(html, marker)
	if i < 0 {
		return hgRankPage{}, fmt.Errorf("no rankList in page")
	}
	var raw []struct {
		SeriesID     string   `json:"seriesId"`
		Rank         int      `json:"rank"`
		Title        string   `json:"title"`
		Cover        string   `json:"cover"`
		HeatText     string   `json:"heatText"`
		ScoreText    string   `json:"scoreText"`
		Description  string   `json:"description"`
		EpisodeCount int      `json:"episodeCount"`
		Tags         []string `json:"tags"`
	}
	if err := json.NewDecoder(strings.NewReader(html[i+len(marker):])).Decode(&raw); err != nil {
		return hgRankPage{}, err
	}
	p := hgRankPage{totalPages: 1}
	if m := hgRankTotalPages.FindStringSubmatch(html); m != nil {
		p.totalPages, _ = strconv.Atoi(m[1])
	}
	for _, r := range raw {
		if r.SeriesID == "" {
			continue
		}
		contentType := "short"
		if slices.Contains(r.Tags, "漫剧") {
			contentType = "comic"
		}
		rank := r.Rank
		p.series = append(p.series, hgopenapi.Series{
			ID:           r.SeriesID,
			Title:        r.Title,
			CoverURL:     r.Cover,
			Description:  r.Description,
			Badge:        fmt.Sprintf("TOP %d", r.Rank),
			EpisodeCount: r.EpisodeCount,
			Score:        strings.TrimSuffix(r.ScoreText, "分"),
			ContentType:  contentType,
			Heat:         r.HeatText,
			Rank:         &rank,
		})
	}
	return p, nil
}
