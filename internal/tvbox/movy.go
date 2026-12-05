package tvbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// EveryfilmMeta is the cross-platform metadata resolved via every.film.
type EveryfilmMeta struct {
	UUID          string
	Type          string // "movie" or "tv"
	Title         string
	OriginalTitle string
	Year          string
	Rating        string
	TMDBID        string
	IMDbID        string
	DoubanID      string
}

// MovyStream is one quality variant returned by the Movy 4K upstream.
type MovyStream struct {
	Quality  string
	Height   int
	URL      string
	Provider string
	Headers  map[string]string
}

// MovyResult holds streams and subtitles resolved from Movy 4K providers.
type MovyResult struct {
	Provider string
	Streams  []MovyStream
	Subs     []SubtitleTrack
}

// ErrMovyNoMedia is returned by FetchMovy4K when the Movy upstream does not
// know the TMDB id at all (its /seed lookup answers 404).
var ErrMovyNoMedia = errors.New("tvbox: 4K 海外源没有这部影片")

// ErrEveryfilmNotFound means every.film has no confident match for the title.
var ErrEveryfilmNotFound = errors.New("tvbox: every.film 没有匹配的影片")

// everyfilmBase is the every.film origin; tests point it at httptest servers.
var everyfilmBase = "https://every.film"

const (
	everyfilmHitTTL  = 6 * time.Hour
	everyfilmMissTTL = 10 * time.Minute
	everyfilmMaxKeys = 256
)

type everyfilmEntry struct {
	meta    *EveryfilmMeta
	expires time.Time
}

var everyfilmCache = struct {
	sync.Mutex
	m map[string]everyfilmEntry
}{m: map[string]everyfilmEntry{}}

type everyfilmHit struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	OriginalTitle string `json:"original_title"`
	DisplayTitle  string `json:"display_title"`
	ReleaseDate   string `json:"original_release_date"`
	FusedRating   any    `json:"fused_rating"`
}

type everyfilmMedia struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	OriginalTitle string `json:"original_title"`
	ReleaseDate   string `json:"original_release_date"`
	Titles        []struct {
		Title    string `json:"title"`
		Language string `json:"language_code"`
		Country  string `json:"country_code"`
	} `json:"titles"`
	Mappings []struct {
		Platform    string `json:"source_platform"`
		ExternalID  string `json:"external_id"`
		RatingScore string `json:"rating_score"`
	} `json:"mappings"`
}

// LookupEveryfilm resolves cross-platform IDs (TMDB / IMDb / Douban), the
// Chinese title and a rating for title. Results are cached in memory.
func (c *Client) LookupEveryfilm(ctx context.Context, title, year string, isTV bool) (*EveryfilmMeta, error) {
	title = strings.TrimSpace(title)
	year = yearOf(strings.TrimSpace(year))
	if title == "" {
		return nil, ErrEveryfilmNotFound
	}
	key := fmt.Sprintf("%s|%s|%t", normTitle(title), year, isTV)
	now := time.Now()
	everyfilmCache.Lock()
	if e, ok := everyfilmCache.m[key]; ok && now.Before(e.expires) {
		everyfilmCache.Unlock()
		if e.meta == nil {
			return nil, ErrEveryfilmNotFound
		}
		m := *e.meta
		return &m, nil
	}
	everyfilmCache.Unlock()

	meta, err := c.everyfilmResolve(ctx, title, year, isTV)
	if err != nil && !errors.Is(err, ErrEveryfilmNotFound) {
		return nil, err // network trouble is not cached
	}
	ttl := everyfilmHitTTL
	if meta == nil {
		ttl = everyfilmMissTTL
	}
	everyfilmCache.Lock()
	if len(everyfilmCache.m) >= everyfilmMaxKeys {
		for k, e := range everyfilmCache.m {
			if now.After(e.expires) || len(everyfilmCache.m) >= everyfilmMaxKeys {
				delete(everyfilmCache.m, k)
			}
		}
	}
	everyfilmCache.m[key] = everyfilmEntry{meta: meta, expires: now.Add(ttl)}
	everyfilmCache.Unlock()
	if meta == nil {
		return nil, ErrEveryfilmNotFound
	}
	m := *meta
	return &m, nil
}

func (c *Client) everyfilmResolve(ctx context.Context, title, year string, isTV bool) (*EveryfilmMeta, error) {
	headers := map[string]string{"Accept": "application/json"}
	data, _, err := c.do(ctx, http.MethodGet, everyfilmBase+"/api/v1/search", url.Values{"q": {title}}, headers, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return nil, fmt.Errorf("every.film 搜索失败: %w", err)
	}
	var sr struct {
		Results struct {
			Media []everyfilmHit `json:"media"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &sr); err != nil {
		return nil, fmt.Errorf("every.film 搜索结果无法解析: %w", err)
	}
	best := pickEveryfilmHit(sr.Results.Media, title, year, isTV)
	if best == nil {
		return nil, ErrEveryfilmNotFound
	}
	data, _, err = c.do(ctx, http.MethodGet, everyfilmBase+"/api/v1/media/"+url.PathEscape(best.ID), nil, headers, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return nil, fmt.Errorf("every.film 详情失败: %w", err)
	}
	var md everyfilmMedia
	if err := json.Unmarshal(data, &md); err != nil {
		return nil, fmt.Errorf("every.film 详情无法解析: %w", err)
	}
	return everyfilmMetaOf(best, &md, title), nil
}

// pickEveryfilmHit scores search hits by normalized title, year and type,
// with the API's own ranking as the tie breaker. Chinese queries match on the
// server through aliases the search list does not show, so a hit without a
// title match is accepted when its year matches, or when no year was given
// and it is the top hit of the wanted type.
func pickEveryfilmHit(hits []everyfilmHit, title, year string, isTV bool) *everyfilmHit {
	want := "movie"
	if isTV {
		want = "tv"
	}
	q := normTitle(title)
	var best *everyfilmHit
	bestScore := 0.0
	firstOfType := true
	for i := range hits {
		h := &hits[i]
		if h.ID == "" {
			continue
		}
		titleHit := q != "" && (normTitle(h.DisplayTitle) == q || normTitle(h.OriginalTitle) == q)
		hy := yearOf(h.ReleaseDate)
		yearHit := year != "" && hy == year
		typeHit := h.Type == want
		accept := titleHit || yearHit || (year == "" && typeHit && firstOfType)
		if typeHit {
			firstOfType = false
		}
		if !accept {
			continue
		}
		score := 1.0 - float64(i)*0.05
		if titleHit {
			score += 6
		}
		switch {
		case yearHit:
			score += 4
		case year != "" && hy != "" && absInt(atoiSafe(hy)-atoiSafe(year)) == 1:
			score++
		case year != "" && hy != "":
			score -= 3
		}
		if typeHit {
			score += 3
		} else {
			score -= 3
		}
		if best == nil || score > bestScore {
			best, bestScore = h, score
		}
	}
	if best == nil || bestScore <= 0 {
		return nil
	}
	return best
}

func everyfilmMetaOf(hit *everyfilmHit, md *everyfilmMedia, query string) *EveryfilmMeta {
	m := &EveryfilmMeta{
		UUID:          firstNonEmpty(md.ID, hit.ID),
		Type:          firstNonEmpty(md.Type, hit.Type),
		OriginalTitle: firstNonEmpty(md.OriginalTitle, hit.OriginalTitle),
		Year:          yearOf(firstNonEmpty(md.ReleaseDate, hit.ReleaseDate)),
	}
	var tmdbRating, doubanRating string
	for _, mp := range md.Mappings {
		id := strings.TrimSpace(mp.ExternalID)
		switch strings.ToLower(mp.Platform) {
		case "tmdb":
			m.TMDBID, tmdbRating = firstNonEmpty(m.TMDBID, id), mp.RatingScore
		case "imdb":
			m.IMDbID = firstNonEmpty(m.IMDbID, id)
		case "douban":
			m.DoubanID, doubanRating = firstNonEmpty(m.DoubanID, id), mp.RatingScore
		}
	}
	m.Rating = firstNonEmpty(oneDecimal(doubanRating), oneDecimal(tmdbRating), oneDecimal(fmt.Sprint(hit.FusedRating)))

	// Chinese title: the query itself when it is one of the aliases, then
	// zh translations, then mainland, Singapore, Taiwan and Hong Kong aliases.
	q := normTitle(query)
	bestRank := 99
	for _, t := range md.Titles {
		name := strings.TrimSpace(t.Title)
		if name == "" || !hasHan(name) {
			continue
		}
		lang, cc := strings.ToLower(t.Language), strings.ToUpper(t.Country)
		rank := 50
		switch {
		case normTitle(name) == q:
			rank = 0
		case strings.HasPrefix(lang, "zh") && (cc == "CN" || strings.Contains(lang, "hans") || strings.HasSuffix(lang, "-cn")):
			rank = 1
		case cc == "CN":
			rank = 2
		case cc == "SG":
			rank = 3
		case strings.HasPrefix(lang, "zh") && cc == "":
			rank = 4
		case cc == "TW":
			rank = 5
		case cc == "HK":
			rank = 6
		}
		if rank < bestRank {
			bestRank, m.Title = rank, name
		}
	}
	if m.Title == "" {
		m.Title = firstNonEmpty(hit.DisplayTitle, m.OriginalTitle)
	}
	return m
}

// ---------------------------------------------------------------- Movy 4K
//
// The Movy upstream at api.wecollege.net serves one encrypted /sources
// document per node (miami, boise, …): first /seed?mediaId=<tmdb id> hands
// out a short-lived cipher seed, then the node's /sources answers an enc=2
// mvm1 ciphertext. Protocol ported from CineFlow's electron/movy-upstream.cjs.

// movyUpstreamBase is the stream API origin; tests point it at httptest
// servers.
var movyUpstreamBase = "https://api.wecollege.net"

const (
	movyUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	movyReferer = "https://www.movy.sx/"
	movyOrigin  = "https://www.movy.sx"

	movySeedTimeout    = 4200 * time.Millisecond
	movySourcesTimeout = 6500 * time.Millisecond
	movySeedGrace      = 5 * time.Second
	movyDefaultSeedTTL = 30 * time.Second
	movyResultTTL      = 5 * time.Minute
	movyResultMaxKeys  = 64

	movyWaveSize      = 4
	movyWaveWorkers   = 2
	movyLaunchJitter  = 320 * time.Millisecond
	movyLaunchJitter2 = 160 * time.Millisecond
)

// movyNodes are the upstream nodes in provider priority order; the first two
// are the ones that may carry 2160p. English-audio nodes come first, the
// dubbed ones are never useful here.
var movyNodes = []string{"miami", "boise", "nashville", "chicago", "vegas", "reno", "oakland", "seattle"}

// movyLaunchStagger is the jittered pause before each node launch after the
// first, mirroring the reference's 320–480 ms; tests shrink it.
var movyLaunchStagger = func(i int) time.Duration {
	return movyLaunchJitter + time.Duration(rand.Int63n(int64(movyLaunchJitter2)))
}

func movyHeaders() map[string]string {
	return map[string]string{
		"User-Agent": movyUA,
		"Accept":     "*/*",
		"Referer":    movyReferer,
		"Origin":     movyOrigin,
	}
}

type movySeedEntry struct {
	seed    string
	expires time.Time
}

var movySeeds = struct {
	sync.Mutex
	m        map[string]movySeedEntry
	inflight map[string]*movySeedFlight
}{m: map[string]movySeedEntry{}, inflight: map[string]*movySeedFlight{}}

// movySeedFlight dedups concurrent seed fetches for one key, mirroring the
// reference's seedFlights: the first caller fetches, the rest join and share
// the outcome. Unlike the cache, an inflight lookup never expires while it
// runs — a 401 invalidation mid-flight still hands the in-flight seed to its
// followers, which the upstream accepts for the seed's TTL.
type movySeedFlight struct {
	done  bool
	seed  string
	err   error
	ready *sync.Cond
}

func newMovySeedFlight(mu *sync.Mutex) *movySeedFlight {
	return &movySeedFlight{ready: sync.NewCond(mu)}
}

var movyResults = struct {
	sync.Mutex
	m map[string]movyResultEntry
}{m: map[string]movyResultEntry{}}

type movyResultEntry struct {
	res     *MovyResult
	savedAt time.Time
}

// movyNodeError carries what kind of failure a node gave so the orchestration
// can decide whether the film is missing everywhere or the network is down.
type movyNodeError struct {
	node   string
	status int  // HTTP status when the upstream answered, 0 on network failure
	seed   bool // the failure was the seed lookup, not the sources lookup
	text   string
}

func (e *movyNodeError) Error() string {
	return fmt.Sprintf("%s: %s", e.node, e.text)
}

// movyQuery builds the sources query. The reference passes the title already
// encodeURIComponent-encoded into URLSearchParams, so it is percent-encoded
// twice on the wire; the upstream expects exactly that.
func movyQuery(in movyInput) url.Values {
	q := url.Values{}
	q.Set("title", movyEncodeURIComponent(in.title))
	mediaType := "movie"
	if in.isTV {
		mediaType = "tv"
	}
	q.Set("mediaType", mediaType)
	if y := atoiSafe(yearOf(in.year)); y != 0 {
		q.Set("year", strconv.Itoa(y))
	}
	q.Set("totalSeasons", "0")
	if in.isTV {
		q.Set("totalSeasons", "1")
	}
	q.Set("episodeId", strconv.Itoa(max(1, in.episode)))
	q.Set("seasonId", strconv.Itoa(max(1, in.season)))
	q.Set("tmdbId", strconv.Itoa(in.tmdbID))
	if in.imdbID != "" {
		q.Set("imdbId", in.imdbID)
	}
	return q
}

// movyEncodeURIComponent is JavaScript's encodeURIComponent: letters, digits
// and -_.!~*'() stay literal, everything else percent-encodes as UTF-8. Go
// strings carry no unpaired surrogates, which the JS function would reject.
func movyEncodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// movyGet performs one upstream GET with the reference's retry shape: two
// attempts for 429/5xx/network failures with a jittered backoff, no retry on
// 401/404, and the shorter timeout on /seed.
func (c *Client) movyGet(ctx context.Context, rawURL string, params url.Values, isSeed bool) ([]byte, error) {
	timeout := movySourcesTimeout
	if isSeed {
		timeout = movySeedTimeout
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			delay := 380*time.Millisecond + time.Duration(rand.Int63n(220))*time.Millisecond
			if !sleepCtx(ctx, delay) {
				return nil, ctx.Err()
			}
		}
		actx, cancel := context.WithTimeout(ctx, timeout)
		data, _, err := c.do(actx, http.MethodGet, rawURL, params, movyHeaders(), movyUA, maxAPIBytes)
		cancel()
		if err == nil {
			return data, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var se *statusError
		if errors.As(err, &se) {
			if se.Code == http.StatusUnauthorized || se.Code == http.StatusNotFound {
				return nil, se
			}
			if se.Code != http.StatusTooManyRequests && (se.Code < 500 || se.Code >= 600) {
				return nil, se
			}
		}
		// network failure or retriable status: loop for the second attempt
	}
	return nil, lastErr
}

// sleepCtx waits for d or the context's cancellation, reporting whether the
// full delay elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// movySeed returns the cipher seed for the media id on the upstream origin,
// cached per origin+id for the TTL the server sends, minus the reference's
// 5 s grace. Concurrent lookups for one key share the first fetch.
func (c *Client) movySeed(ctx context.Context, base string, mediaID int) (string, error) {
	key := base + "|" + strconv.Itoa(mediaID)
	now := time.Now()
	movySeeds.Lock()
	if e, ok := movySeeds.m[key]; ok && e.expires.Add(-movySeedGrace).After(now) {
		movySeeds.Unlock()
		return e.seed, nil
	}
	if f, ok := movySeeds.inflight[key]; ok {
		for !f.done {
			f.ready.Wait()
		}
		seed, err := f.seed, f.err
		movySeeds.Unlock()
		return seed, err
	}
	flight := newMovySeedFlight(&movySeeds.Mutex)
	movySeeds.inflight[key] = flight
	movySeeds.Unlock()

	seed, err := c.movySeedFetch(ctx, base, key, mediaID)

	movySeeds.Lock()
	flight.seed, flight.err, flight.done = seed, err, true
	delete(movySeeds.inflight, key)
	flight.ready.Broadcast()
	movySeeds.Unlock()
	return seed, err
}

// movySeedFetch is the one network round behind a seed lookup, shared through
// the inflight slot above. The fetch outlives its caller's cancellation —
// joiners of the inflight slot must never inherit a cancellation meant for a
// wave that already decided — and is still bounded by the per-attempt
// timeouts in movyGet, mirroring the reference whose seed fetch cannot abort.
func (c *Client) movySeedFetch(ctx context.Context, base, key string, mediaID int) (string, error) {
	data, err := c.movyGet(context.WithoutCancel(ctx), base+"/seed", url.Values{"mediaId": {strconv.Itoa(mediaID)}}, true)
	if err != nil {
		return "", err
	}
	var sr struct {
		Seed  string `json:"seed"`
		TTLMs int64  `json:"ttlMs"`
	}
	if err := json.Unmarshal(data, &sr); err != nil || sr.Seed == "" {
		return "", errors.New("tvbox: 4K 上游 seed 响应无法解析")
	}
	ttl := time.Duration(sr.TTLMs) * time.Millisecond
	if ttl <= 0 {
		ttl = movyDefaultSeedTTL
	}
	now := time.Now()
	movySeeds.Lock()
	if len(movySeeds.m) > 64 {
		for k, e := range movySeeds.m {
			if now.After(e.expires) {
				delete(movySeeds.m, k)
			}
		}
	}
	movySeeds.m[key] = movySeedEntry{seed: sr.Seed, expires: now.Add(ttl)}
	movySeeds.Unlock()
	return sr.Seed, nil
}

// movyDropSeed invalidates the cached seed the reference drops on a 401.
func movyDropSeed(base string, mediaID int) {
	movySeeds.Lock()
	delete(movySeeds.m, base+"|"+strconv.Itoa(mediaID))
	delete(movySeeds.inflight, base+"|"+strconv.Itoa(mediaID))
	movySeeds.Unlock()
}

// movyNodeFetch pulls and decrypts one node's sources document, once more
// after dropping the seed when the node answers 401, mirroring the reference.
func (c *Client) movyNodeFetch(ctx context.Context, node string, in movyInput) (*movyRawResult, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		seed, err := c.movySeed(ctx, in.base, in.tmdbID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, movyClassify(node, err, true)
		}
		q := movyQuery(in)
		q.Set("enc", "2")
		q.Set("seed", seed)
		data, err := c.movyGet(ctx, in.base+"/"+node+"/sources", q, false)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			cerr := movyClassify(node, err, false)
			var se *statusError
			if errors.As(err, &se) && se.Code == http.StatusUnauthorized && attempt == 0 {
				movyDropSeed(in.base, in.tmdbID)
				lastErr = cerr
				continue
			}
			return nil, cerr
		}
		plain, err := mvm1Decrypt(strings.TrimSpace(string(data)), seed, uint32(in.tmdbID))
		if err != nil {
			return nil, &movyNodeError{node: node, text: "解密失败"}
		}
		var raw movyRawResult
		if err := json.Unmarshal(plain, &raw); err != nil {
			return nil, &movyNodeError{node: node, text: "响应无法解析"}
		}
		return &raw, nil
	}
	return nil, lastErr
}

// movyClassify wraps a transport error with the failure shape the
// orchestration decisions need.
func movyClassify(node string, err error, seed bool) error {
	ne := &movyNodeError{node: node, seed: seed}
	var se *statusError
	if errors.As(err, &se) {
		ne.status = se.Code
		switch se.Code {
		case http.StatusNotFound:
			ne.text = "没有这部影片"
		case http.StatusUnauthorized:
			ne.text = "鉴权失败"
		case http.StatusTooManyRequests:
			ne.text = "上游限流"
		default:
			ne.text = fmt.Sprintf("HTTP %d", se.Code)
		}
		return ne
	}
	if isTimeoutErr(err) {
		ne.text = "请求超时"
	} else {
		ne.text = "连接失败"
	}
	return ne
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne interface{ Timeout() bool }
	return errors.As(err, &ne) && ne.Timeout()
}

// movyRawResult is the decrypted upstream document. Only url and quality
// are contracted for sources; the upstream marks some dubbed nodes through
// quality names, which the reference filters client-side.
type movyRawResult struct {
	Sources []struct {
		URL     string `json:"url"`
		Quality string `json:"quality"`
	} `json:"sources"`
	Subtitles []struct {
		URL      string `json:"url"`
		Lang     string `json:"lang"`
		Language string `json:"language"`
		Label    string `json:"label"`
		Name     string `json:"name"`
	} `json:"subtitles"`
}

var (
	movyQualityNumRe = regexp.MustCompile(`(\d{3,4})\s*p?`)
	movyQuality4KRe  = regexp.MustCompile(`\b(4k|uhd|2160p?)\b`)
)

// movyQualityMeta normalizes the upstream's quality labels: 4k/uhd/2160p
// collapse to 2160p, plain numbers gain a p, and empty stays empty so the UI
// can fall back. Mirrors the reference's qualityMeta.
func movyQualityMeta(raw string) (label string, height int) {
	text := strings.TrimSpace(raw)
	lower := strings.ToLower(text)
	if lower == "4k" || movyQuality4KRe.MatchString(lower) {
		height = 2160
	} else if hit := movyQualityNumRe.FindStringSubmatch(lower); hit != nil {
		height = atoiSafe(hit[1])
	}
	if height >= 2160 {
		return "2160p", height
	}
	if height > 0 {
		return strconv.Itoa(height) + "p", height
	}
	return text, 0
}

// movyStreams normalizes, dedups and sorts the node's sources best first,
// exactly the reference's normalizeSources: http(s) only, first URL wins,
// stable by descending height.
func movyStreams(raw *movyRawResult, provider string) []MovyStream {
	headers := movyHeaders()
	seen := map[string]bool{}
	var out []MovyStream
	for _, item := range raw.Sources {
		u := strings.TrimSpace(item.URL)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") || seen[u] {
			continue
		}
		seen[u] = true
		label, height := movyQualityMeta(item.Quality)
		out = append(out, MovyStream{Quality: label, Height: height, URL: u, Provider: provider, Headers: headers})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Height > out[j].Height })
	return out
}

// movySubtitles maps the upstream's subtitle entries; a track needs a URL,
// and the Chinese-friendly picking happens in the player.
func movySubtitles(raw *movyRawResult) []SubtitleTrack {
	var out []SubtitleTrack
	for _, item := range raw.Subtitles {
		u := strings.TrimSpace(item.URL)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		out = append(out, SubtitleTrack{
			URL:    u,
			Name:   firstNonEmpty(item.Label, item.Name),
			Lang:   firstNonEmpty(item.Language, item.Lang),
			Format: movySubtitleFormat(u),
		})
		if len(out) >= 40 {
			break
		}
	}
	return out
}

func movySubtitleFormat(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if i := strings.LastIndexByte(u, '.'); i >= 0 {
		ext := strings.ToLower(u[i+1:])
		switch ext {
		case "vtt", "srt", "ass", "ssa":
			return ext
		}
	}
	return ""
}

type movyInput struct {
	base            string // upstream origin snapshot, so a test swap never races a fetch in flight
	tmdbID          int
	imdbID          string
	title, year     string
	isTV            bool
	season, episode int
}

// movyWave runs one wave of up to movyWaveSize nodes with two workers and a
// jittered launch cadence, mirroring the reference's warm(). It resolves as
// soon as the first node in wave order can be decided: a hit wins, all
// preceding failures are already in. Failure kinds are aggregated for the
// caller's fallback decision.
type movyWaveOutcome struct {
	raw      *movyRawResult
	node     string
	hit      bool
	errs     []*movyNodeError
	seedGone bool // a seed lookup 404'd: the id is unknown to the whole upstream
}

func (c *Client) movyWave(ctx context.Context, nodes []string, in movyInput) movyWaveOutcome {
	type slot struct {
		raw  *movyRawResult
		err  *movyNodeError
		done bool
	}
	slots := make([]slot, len(nodes))
	var mu sync.Mutex
	var cond = sync.NewCond(&mu)

	// Once the scan decides, the workers still fetching the other nodes are
	// wasted traffic: cancel them. The child context also carries the
	// parent's deadline into every fetch.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The scan parks on cond.Wait; a dying context must wake it even when no
	// worker ever finishes another node.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			mu.Lock()
			cond.Broadcast()
			mu.Unlock()
		case <-stop:
		}
	}()

	launch := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < movyWaveWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			first := true
			for idx := range launch {
				if !first {
					if !sleepCtx(ctx, movyLaunchStagger(idx)) {
						return
					}
				}
				first = false
				if ctx.Err() != nil {
					return
				}
				raw, err := c.movyNodeFetch(ctx, nodes[idx], in)
				mu.Lock()
				slots[idx].done = true
				if err == nil && raw != nil && len(raw.Sources) > 0 {
					slots[idx].raw = raw
				} else {
					var ne *movyNodeError
					if errors.As(err, &ne) {
						slots[idx].err = ne
					} else if err != nil {
						slots[idx].err = &movyNodeError{node: nodes[idx], text: err.Error()}
					} else {
						slots[idx].err = &movyNodeError{node: nodes[idx], status: http.StatusNotFound, text: "没有这部影片"}
					}
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	go func() {
		defer close(launch)
		for i := range nodes {
			select {
			case launch <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	// The decision scan: walk wave order; a hit decides immediately, a pending
	// slot blocks, failures pass through. Wait whenever the scan stalls.
	mu.Lock()
	var out movyWaveOutcome
scan:
	for {
		out = movyWaveOutcome{}
		blocked := false
		decided := false
		for i := range slots {
			s := &slots[i]
			if s.raw != nil {
				out.hit, out.raw, out.node = true, s.raw, nodes[i]
				decided = true
				break
			}
			if !s.done {
				blocked = true
				break
			}
			if s.err != nil {
				out.errs = append(out.errs, s.err)
				if s.err.seed && s.err.status == http.StatusNotFound {
					out.seedGone = true
				}
			}
		}
		if decided || !blocked {
			break scan
		}
		if ctx.Err() != nil {
			break scan
		}
		cond.Wait()
	}
	mu.Unlock()

	// No fetch outlives the wave: a torn-down base URL or stagger function in
	// tests can never race a worker still finishing a node.
	cancel()
	wg.Wait()
	return out
}

// FetchMovy4K resolves the episode on the Movy 4K overseas upstream: seeds
// the mvm1 cipher, tries the nodes in priority order two waves deep — or the
// single node a nonempty provider pins — and returns its streams sorted
// 2160p > 1080p > 720p with the headers playback needs. Results cache for
// five minutes per episode and node. The TMDB id is mandatory: the upstream
// keys everything on it.
func (c *Client) FetchMovy4K(ctx context.Context, tmdbID int, imdbID, title, year string, isTV bool, provider string, season, episode int) (*MovyResult, error) {
	if tmdbID <= 0 {
		return nil, errors.New("tvbox: 没有 TMDB ID，无法匹配 4K 海外源")
	}
	mediaType := "movie"
	if isTV {
		mediaType = "tv"
	}
	key := fmt.Sprintf("movy|%s|%d|%s|%d|%d", mediaType, tmdbID, movyNodeKey(provider), max(1, season), max(1, episode))
	now := time.Now()
	movyResults.Lock()
	if e, ok := movyResults.m[key]; ok && now.Sub(e.savedAt) < movyResultTTL {
		movyResults.Unlock()
		return e.res, nil
	}
	movyResults.Unlock()

	in := movyInput{base: movyUpstreamBase, tmdbID: tmdbID, imdbID: imdbID, title: title, year: year, isTV: isTV, season: season, episode: episode}

	var out movyWaveOutcome
	if node := movyNodeKey(provider); node != "" {
		// A pinned node is tried alone, exactly the reference's manual server
		// pick: no silent fallback to a node the user did not choose.
		raw, err := c.movyNodeFetch(ctx, node, in)
		switch {
		case err == nil && raw != nil && len(raw.Sources) > 0:
			out.hit, out.raw, out.node = true, raw, node
		default:
			var ne *movyNodeError
			if !errors.As(err, &ne) {
				if err != nil {
					ne = &movyNodeError{node: node, text: err.Error()}
				} else {
					ne = &movyNodeError{node: node, status: http.StatusNotFound, text: "没有这部影片"}
				}
			}
			out.errs = []*movyNodeError{ne}
			out.seedGone = ne.seed && ne.status == http.StatusNotFound
		}
	} else {
		for wave := 0; wave*movyWaveSize < len(movyNodes); wave++ {
			lo := wave * movyWaveSize
			hi := min(lo+movyWaveSize, len(movyNodes))
			out = c.movyWave(ctx, movyNodes[lo:hi], in)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if out.hit || out.seedGone {
				break
			}
		}
	}

	if out.seedGone {
		return nil, ErrMovyNoMedia
	}
	if !out.hit {
		return nil, movyWaveError(out.errs)
	}
	win := movyProviderName(out.node)
	res := &MovyResult{
		Provider: win,
		Streams:  movyStreams(out.raw, win),
		Subs:     movySubtitles(out.raw),
	}
	if len(res.Streams) == 0 {
		return nil, fmt.Errorf("tvbox: 4K 海外源 %s 没有可用播放地址", win)
	}

	movyResults.Lock()
	if len(movyResults.m) >= movyResultMaxKeys {
		var oldest string
		var oldestAt time.Time
		for k, e := range movyResults.m {
			if now.Sub(e.savedAt) >= movyResultTTL {
				delete(movyResults.m, k)
				continue
			}
			if oldest == "" || e.savedAt.Before(oldestAt) {
				oldest, oldestAt = k, e.savedAt
			}
		}
		if len(movyResults.m) >= movyResultMaxKeys && oldest != "" {
			delete(movyResults.m, oldest)
		}
	}
	movyResults.m[key] = movyResultEntry{res: res, savedAt: now}
	movyResults.Unlock()
	return res, nil
}

// movyWaveError picks the most useful failure sentence: an upstream-wide
// limit or outage first, then the first node's reason.
func movyWaveError(errs []*movyNodeError) error {
	if len(errs) == 0 {
		return errors.New("tvbox: 4K 海外源连接失败")
	}
	all404, any429, anyTimeout := true, false, false
	for _, e := range errs {
		if e.status != http.StatusNotFound {
			all404 = false
		}
		if e.status == http.StatusTooManyRequests {
			any429 = true
		}
		if e.status == 0 {
			anyTimeout = true
		}
	}
	switch {
	case any429:
		return errors.New("tvbox: 4K 海外源上游限流，请稍后再试")
	case all404:
		if len(errs) == 1 {
			return fmt.Errorf("tvbox: 4K 海外源 %s 没有这部影片", movyProviderName(errs[0].node))
		}
		return fmt.Errorf("tvbox: 4K 海外源各节点都没有这部影片（最后尝试 %s）", movyProviderName(errs[len(errs)-1].node))
	case anyTimeout:
		return fmt.Errorf("tvbox: 4K 海外源连接失败（%s）", errs[0].text)
	default:
		return fmt.Errorf("tvbox: 4K 海外源获取失败（%s）", errs[0].Error())
	}
}

func movyProviderName(node string) string {
	if node == "" {
		return ""
	}
	return strings.ToUpper(node[:1]) + node[1:]
}

// movyNodeKey normalizes a user-facing provider name ("Miami", "miami",
// "auto") to the lowercase node key, or "" when none was pinned.
func movyNodeKey(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "", "auto", "自动":
		return ""
	}
	for _, node := range movyNodes {
		if node == p {
			return node
		}
	}
	return ""
}

// MovyProviders are the English-audio upstream nodes in priority order, for
// the server's manual picker; Miami and Boise are the ones that may carry
// 2160p. The upstream also runs German, French, Hindi and Spanish dub nodes,
// useless for this client and therefore not offered.
func MovyProviders() []string {
	out := make([]string, len(movyNodes))
	for i, node := range movyNodes {
		out[i] = movyProviderName(node)
	}
	return out
}

var tmdbV3KeyRe = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// TestTMDBKey checks whether key is a valid TMDB v3 API Key or v4 Read Access
// Token by fetching /configuration, and names the kind that worked.
func (c *Client) TestTMDBKey(ctx context.Context, key string) (string, error) {
	key = strings.TrimSpace(key)
	var kind string
	switch {
	case key == "":
		return "", errors.New("请先填写 TMDB 凭证")
	case strings.HasPrefix(key, "eyJ") && strings.Count(key, ".") == 2:
		kind = "v4 Read Access Token"
	case tmdbV3KeyRe.MatchString(key):
		kind = "v3 API Key"
	default:
		return "", errors.New("无法识别的 TMDB 凭证：应为 32 位 v3 API Key 或以 eyJ 开头的 v4 Read Access Token")
	}
	var out struct {
		Images json.RawMessage `json:"images"`
	}
	if err := c.tmdbGet(ctx, key, "/configuration", url.Values{}, &out); err != nil {
		var se *statusError
		if errors.As(err, &se) && se.Code == http.StatusUnauthorized {
			return "", fmt.Errorf("TMDB 拒绝了这个 %s（HTTP 401），请检查是否复制完整或已失效", kind)
		}
		return "", fmt.Errorf("TMDB 连接失败: %w", err)
	}
	if len(out.Images) == 0 {
		return "", errors.New("TMDB 返回内容异常，未包含 configuration 信息")
	}
	return kind, nil
}

// normTitle lowercases title and keeps only letters and digits.
func normTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func oneDecimal(s string) string {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f <= 0 {
		return ""
	}
	return strconv.FormatFloat(f, 'f', 1, 64)
}

func atoiSafe(s string) int { n, _ := strconv.Atoi(s); return n }

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

var _ ExtraCineService = (*Client)(nil)
