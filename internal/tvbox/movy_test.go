package tvbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A Chinese query matches on every.film through aliases the search list does
// not show, so the year decides between same-named hits.
func TestLookupEveryfilmPicksYearAndResolvesIDs(t *testing.T) {
	resetEveryfilmCache(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/search":
			if r.URL.Query().Get("q") != "搏击俱乐部" {
				t.Errorf("q = %q", r.URL.Query().Get("q"))
			}
			w.Write([]byte(`{"results":{"media":[
				{"id":"tv1","type":"tv","original_title":"Nature's Fight Club","display_title":"Nature's Fight Club","original_release_date":"1999-01-01"},
				{"id":"m2023","type":"movie","original_title":"Fight Club","display_title":"Fight Club","original_release_date":"2023-05-01"},
				{"id":"m1999","type":"movie","original_title":"Fight Club","display_title":"Fight Club","original_release_date":"1999-10-15","fused_rating":"8.85"}]}}`))
		case "/api/v1/media/m1999":
			w.Write([]byte(`{"id":"m1999","type":"movie","original_title":"Fight Club","original_release_date":"1999-10-15",
				"titles":[{"title":"鬥陣俱樂部","country_code":"TW"},{"title":"Fight Club","language_code":"en"},{"title":"搏击会","country_code":"CN"}],
				"mappings":[{"source_platform":"tmdb","external_id":"550","rating_score":"8.44"},
					{"source_platform":"douban","external_id":"1292000","rating_score":"9.00"},
					{"source_platform":"imdb","external_id":"tt0137523"}]}`))
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setBase(t, &everyfilmBase, srv.URL)
	c := New(Config{})

	m, err := c.LookupEveryfilm(context.Background(), "搏击俱乐部", "1999", false)
	if err != nil {
		t.Fatal(err)
	}
	want := EveryfilmMeta{UUID: "m1999", Type: "movie", Title: "搏击会", OriginalTitle: "Fight Club", Year: "1999",
		Rating: "9.0", TMDBID: "550", IMDbID: "tt0137523", DoubanID: "1292000"}
	if *m != want {
		t.Fatalf("meta = %+v\nwant  %+v", *m, want)
	}
	if _, err := c.LookupEveryfilm(context.Background(), " 搏击俱乐部 ", "1999", false); err != nil || calls.Load() != 2 {
		t.Fatalf("second lookup: err=%v calls=%d, want served from cache", err, calls.Load())
	}
	if _, err := c.LookupEveryfilm(context.Background(), "搏击俱乐部", "1985", false); !errors.Is(err, ErrEveryfilmNotFound) {
		t.Fatalf("wrong year: err = %v, want not found", err)
	}
}

func TestTestTMDBKey(t *testing.T) {
	t.Parallel()
	const v3 = "0123456789abcdef0123456789abcdef"
	const v4 = "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJ4In0.sig"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/configuration" {
			http.NotFound(w, r)
			return
		}
		ok := r.Header.Get("Authorization") == "Bearer "+v4 || r.URL.Query().Get("api_key") == v3
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"status_code":7,"status_message":"Invalid API key"}`))
			return
		}
		w.Write([]byte(`{"images":{"base_url":"http://image.tmdb.org/t/p/"},"change_keys":[]}`))
	}))
	defer srv.Close()
	c := New(Config{})
	c.tmdbBase = srv.URL

	for _, tc := range []struct{ key, kind, errHas string }{
		{v4, "v4 Read Access Token", ""},
		{" " + v3 + "\n", "v3 API Key", ""},
		{"ffffffffffffffffffffffffffffffff", "", "HTTP 401"},
		{"not-a-key", "", "无法识别"},
		{"", "", "请先填写"},
	} {
		kind, err := c.TestTMDBKey(context.Background(), tc.key)
		if kind != tc.kind || (tc.errHas == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.errHas)) {
			t.Errorf("TestTMDBKey(%q) = %q, %v; want %q, error containing %q", tc.key, kind, err, tc.kind, tc.errHas)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("requests = %d, want 3 (malformed keys are rejected locally)", hits.Load())
	}
}

// --- mvm1 cipher ---

// The vectors are generated with the verbatim reference implementation from
// CineFlow's electron/movy-upstream.cjs (see mvm1.go's doc comment), so a
// byte-level drift in the Go port fails here.
func TestMvm1DecryptsReferenceVectors(t *testing.T) {
	t.Parallel()
	vectors := []struct {
		seed       string
		mediaID    int
		plaintext  string
		ciphertext string
	}{
		{seed: "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90", mediaID: 550, plaintext: "{\"sources\":[{\"url\":\"https://cdn.example.com/2160p.m3u8\",\"quality\":\"2160p\"},{\"url\":\"https://cdn.example.com/1080p.m3u8\",\"quality\":\"1080p\"}],\"subtitles\":[{\"url\":\"https://subs.example.com/zh.vtt\",\"lang\":\"zho\"}]}", ciphertext: "2VOTzcTnAAvGdGJ-Gx71hjnMB6Hn_D8xokyjx3XRNIq2ObozA32dykCgIF6E7qfMMryluEIjQjXZC8ky4ad7_JEDRroWUEM6xwdk3TN8PghangsjamSWrle1JaXunCn5eCyGjpjLx-kzT9o57szWCKyG_hbU09imePaFg8KMtcz6yJHVAfoq6p2Kpx9uq6-2H6-yDkgPOQsU4rQf05yJsitob4NZ-t0VEJc9JPkFOtMZzV0gD3BZrYUGecE4IFC9qBW1HMtxOIV9jMB-Jf9GGRPdS0Q"},
		{seed: "seed-short", mediaID: 1396, plaintext: "{\"sources\":[],\"subtitles\":[]}", ciphertext: "ere2bn5AepTPGPpVWLOEqm6nJLWE3F-_C4_HElByPebk"},
		{seed: "0xdeadbeef", mediaID: 1, plaintext: "[]", ciphertext: "IlUodN9R"},
		{seed: "A", mediaID: 999999, plaintext: "x", ciphertext: "EcXviHc"},
		{seed: "你好种子abc123", mediaID: 42, plaintext: "{\"sources\":[{\"url\":\"https://x/1.m3u8\",\"quality\":\"auto\"}]}", ciphertext: "a6v9E4YpUlXtNd-QuQOFE9g10BfiCH8y3KnffL5E4lC2u6S-S4z2tJiPTdtV0V9BiLfDaXbOohVVCQdlgw"},
		{seed: "deadbeefdeadbeef", mediaID: 0, plaintext: "é汉🎬{\"a\":1}", ciphertext: "93VbMWHvAbE5SGDv7Ag31Xqx_jo"},
		{seed: "edge", mediaID: 7, plaintext: "", ciphertext: "PjMVng"},
	}
	for i, v := range vectors {
		got, err := mvm1Decrypt(v.ciphertext, v.seed, uint32(v.mediaID))
		if err != nil {
			t.Fatalf("vector %d: %v", i, err)
		}
		if string(got) != v.plaintext {
			t.Fatalf("vector %d: plaintext = %q, want %q", i, got, v.plaintext)
		}
		// the encrypt direction shares the keystream; re-encoding must be stable
		if re := mvm1Encrypt(got, v.seed, uint32(v.mediaID)); re != v.ciphertext {
			t.Fatalf("vector %d: re-encrypt = %q, want %q", i, re, v.ciphertext)
		}
	}
}

func TestMvm1RejectsWrongSeedAndTampering(t *testing.T) {
	t.Parallel()
	plain := []byte(`{"sources":[{"url":"https://x/1.m3u8"}]}`)
	ct := mvm1Encrypt(plain, "right-seed", 550)
	if _, err := mvm1Decrypt(ct, "wrong-seed", 550); err == nil {
		t.Fatal("wrong seed decrypted without error")
	}
	if _, err := mvm1Decrypt(ct, "right-seed", 551); err == nil {
		t.Fatal("wrong media id decrypted without error")
	}
	raw, err := mvm1DecodeBase64(ct)
	if err != nil {
		t.Fatal(err)
	}
	raw[2] ^= 0xff // inside the magic: mvm1's only tamper detection is the prefix
	if _, err := mvm1Decrypt(base64.RawURLEncoding.EncodeToString(raw), "right-seed", 550); err == nil {
		t.Fatal("tampered payload decrypted without error")
	}
	if _, err := mvm1Decrypt("!!!not-base64!!!", "right-seed", 550); err == nil {
		t.Fatal("garbage input decrypted without error")
	}
	// padded and standard-alphabet forms are normalized like the reference's
	// replace+padEnd+atob
	if got, err := mvm1Decrypt(ct+"=", "right-seed", 550); err != nil || string(got) != string(plain) {
		t.Fatalf("padded input: got %q err %v", got, err)
	}
	// empty plaintext round-trips (exactly the magic)
	if got, err := mvm1Decrypt(mvm1Encrypt(nil, "edge", 7), "edge", 7); err != nil || len(got) != 0 {
		t.Fatalf("empty plaintext: got %q err %v", got, err)
	}
}

func TestMovyQualityMeta(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw, label string
		height     int
	}{
		{"2160p", "2160p", 2160},
		{"4K", "2160p", 2160},
		{"UHD", "2160p", 2160},
		{"2160", "2160p", 2160},
		{"1080p", "1080p", 1080},
		{"1080", "1080p", 1080},
		{"720P", "720p", 720},
		{"480", "480p", 480},
		{"Auto", "Auto", 0},
		{"English", "English", 0},
		{"", "", 0},
	} {
		label, height := movyQualityMeta(tc.raw)
		if label != tc.label || height != tc.height {
			t.Errorf("movyQualityMeta(%q) = %q,%d; want %q,%d", tc.raw, label, height, tc.label, tc.height)
		}
	}
}

func TestMovyEncodeURIComponent(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Fight Club":      "Fight%20Club",
		"搏击俱乐部":           "%E6%90%8F%E5%87%BB%E4%BF%B1%E4%B9%90%E9%83%A8",
		"Amélie (2001)":   "Am%C3%A9lie%20(2001)",
		"a-b_c.d!e~f*g'h": "a-b_c.d!e~f*g'h",
	} {
		if got := movyEncodeURIComponent(in); got != want {
			t.Errorf("movyEncodeURIComponent(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- FetchMovy4K against a fake upstream ---

func resetMovyCaches(t *testing.T) {
	t.Helper()
	clear := func() {
		movySeeds.Lock()
		movySeeds.m = map[string]movySeedEntry{}
		movySeeds.Unlock()
		movyResults.Lock()
		movyResults.m = map[string]movyResultEntry{}
		movyResults.Unlock()
	}
	clear()
	t.Cleanup(clear)
	old := movyLaunchStagger
	movyLaunchStagger = func(int) time.Duration { return 0 }
	t.Cleanup(func() { movyLaunchStagger = old })
}

// movyFakeUpstream is a scriptable httptest upstream. nodes maps a node name
// to its scripted behavior; seeds rotates through the listed seeds.
func (up *movyFakeUpstream) hits(node string) int32 {
	up.mu.Lock()
	c, ok := up.nodeHits[node]
	up.mu.Unlock()
	if !ok {
		return 0
	}
	return c.Load()
}

func (up *movyFakeUpstream) setBehavior(node, behavior string) {
	up.mu.Lock()
	up.behavior[node] = behavior
	up.mu.Unlock()
}

type movyFakeUpstream struct {
	seedHits  atomic.Int32
	nodeHits  map[string]*atomic.Int32
	seeds     []string
	seedTTLMs int64
	seed404   bool
	// node behavior: "ok", "404", "401-once", "500", "badseed"
	behavior  map[string]string
	payload   string       // decrypted JSON served by ok nodes
	lastQuery atomic.Value // url.Values of the last sources request
	headerErr atomic.Value // first wrong-header description

	mu        sync.Mutex
	seedsSeen []string // seeds on miami's sources requests, in order
}

func newMovyFakeUpstream(t *testing.T, payload string) (*movyFakeUpstream, *httptest.Server) {
	t.Helper()
	up := &movyFakeUpstream{
		nodeHits:  map[string]*atomic.Int32{},
		seeds:     []string{"seed-one"},
		seedTTLMs: 30000,
		behavior:  map[string]string{},
		payload:   payload,
	}
	for _, node := range append([]string{}, movyNodes...) {
		up.nodeHits[node] = &atomic.Int32{}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != movyReferer || r.Header.Get("Origin") != movyOrigin ||
			r.Header.Get("User-Agent") != movyUA || r.Header.Get("Accept") != "*/*" {
			up.headerErr.Store(fmt.Sprintf("%s %s: referer=%q origin=%q ua=%q accept=%q",
				r.Method, r.URL.Path, r.Header.Get("Referer"), r.Header.Get("Origin"), r.Header.Get("User-Agent"), r.Header.Get("Accept")))
		}
		if r.URL.Path == "/seed" {
			up.seedHits.Add(1)
			if up.seed404 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			idx := int(up.seedHits.Load()) - 1
			if idx >= len(up.seeds) {
				idx = len(up.seeds) - 1
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"seed":%q,"ttlMs":%d}`, up.seeds[idx], up.seedTTLMs)
			return
		}
		var node string
		if strings.HasSuffix(r.URL.Path, "/sources") {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			if len(parts) == 2 {
				node = parts[0]
			}
		}
		if node == "" {
			http.NotFound(w, r)
			return
		}
		up.mu.Lock()
		hit, ok := up.nodeHits[node]
		if !ok {
			hit = &atomic.Int32{}
			up.nodeHits[node] = hit
		}
		behavior := up.behavior[node]
		up.mu.Unlock()
		// counters for known nodes are pre-created, so reading up.nodeHits in
		// tests never races the handler
		hit.Add(1)
		up.lastQuery.Store(r.URL.Query())
		if node == "miami" {
			up.mu.Lock()
			up.seedsSeen = append(up.seedsSeen, r.URL.Query().Get("seed"))
			up.mu.Unlock()
		}
		switch behavior {
		case "404":
			w.WriteHeader(http.StatusNotFound)
			return
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
			return
		case "401-once":
			if hit.Load() == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		case "badseed":
			// encrypt with the wrong seed so decryption must fail
			q := r.URL.Query()
			w.Write([]byte(mvm1Encrypt([]byte(up.payload), "wrong-"+q.Get("seed"), uint32(atoiSafe(q.Get("tmdbId"))))))
			return
		}
		q := r.URL.Query()
		if q.Get("enc") != "2" || q.Get("seed") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Write([]byte(mvm1Encrypt([]byte(up.payload), q.Get("seed"), uint32(atoiSafe(q.Get("tmdbId"))))))
	}))
	t.Cleanup(srv.Close)
	return up, srv
}

const movyHappyPayload = `{"sources":[
	{"url":"https://cdn.example.com/fc-1080.m3u8","quality":"1080p"},
	{"url":"https://cdn.example.com/fc-2160.m3u8","quality":"4K"},
	{"url":"https://cdn.example.com/fc-720.m3u8","quality":"720"},
	{"url":"https://cdn.example.com/fc-1080.m3u8","quality":"1080p"},
	{"url":"ftp://cdn.example.com/bad.m3u8","quality":"1080p"},
	{"url":"https://cdn.example.com/fc-auto.m3u8","quality":"auto"}
],"subtitles":[
	{"url":"https://subs.example.com/zh.vtt","lang":"zho"},
	{"url":"https://subs.example.com/en.srt?dl=1","language":"eng","label":"English"},
	{"url":"not-a-url","lang":"eng"}
]}`

func TestFetchMovy4KHappyPath(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	res, err := c.FetchMovy4K(context.Background(), 550, "tt0137523", "Fight Club", "1999", false, "", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if v := up.headerErr.Load(); v != nil {
		t.Fatalf("headers: %v", v)
	}
	if res.Provider != "Miami" {
		t.Errorf("provider = %q, want Miami", res.Provider)
	}
	var order []string
	for _, s := range res.Streams {
		order = append(order, s.Quality)
	}
	want := []string{"2160p", "1080p", "720p", "auto"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("quality order = %v, want %v (deduped, sorted, invalid dropped)", order, want)
	}
	for _, s := range res.Streams {
		if s.Provider != "Miami" {
			t.Errorf("stream provider = %q", s.Provider)
		}
		if s.Headers["Referer"] != movyReferer || s.Headers["Origin"] != movyOrigin || s.Headers["User-Agent"] != movyUA {
			t.Errorf("stream %s missing playback headers: %v", s.Quality, s.Headers)
		}
	}
	if res.Streams[0].URL != "https://cdn.example.com/fc-2160.m3u8" {
		t.Errorf("best stream = %q", res.Streams[0].URL)
	}
	if len(res.Subs) != 2 {
		t.Fatalf("subs = %+v, want 2 valid tracks", res.Subs)
	}
	if res.Subs[0].Lang != "zho" || res.Subs[0].Format != "vtt" {
		t.Errorf("sub[0] = %+v", res.Subs[0])
	}
	if res.Subs[1].Lang != "eng" || res.Subs[1].Name != "English" || res.Subs[1].Format != "srt" {
		t.Errorf("sub[1] = %+v", res.Subs[1])
	}

	qv, _ := up.lastQuery.Load().(url.Values)
	if qv == nil {
		t.Fatal("no sources request recorded")
	}
	for k, want := range map[string]string{
		"title":     "Fight%20Club", // double-encoded on the wire, like the reference
		"mediaType": "movie", "year": "1999", "totalSeasons": "0",
		"episodeId": "1", "seasonId": "1", "tmdbId": "550", "imdbId": "tt0137523",
		"enc": "2",
	} {
		if got := qv.Get(k); got != want {
			t.Errorf("query %s = %q, want %q", k, got, want)
		}
	}
	if qv.Get("seed") == "" {
		t.Error("query missing seed")
	}
}

func TestFetchMovy4KCachesResultAndSeed(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})
	ctx := context.Background()

	if _, err := c.FetchMovy4K(ctx, 551, "", "Fight Club", "1999", false, "", 1, 1); err != nil {
		t.Fatal(err)
	}
	seedHits, miamiHits := up.seedHits.Load(), up.hits("miami")
	if _, err := c.FetchMovy4K(ctx, 551, "", "Fight Club", "1999", false, "", 1, 1); err != nil {
		t.Fatal(err)
	}
	if up.seedHits.Load() != seedHits || up.hits("miami") != miamiHits {
		t.Error("same episode fetched upstream again despite the result cache")
	}
	// a different episode shares the seed inside its TTL
	if _, err := c.FetchMovy4K(ctx, 551, "", "Fight Club", "1999", true, "", 1, 2); err != nil {
		t.Fatal(err)
	}
	if up.seedHits.Load() != seedHits {
		t.Errorf("seed refetched inside TTL: hits %d -> %d", seedHits, up.seedHits.Load())
	}
	// once the TTL lapses the seed is refetched; age the cached entry directly
	// instead of waiting out a real TTL
	movySeeds.Lock()
	for k, e := range movySeeds.m {
		e.expires = time.Now()
		movySeeds.m[k] = e
	}
	movySeeds.Unlock()
	if _, err := c.FetchMovy4K(ctx, 551, "", "Fight Club", "1999", true, "", 1, 3); err != nil {
		t.Fatal(err)
	}
	if up.seedHits.Load() != seedHits+1 {
		t.Errorf("expired seed not refetched: hits = %d, want %d", up.seedHits.Load(), seedHits+1)
	}
}

func TestFetchMovy4KRefreshesSeedOn401(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	up.seeds = []string{"seed-stale", "seed-fresh"}
	up.setBehavior("miami", "401-once")
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	res, err := c.FetchMovy4K(context.Background(), 552, "", "Fight Club", "1999", false, "", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Miami" || len(res.Streams) == 0 {
		t.Fatalf("res = %+v", res)
	}
	// inside the fresh seed's TTL: exactly the stale fetch plus the refetch
	if up.seedHits.Load() != 2 {
		t.Errorf("seed hits = %d, want 2 (stale dropped after the 401)", up.seedHits.Load())
	}
	if up.hits("miami") != 2 {
		t.Errorf("miami hits = %d, want 2 (one retry with the fresh seed)", up.hits("miami"))
	}
	// miami hit 1 used the stale seed, hit 2 the fresh one
	if up.seedsSeen[0] != "seed-stale" || up.seedsSeen[1] != "seed-fresh" {
		t.Errorf("seeds tried = %v, want [seed-stale seed-fresh]", up.seedsSeen)
	}
}

func TestFetchMovy4KFallsBackAcrossNodesAndWaves(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	for _, node := range []string{"miami", "boise", "nashville", "chicago"} {
		up.setBehavior(node, "404")
	}
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	res, err := c.FetchMovy4K(context.Background(), 553, "", "Fight Club", "1999", false, "", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Vegas" {
		t.Errorf("provider = %q, want Vegas: the whole first wave 404'd, vegas is wave two", res.Provider)
	}

	// when everything fails the error names the outage shape, not a success
	resetMovyCaches(t)
	for _, node := range []string{"vegas", "reno", "oakland", "seattle"} {
		up.setBehavior(node, "404")
	}
	if _, err := c.FetchMovy4K(context.Background(), 554, "", "Fight Club", "1999", false, "", 1, 1); err == nil ||
		!strings.Contains(err.Error(), "都没有这部影片") {
		t.Errorf("all-404 error = %v, want 都没有这部影片", err)
	}
	if up.nodeHits["phoenix"] != nil && up.hits("phoenix") != 0 {
		t.Error("nodes beyond the two waves were probed")
	}
}

func TestFetchMovy4KSeed404MeansNoMedia(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	up.seed404 = true
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	_, err := c.FetchMovy4K(context.Background(), 555, "", "Fight Club", "1999", false, "", 1, 1)
	if !errors.Is(err, ErrMovyNoMedia) {
		t.Fatalf("err = %v, want ErrMovyNoMedia", err)
	}
	for node := range up.nodeHits {
		if up.hits(node) != 0 {
			t.Errorf("node %s probed although the seed says the media is unknown", node)
		}
	}
}

func TestFetchMovy4KRejectsBadDecrypt(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	for _, n := range movyNodes {
		up.setBehavior(n, "badseed")
	}
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	_, err := c.FetchMovy4K(context.Background(), 556, "", "Fight Club", "1999", false, "", 1, 1)
	if err == nil || !strings.Contains(err.Error(), "解密失败") {
		t.Fatalf("err = %v, want 解密失败", err)
	}
}

func TestFetchMovy4KRetriesTransientFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow timeout test in short mode")
	}
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	up.setBehavior("miami", "500")
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})

	// miami 500s through its single retry; boise, next in wave order, wins.
	res, err := c.FetchMovy4K(context.Background(), 557, "", "Fight Club", "1999", false, "", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Boise" {
		t.Errorf("provider = %q, want Boise after miami's repeated 500", res.Provider)
	}
	if got := up.hits("miami"); got != 2 {
		t.Errorf("miami hits = %d, want exactly 2 (one retry, then no more)", got)
	}

	// when the retried failures are upstream-wide, the error says so instead
	// of inventing a missing media
	resetMovyCaches(t)
	for _, n := range movyNodes {
		up.setBehavior(n, "500")
	}
	_, err = c.FetchMovy4K(context.Background(), 558, "", "Fight Club", "1999", false, "", 1, 1)
	if err == nil {
		t.Fatal("expected failure")
	}
	if strings.Contains(err.Error(), "都没有这部影片") {
		t.Errorf("500s misreported as missing media: %v", err)
	}
	if !strings.Contains(err.Error(), "获取失败") {
		t.Errorf("error = %v, want 获取失败", err)
	}
}

func TestFetchMovy4KRequiresTMDBID(t *testing.T) {
	resetMovyCaches(t)
	c := New(Config{})
	if _, err := c.FetchMovy4K(context.Background(), 0, "", "Fight Club", "1999", false, "", 1, 1); err == nil ||
		!strings.Contains(err.Error(), "TMDB") {
		t.Fatalf("err = %v, want a TMDB complaint without network", err)
	}
}

func TestMovyStreamsNormalization(t *testing.T) {
	t.Parallel()
	raw := &movyRawResult{}
	data := []byte(`{"sources":[
		{"url":" https://a/x.m3u8 ","quality":"720p"},
		{"url":"","quality":"2160p"},
		{"url":"https://a/y.m3u8","quality":"uhd"},
		{"url":"https://a/z.m3u8","quality":"english"},
		{"url":"https://a/y.m3u8","quality":"4k"}
	],"subtitles":[]}`)
	if err := json.Unmarshal(data, raw); err != nil {
		t.Fatal(err)
	}
	streams := movyStreams(raw, "Miami")
	if len(streams) != 3 {
		t.Fatalf("streams = %+v, want 3 (trimmed, empty dropped, dup dropped)", streams)
	}
	if streams[0].URL != "https://a/y.m3u8" || streams[0].Height != 2160 {
		t.Errorf("streams[0] = %+v, want the uhd/2160 first", streams[0])
	}
	if streams[1].URL != "https://a/x.m3u8" || streams[1].Quality != "720p" {
		t.Errorf("streams[1] = %+v", streams[1])
	}
	if streams[2].Quality != "english" || streams[2].Height != 0 {
		t.Errorf("streams[2] = %+v, want the unsortable label last with height 0", streams[2])
	}
}

func TestFetchMovy4KPinnedNode(t *testing.T) {
	resetMovyCaches(t)
	up, srv := newMovyFakeUpstream(t, movyHappyPayload)
	up.setBehavior("miami", "404")
	setBase(t, &movyUpstreamBase, srv.URL)
	c := New(Config{})
	ctx := context.Background()

	// pinned boise: miami is never consulted, and its 404 does not matter
	res, err := c.FetchMovy4K(ctx, 560, "", "Fight Club", "1999", false, "boise", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Boise" {
		t.Errorf("provider = %q, want Boise", res.Provider)
	}
	if up.hits("miami") != 0 {
		t.Error("pinned fetch probed miami")
	}
	if up.hits("boise") == 0 {
		t.Error("pinned fetch never hit boise")
	}

	// pinned node missing the film: exact single-node error, no wave fallback
	resetMovyCaches(t)
	up.setBehavior("boise", "404")
	_, err = c.FetchMovy4K(ctx, 561, "", "Fight Club", "1999", false, "Boise", 1, 1)
	if err == nil || !strings.Contains(err.Error(), "Boise 没有这部影片") {
		t.Fatalf("err = %v, want Boise 没有这部影片", err)
	}
	if up.hits("vegas") != 0 || up.hits("nashville") != 0 {
		t.Error("pinned miss fell back to other nodes")
	}

	// unknown provider names degrade to auto, not a silent wrong node
	resetMovyCaches(t)
	up.setBehavior("miami", "")
	up.setBehavior("boise", "")
	res, err = c.FetchMovy4K(ctx, 562, "", "Fight Club", "1999", false, "Zurich", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Miami" {
		t.Errorf("provider = %q, want auto behavior starting at Miami", res.Provider)
	}
}

func TestMovyProvidersList(t *testing.T) {
	t.Parallel()
	got := MovyProviders()
	want := []string{"Miami", "Boise", "Nashville", "Chicago", "Vegas", "Reno", "Oakland", "Seattle"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("MovyProviders = %v, want %v", got, want)
	}
}
