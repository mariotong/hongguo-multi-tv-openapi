package tvbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// OnlineSubQuery identifies the movie or episode to search subtitles for.
type OnlineSubQuery struct {
	Title   string
	Year    string
	TMDBID  string
	IMDbID  string
	IsTV    bool
	Season  int
	Episode int
	// WyzieKey is the user's own Wyzie Subs API key. Wyzie answers 401 to
	// keyless requests and forbids shipping a key inside a desktop app, so
	// the Wyzie channel only runs when the user supplies one.
	WyzieKey string
}

// Online subtitle origins; tests point them at httptest servers.
var (
	wyzieBase  = "https://sub.wyzie.io"
	subf2mBase = "https://subf2m.co"
)

const (
	maxOnlineSubs = 12
	subf2mPerLang = 3
)

// subf2mLangs are the language pages fetched, in preference order. Other
// codes (big-5-code among them) fall back to a huge all-language listing
// when the title has none, which takes longer than a player can wait.
var subf2mLangs = []struct{ code, lang, label string }{
	{"chinese-bg-code", "zh-CN", "简体中文"},
	{"english", "en", "英文"},
}

// SearchOnlineSubtitles searches public online subtitle sources and returns
// downloadable tracks ordered with Chinese subtitles first.
func (c *Client) SearchOnlineSubtitles(ctx context.Context, q OnlineSubQuery) ([]SubtitleTrack, error) {
	q.Title = strings.TrimSpace(q.Title)
	q.TMDBID, q.IMDbID = strings.TrimSpace(q.TMDBID), strings.TrimSpace(q.IMDbID)
	// subf2m only knows original (mostly English) titles, so a Chinese title
	// is resolved through every.film even when the IDs are already known.
	searchTitle := q.Title
	if q.Title != "" && ((q.TMDBID == "" && q.IMDbID == "") || hasHan(q.Title)) {
		if m, err := c.LookupEveryfilm(ctx, q.Title, q.Year, q.IsTV); err == nil {
			q.TMDBID, q.IMDbID = firstNonEmpty(q.TMDBID, m.TMDBID), firstNonEmpty(q.IMDbID, m.IMDbID)
			if q.Year == "" {
				q.Year = m.Year
			}
			if hasHan(searchTitle) && m.OriginalTitle != "" {
				searchTitle = m.OriginalTitle
			}
		}
	}

	var tracks []SubtitleTrack
	var errs []error
	if q.WyzieKey != "" && (q.TMDBID != "" || q.IMDbID != "") {
		ts, err := c.searchWyzie(ctx, q)
		if err != nil {
			errs = append(errs, err)
		}
		tracks = ts
	}
	if len(tracks) == 0 && searchTitle != "" && !hasHan(searchTitle) {
		ts, err := c.searchSubf2m(ctx, searchTitle, q)
		if err != nil {
			errs = append(errs, err)
		}
		tracks = ts
	}
	if len(tracks) == 0 && len(errs) > 0 {
		return nil, errs[len(errs)-1]
	}
	return rankOnlineSubs(tracks), nil
}

type wyzieSub struct {
	URL      string `json:"url"`
	Display  string `json:"display"`
	Language string `json:"language"`
	Format   string `json:"format"`
	Release  string `json:"release"`
	Source   string `json:"source"`
}

func (c *Client) searchWyzie(ctx context.Context, q OnlineSubQuery) ([]SubtitleTrack, error) {
	params := url.Values{"id": {firstNonEmpty(q.TMDBID, q.IMDbID)}, "key": {q.WyzieKey}}
	if q.IsTV && q.Season > 0 && q.Episode > 0 {
		params.Set("season", strconv.Itoa(q.Season))
		params.Set("episode", strconv.Itoa(q.Episode))
	}
	data, _, err := c.do(ctx, http.MethodGet, wyzieBase+"/search", params, map[string]string{"Accept": "application/json"}, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && (se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden) {
			return nil, fmt.Errorf("Wyzie 字幕 API key 无效（HTTP %d）", se.Code)
		}
		return nil, fmt.Errorf("Wyzie 字幕搜索失败: %w", err)
	}
	return parseWyzie(data)
}

func parseWyzie(data []byte) ([]SubtitleTrack, error) {
	var subs []wyzieSub
	if err := json.Unmarshal(data, &subs); err != nil {
		return nil, fmt.Errorf("Wyzie 字幕结果无法解析: %w", err)
	}
	out := make([]SubtitleTrack, 0, len(subs))
	for _, s := range subs {
		if !isHTTP(s.URL) {
			continue
		}
		name := firstNonEmpty(s.Display, s.Language, "字幕")
		if r := strings.TrimSpace(s.Release); r != "" {
			name += " · " + r
		}
		out = append(out, SubtitleTrack{URL: s.URL, Name: name + " · Wyzie", Lang: strings.TrimSpace(s.Language), Format: strings.ToLower(strings.TrimSpace(s.Format))})
	}
	return out, nil
}

var (
	subf2mTitleRe = regexp.MustCompile(`<a href=["']/subtitles/([A-Za-z0-9-]+)["'][^>]*>([^<]*)</a>`)
	subf2mYearRe  = regexp.MustCompile(`\(\s*((?:19|20)\d{2})\s*\)`)
	subf2mItemRe  = regexp.MustCompile(`href=["'](/subtitles/[A-Za-z0-9-]+/([a-z0-9-]+)/(\d+))["']`)
	subf2mRelRe   = regexp.MustCompile(`(?s)<ul class=["']scrolllist["']>\s*<li>([^<]+)</li>`)
	seasonNumRe   = regexp.MustCompile(`season\s*(\d{1,2})\b|\b(\d{1,2})(?:st|nd|rd|th)\s+season`)
	seasonWords   = []string{"first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth",
		"eleventh", "twelfth", "thirteenth", "fourteenth", "fifteenth", "sixteenth", "seventeenth", "eighteenth", "nineteenth", "twentieth"}
)

// searchSubf2m finds the title page on subf2m, then lists its Chinese and
// English subtitles. Every failure is soft: it returns what it has.
func (c *Client) searchSubf2m(ctx context.Context, title string, q OnlineSubQuery) ([]SubtitleTrack, error) {
	data, _, err := c.do(ctx, http.MethodGet, subf2mBase+"/subtitles/searchbytitle", url.Values{"query": {title}}, nil, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return nil, fmt.Errorf("subf2m 搜索失败: %w", err)
	}
	slug := pickSubf2mSlug(string(data), title, q)
	if slug == "" {
		return nil, nil
	}
	results := make([][]SubtitleTrack, len(subf2mLangs))
	var wg sync.WaitGroup
	for i, l := range subf2mLangs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			page := subf2mBase + "/subtitles/" + slug + "/" + l.code
			body, _, err := c.do(ctx, http.MethodGet, page, nil, map[string]string{"Referer": subf2mBase + "/subtitles/" + slug}, DefaultUserAgent, maxAPIBytes)
			if err == nil {
				results[i] = parseSubf2mList(string(body), l.code, l.lang, l.label, q)
			}
		}()
	}
	wg.Wait()
	var out []SubtitleTrack
	for _, r := range results {
		out = append(out, r...)
	}
	return out, nil
}

// pickSubf2mSlug scores the search page's title links by title, year and,
// for TV, season. It returns "" when nothing matches the title.
func pickSubf2mSlug(page, title string, q OnlineSubQuery) string {
	nq := normTitle(title)
	best, bestScore := "", 0
	for _, m := range subf2mTitleRe.FindAllStringSubmatch(page, -1) {
		slug, text := m[1], strings.TrimSpace(html.UnescapeString(m[2]))
		if slug == "searchbytitle" || text == "" {
			continue
		}
		year := ""
		if ym := subf2mYearRe.FindAllStringSubmatch(text, -1); len(ym) > 0 {
			year = ym[len(ym)-1][1]
		}
		bare := strings.TrimSpace(subf2mYearRe.ReplaceAllString(text, ""))
		nt := normTitle(bare)
		score := 0
		switch {
		case nt == nq:
			score = 6
		case strings.HasPrefix(nt, nq):
			score = 3
		default:
			continue
		}
		season := subf2mSeason(bare + " " + strings.ReplaceAll(slug, "-", " "))
		if q.IsTV {
			switch {
			case q.Season > 0 && season == q.Season:
				score += 5
			case q.Season > 0 && season > 0:
				continue
			case q.Season > 1 || nt != nq: // a page without seasons is a miniseries named exactly so
				continue
			}
		} else {
			if season > 0 {
				score -= 5
			}
			switch {
			case q.Year != "" && year == q.Year:
				score += 3
			case q.Year != "" && year != "":
				score -= 4
			}
		}
		if score > bestScore {
			best, bestScore = slug, score
		}
	}
	if bestScore < 3 {
		return ""
	}
	return best
}

func subf2mSeason(s string) int {
	s = strings.ToLower(s)
	if m := seasonNumRe.FindStringSubmatch(s); m != nil {
		return atoiSafe(firstNonEmpty(m[1], m[2]))
	}
	for i, w := range seasonWords {
		if strings.Contains(s, w+" season") {
			return i + 1
		}
	}
	return 0
}

// parseSubf2mList reads one language page. For an episode only releases
// naming that episode are kept: a season pack would play episode one.
func parseSubf2mList(page, code, lang, label string, q OnlineSubQuery) []SubtitleTrack {
	var out []SubtitleTrack
	seen := map[string]bool{}
	for _, chunk := range strings.Split(page, "class='item")[1:] {
		m := subf2mItemRe.FindStringSubmatch(chunk)
		if m == nil || m[2] != code || seen[m[1]] {
			continue
		}
		release := ""
		if r := subf2mRelRe.FindStringSubmatch(chunk); r != nil {
			release = strings.TrimSpace(html.UnescapeString(r[1]))
		}
		if q.IsTV && q.Episode > 0 && !namesEpisode(release, q.Season, q.Episode) {
			continue
		}
		seen[m[1]] = true
		name := label
		if release != "" {
			name += " · " + release
		}
		out = append(out, SubtitleTrack{URL: subf2mBase + m[1] + "/download", Name: name + " · subf2m", Lang: lang})
		if len(out) == subf2mPerLang {
			break
		}
	}
	return out
}

func namesEpisode(release string, season, episode int) bool {
	r := strings.ToLower(release)
	if season > 0 && strings.Contains(r, fmt.Sprintf("s%02de%02d", season, episode)) {
		return true
	}
	if season > 0 && strings.Contains(r, fmt.Sprintf("%dx%02d", season, episode)) {
		return true
	}
	return false
}

// rankOnlineSubs drops duplicate URLs, orders 简中 > 中文 > 繁中 > 英文 >
// others (stable within a rank) and keeps the first maxOnlineSubs.
func rankOnlineSubs(tracks []SubtitleTrack) []SubtitleTrack {
	seen := make(map[string]bool, len(tracks))
	out := make([]SubtitleTrack, 0, len(tracks))
	for _, t := range tracks {
		if t.URL == "" || seen[t.URL] {
			continue
		}
		seen[t.URL] = true
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return subLangRank(out[i].Lang, out[i].Name) < subLangRank(out[j].Lang, out[j].Name)
	})
	if len(out) > maxOnlineSubs {
		out = out[:maxOnlineSubs]
	}
	return out
}

// subLangRank ranks a subtitle by language from its code and name (or file
// name): 0 简体, 1 中文, 2 繁體, 3 English, 4 anything else.
func subLangRank(lang, name string) int {
	text := strings.ToLower(lang + " " + name)
	tok := map[string]bool{}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		tok[f] = true
	}
	hasTok := func(ws ...string) bool {
		for _, w := range ws {
			if tok[w] {
				return true
			}
		}
		return false
	}
	han := func(ws ...string) bool {
		for _, w := range ws {
			if strings.Contains(text, w) {
				return true
			}
		}
		return false
	}
	// Short codes (bg = chinese-bg-code, sc, tc) only count next to a
	// Chinese marker: alone, bg is Bulgarian.
	zh := hasTok("zh", "chi", "zho", "chinese") || han("中")
	switch {
	case han("简", "簡") || hasTok("chs", "gbk", "hans", "simplified") || (zh && hasTok("cn", "sg", "sc", "gb", "bg")):
		return 0
	case han("繁") || hasTok("cht", "big5", "hant", "traditional", "zt") || strings.Contains(text, "big-5") || (zh && hasTok("tw", "hk", "tc")):
		return 2
	case zh:
		return 1
	case hasTok("en", "eng", "english") || han("英"):
		return 3
	}
	return 4
}
