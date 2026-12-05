package tvbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	doubanReferer  = "https://movie.douban.com/"
	doubanPageSize = 24
)

// shelf is one Discover category with its Douban and TMDB queries.
type shelf struct {
	DiscoverCategory
	tv         bool
	doubanTag  string
	doubanSort string // "recommend" or "rank"
	tmdbPath   string
	tmdbQuery  string
}

var shelves = []shelf{
	{DiscoverCategory{"movie_hot", "热门电影"}, false, "热门", "recommend", "/trending/movie/week", ""},
	{DiscoverCategory{"tv_hot", "热门剧集"}, true, "热门", "recommend", "/trending/tv/week", ""},
	{DiscoverCategory{"movie_top", "高分电影"}, false, "豆瓣高分", "rank", "/discover/movie", "sort_by=vote_average.desc&vote_count.gte=1000"},
	{DiscoverCategory{"tv_cn", "华语剧"}, true, "国产剧", "recommend", "/discover/tv", "sort_by=popularity.desc&with_original_language=zh"},
	{DiscoverCategory{"tv_us", "美剧"}, true, "美剧", "recommend", "/discover/tv", "sort_by=popularity.desc&with_origin_country=US"},
	{DiscoverCategory{"tv_jp", "日剧"}, true, "日剧", "recommend", "/discover/tv", "sort_by=popularity.desc&with_origin_country=JP"},
	{DiscoverCategory{"tv_kr", "韩剧"}, true, "韩剧", "recommend", "/discover/tv", "sort_by=popularity.desc&with_origin_country=KR"},
	{DiscoverCategory{"anime", "动漫"}, true, "日本动画", "recommend", "/discover/tv", "sort_by=popularity.desc&with_genres=16"},
	{DiscoverCategory{"doc", "纪录片"}, true, "纪录片", "recommend", "/discover/tv", "sort_by=popularity.desc&with_genres=99"},
	{DiscoverCategory{"variety", "综艺"}, true, "综艺", "recommend", "/discover/tv", "sort_by=popularity.desc&with_genres=10764|10767"},
}

// mood is a MoodPreset plus the Douban shelf tag it browses.
type mood struct {
	MoodPreset
	tag string
	tv  bool
}

var moods = []mood{
	{MoodPreset{"下饭", []string{"情景喜剧", "综艺", "美食", "家庭"}}, "综艺", true},
	{MoodPreset{"悬疑烧脑", []string{"悬疑", "烧脑", "推理", "犯罪"}}, "悬疑", false},
	{MoodPreset{"科幻", []string{"科幻", "太空", "赛博朋克", "时间旅行"}}, "科幻", false},
	{MoodPreset{"治愈", []string{"治愈", "温情", "成长", "动画"}}, "治愈", false},
	{MoodPreset{"喜剧解压", []string{"喜剧", "搞笑", "爆笑", "无厘头"}}, "喜剧", false},
	{MoodPreset{"催泪", []string{"催泪", "亲情", "爱情", "感人"}}, "爱情", false},
	{MoodPreset{"夜宵", []string{"深夜食堂", "美食", "日剧", "治愈"}}, "日剧", true},
	{MoodPreset{"聚会", []string{"喜剧", "动作", "恐怖", "综艺"}}, "动作", false},
	{MoodPreset{"回南天", []string{"港剧", "文艺", "治愈", "悬疑"}}, "港剧", true},
	{MoodPreset{"背景音", []string{"综艺", "脱口秀", "情景喜剧", "纪录片"}}, "综艺", true},
}

// DiscoverCategories returns the Discover shelves in display order.
func DiscoverCategories() []DiscoverCategory {
	out := make([]DiscoverCategory, len(shelves))
	for i, s := range shelves {
		out[i] = s.DiscoverCategory
	}
	return out
}

// MoodPresets returns the curated mood / scene presets.
func MoodPresets() []MoodPreset {
	out := make([]MoodPreset, len(moods))
	for i, m := range moods {
		out[i] = MoodPreset{Label: m.Label, Keywords: append([]string(nil), m.Keywords...)}
	}
	return out
}

// ExpandMoodQuery returns q followed by the keywords of every mood preset it
// names, without duplicates. A query that names no mood returns just q.
func ExpandMoodQuery(q string) []string {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	out := []string{q}
	for _, m := range matchMoods(q) {
		for _, kw := range m.Keywords {
			if !containsString(out, kw) {
				out = append(out, kw)
			}
		}
	}
	return out
}

func matchMoods(q string) []mood {
	q = strings.TrimSpace(q)
	var out []mood
	for _, m := range moods {
		if strings.Contains(q, m.Label) || utf8.RuneCountInString(q) >= 2 && strings.Contains(m.Label, q) {
			out = append(out, m)
		}
	}
	return out
}

// Discover returns one page (from 1) of a shelf and whether more pages exist.
// With a TMDB key it asks TMDB and falls back to Douban on any TMDB error.
func (c *Client) Discover(ctx context.Context, catID string, page int, tmdbKey string) ([]DiscoverItem, bool, error) {
	var sh *shelf
	for i := range shelves {
		if shelves[i].ID == catID {
			sh = &shelves[i]
		}
	}
	if sh == nil {
		return nil, false, fmt.Errorf("tvbox: unknown discover category %q", catID)
	}
	page = max(page, 1)
	if key := strings.TrimSpace(tmdbKey); key != "" {
		q, _ := url.ParseQuery(sh.tmdbQuery)
		q.Set("page", strconv.Itoa(page))
		var p tmdbPage
		if err := c.tmdbGet(ctx, key, sh.tmdbPath, q, &p); err == nil {
			return c.tmdbItems(p.Results, sh.tv), p.Page < p.TotalPages, nil
		}
	}
	items, err := c.doubanShelf(ctx, sh.tv, sh.doubanTag, sh.doubanSort, page)
	if err != nil {
		return nil, false, err
	}
	return items, len(items) >= doubanPageSize, nil
}

// SearchDiscover searches titles for query and the keywords of any mood it
// names. Without a TMDB key, or when TMDB fails, it uses Douban suggestions
// plus the Douban shelf of each named mood.
func (c *Client) SearchDiscover(ctx context.Context, query string, tmdbKey string) ([]DiscoverItem, error) {
	queries := ExpandMoodQuery(query)
	if len(queries) == 0 {
		return nil, nil
	}
	if key := strings.TrimSpace(tmdbKey); key != "" {
		jobs := make([]discoverJob, len(queries))
		for i, q := range queries {
			jobs[i] = func(ctx context.Context) ([]DiscoverItem, error) { return c.tmdbSearch(ctx, key, q) }
		}
		if items, err := runDiscoverJobs(ctx, jobs); err == nil {
			return items, nil
		}
	}
	var jobs []discoverJob
	for _, m := range matchMoods(query) {
		jobs = append(jobs, func(ctx context.Context) ([]DiscoverItem, error) {
			return c.doubanShelf(ctx, m.tv, m.tag, "recommend", 1)
		})
	}
	for _, q := range queries {
		jobs = append(jobs, func(ctx context.Context) ([]DiscoverItem, error) { return c.doubanSuggest(ctx, q) })
	}
	return runDiscoverJobs(ctx, jobs)
}

type discoverJob func(context.Context) ([]DiscoverItem, error)

// runDiscoverJobs runs jobs concurrently and concatenates their items in job
// order without duplicates. It fails only when every job fails.
func runDiscoverJobs(ctx context.Context, jobs []discoverJob) ([]DiscoverItem, error) {
	results := make([][]DiscoverItem, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = job(ctx)
		}()
	}
	wg.Wait()
	var out []DiscoverItem
	seen := map[string]bool{}
	var firstErr error
	failed := 0
	for i, items := range results {
		if errs[i] != nil {
			failed++
			if firstErr == nil {
				firstErr = errs[i]
			}
			continue
		}
		for _, it := range items {
			key := it.Source + ":" + strconv.FormatBool(it.IsTV) + ":" + it.ID
			if !seen[key] {
				seen[key] = true
				out = append(out, it)
			}
		}
	}
	if failed > 0 && failed == len(jobs) {
		return nil, firstErr
	}
	return out, nil
}

// ---------------------------------------------------------------- Douban

func (c *Client) doubanGet(ctx context.Context, p string, q url.Values, out any) error {
	data, _, err := c.do(ctx, http.MethodGet, c.doubanBase+p, q, map[string]string{"Referer": doubanReferer}, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("tvbox: Douban %s returned invalid JSON: %w", p, err)
	}
	return nil
}

func (c *Client) doubanShelf(ctx context.Context, tv bool, tag, sort string, page int) ([]DiscoverItem, error) {
	kind := "movie"
	if tv {
		kind = "tv"
	}
	q := url.Values{
		"type": {kind}, "tag": {tag}, "sort": {sort},
		"page_limit": {strconv.Itoa(doubanPageSize)}, "page_start": {strconv.Itoa((page - 1) * doubanPageSize)},
	}
	var r struct {
		Subjects []struct {
			ID    flexString `json:"id"`
			Title flexString `json:"title"`
			Cover flexString `json:"cover"`
			Rate  flexString `json:"rate"`
		} `json:"subjects"`
	}
	if err := c.doubanGet(ctx, "/j/search_subjects", q, &r); err != nil {
		return nil, err
	}
	items := make([]DiscoverItem, 0, len(r.Subjects))
	for _, s := range r.Subjects {
		items = append(items, DiscoverItem{
			Source: "douban", ID: string(s.ID), Title: strings.TrimSpace(string(s.Title)),
			CoverURL: string(s.Cover), Score: string(s.Rate), IsTV: tv,
		})
	}
	return items, nil
}

func (c *Client) doubanSuggest(ctx context.Context, q string) ([]DiscoverItem, error) {
	var r []struct {
		ID      flexString `json:"id"`
		Title   flexString `json:"title"`
		Img     flexString `json:"img"`
		Year    flexString `json:"year"`
		Type    flexString `json:"type"`
		Episode flexString `json:"episode"`
	}
	if err := c.doubanGet(ctx, "/j/subject_suggest", url.Values{"q": {q}}, &r); err != nil {
		return nil, err
	}
	var items []DiscoverItem
	for _, s := range r {
		if s.Type != "movie" { // Douban labels TV shows "movie" too; skip celebrities
			continue
		}
		items = append(items, DiscoverItem{
			Source: "douban", ID: string(s.ID), Title: strings.TrimSpace(string(s.Title)),
			CoverURL: string(s.Img), Year: string(s.Year), IsTV: s.Episode != "",
		})
	}
	return items, nil
}

// ---------------------------------------------------------------- TMDB

type tmdbPage struct {
	Page       int        `json:"page"`
	TotalPages int        `json:"total_pages"`
	Results    []tmdbItem `json:"results"`
}

type tmdbItem struct {
	ID            int64    `json:"id"`
	MediaType     string   `json:"media_type"`
	Title         string   `json:"title"`
	Name          string   `json:"name"`
	PosterPath    string   `json:"poster_path"`
	VoteAverage   float64  `json:"vote_average"`
	ReleaseDate   string   `json:"release_date"`
	FirstAirDate  string   `json:"first_air_date"`
	Overview      string   `json:"overview"`
	GenreIDs      []int    `json:"genre_ids"`
	OriginCountry []string `json:"origin_country"`
}

var tmdbGenres = map[int]string{
	28: "动作", 12: "冒险", 16: "动画", 35: "喜剧", 80: "犯罪", 99: "纪录", 18: "剧情", 10751: "家庭",
	14: "奇幻", 36: "历史", 27: "恐怖", 10402: "音乐", 9648: "悬疑", 10749: "爱情", 878: "科幻",
	53: "惊悚", 10752: "战争", 37: "西部", 10759: "动作冒险", 10762: "儿童", 10764: "真人秀",
	10765: "科幻奇幻", 10766: "肥皂剧", 10767: "脱口秀", 10768: "战争政治",
}

// tmdbGet sends a v4 read access token (a JWT) as a Bearer header and a v3
// API key as the api_key parameter.
func (c *Client) tmdbGet(ctx context.Context, key, p string, q url.Values, out any) error {
	q.Set("language", "zh-CN")
	headers := map[string]string{"Accept": "application/json"}
	if strings.HasPrefix(key, "eyJ") || strings.Count(key, ".") >= 2 {
		headers["Authorization"] = "Bearer " + key
	} else {
		q.Set("api_key", key)
	}
	data, _, err := c.do(ctx, http.MethodGet, c.tmdbBase+p, q, headers, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (c *Client) tmdbSearch(ctx context.Context, key, query string) ([]DiscoverItem, error) {
	var p tmdbPage
	if err := c.tmdbGet(ctx, key, "/search/multi", url.Values{"query": {query}}, &p); err != nil {
		return nil, err
	}
	results := p.Results[:0:0]
	for _, r := range p.Results {
		if r.MediaType == "movie" || r.MediaType == "tv" {
			results = append(results, r)
		}
	}
	return c.tmdbItems(results, false), nil
}

func (c *Client) tmdbItems(results []tmdbItem, shelfTV bool) []DiscoverItem {
	items := make([]DiscoverItem, 0, len(results))
	for _, r := range results {
		it := DiscoverItem{
			Source: "tmdb", ID: strconv.FormatInt(r.ID, 10),
			Title:    firstNonEmpty(r.Title, r.Name),
			Year:     yearOf(firstNonEmpty(r.ReleaseDate, r.FirstAirDate)),
			Overview: strings.TrimSpace(r.Overview),
			IsTV:     r.MediaType == "tv" || r.MediaType == "" && shelfTV,
		}
		if r.PosterPath != "" {
			it.CoverURL = c.tmdbImageBase + r.PosterPath
		}
		if r.VoteAverage > 0 {
			it.Score = strconv.FormatFloat(r.VoteAverage, 'f', 1, 64)
		}
		if len(r.OriginCountry) > 0 {
			it.Area = r.OriginCountry[0]
		}
		for _, g := range r.GenreIDs {
			if name := tmdbGenres[g]; name != "" {
				it.Genres = append(it.Genres, name)
			}
		}
		items = append(items, it)
	}
	return items
}

func yearOf(date string) string {
	if len(date) >= 4 {
		return date[:4]
	}
	return ""
}

// RankDiscoverItems returns a copy of items softly re-ranked using local
// watch history, favorites, and search history while preserving discovery
// freshness.
//
// A title the user already watched moves back. Every other item gets a small
// score: a favorite, a sequel or relative of a watched or favorited title, a title naming a
// recent search, and a genre the user leans toward move forward. Genres the
// user leans toward come from the items in the list that match their history
// or favorites, plus the keywords of their searches (moods expanded). An item
// moves at most rankStep positions per point of score, so the list keeps its
// order of freshness, and with no signals it keeps its order exactly.
func RankDiscoverItems(items []DiscoverItem, history []HistoryEntry, favorites []FavoriteEntry, searches []string) []DiscoverItem {
	const rankStep = 4
	out := append([]DiscoverItem(nil), items...)
	watched := map[string]bool{}
	var liked []string // titles whose relatives move forward
	for _, h := range history {
		if t := rankKey(h.Title); t != "" {
			watched[t] = true
			liked = append(liked, t)
		}
	}
	favorite := map[string]bool{}
	for _, f := range favorites {
		if t := rankKey(f.Title); t != "" {
			favorite[t] = true
			liked = append(liked, t)
		}
	}
	var terms []string // search words matched against titles and genres
	for _, s := range searches {
		for _, kw := range ExpandMoodQuery(s) {
			if t := rankKey(kw); utf8.RuneCountInString(t) >= 2 && !containsString(terms, t) {
				terms = append(terms, t)
			}
		}
	}
	if len(liked) == 0 && len(terms) == 0 {
		return out
	}
	genres := map[string]bool{}
	for _, it := range out {
		if t := rankKey(it.Title); watched[t] || favorite[t] {
			for _, g := range it.Genres {
				genres[g] = true
			}
		}
	}

	keys := make([]float64, len(out))
	for i, it := range out {
		t := rankKey(it.Title)
		if watched[t] {
			keys[i] = float64(i) + rankStep*1.5
			continue
		}
		score := 0.0
		switch {
		case favorite[t]:
			score += 0.5
		case relatedTitle(t, liked):
			score++
		}
		if relatedTitle(t, terms) {
			score++
		}
		genreHits := 0.0
		for _, g := range it.Genres {
			if genres[g] || relatedTitle(rankKey(g), terms) {
				genreHits += 0.5
			}
		}
		score += min(genreHits, 1)
		keys[i] = float64(i) - rankStep*min(score, 2)
	}
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return keys[order[a]] < keys[order[b]] })
	ranked := make([]DiscoverItem, len(out))
	for i, j := range order {
		ranked[i] = out[j]
	}
	return ranked
}

// rankKey lowercases a title and keeps only its letters and digits, so
// "庆余年 第二季" and "庆余年·第二季" compare equal.
func rankKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// relatedTitle reports whether t contains, or is contained in, one of refs
// of at least two characters.
func relatedTitle(t string, refs []string) bool {
	if t == "" {
		return false
	}
	for _, r := range refs {
		if utf8.RuneCountInString(r) >= 2 && (strings.Contains(t, r) || utf8.RuneCountInString(t) >= 2 && strings.Contains(r, t)) {
			return true
		}
	}
	return false
}
