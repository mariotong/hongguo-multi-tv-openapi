package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"douyin/internal/bili"
	"douyin/internal/hgopenapi"
	"douyin/internal/rr"
)

// fakeCDN serves a few bytes of "video" at /ok/*, with Range, and 404s the
// rest: what the loopback proxy passes through for a progressive stream.
func fakeCDN(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/ok/") {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "v.mp4", time.Time{}, strings.NewReader("FAKE-VIDEO:"+r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// swap sets *p to v for the test.
func swap[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// playAndFetch plays req and reads the stream the session names.
func playAndFetch(t *testing.T, c *Core, req PlayRequest) (PlaySession, string) {
	t.Helper()
	var s PlaySession
	if code := call(t, c, "POST", "/api/v1/play", req, &s); code != http.StatusOK {
		t.Fatalf("play %s: HTTP %d", req.Source, code)
	}
	if !strings.HasPrefix(s.StreamURL, "http://127.0.0.1:") {
		t.Fatalf("streamUrl %q is not loopback", s.StreamURL)
	}
	return s, httpGet(t, s.StreamURL)
}

func httpGet(t *testing.T, u string) string {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s %s", u, resp.Status, b)
	}
	return string(b)
}

type danmakuPage struct {
	Items []DanmakuItem `json:"items"`
}

type searchPage struct {
	Sections []SearchSection `json:"sections"`
}

// --- MyBili ---

type fakeBili struct {
	bili.Service // what the test does not reach panics
	cdn          string
}

var fakeBV = "BV1xx411c7mD"

func (f *fakeBili) LoggedIn() bool               { return false }
func (f *fakeBili) CurrentAccount() bili.Account { return bili.Account{} }
func (f *fakeBili) MediaClient() *http.Client    { return nil }
func (f *fakeBili) Recommend(context.Context, int) ([]bili.Video, error) {
	return []bili.Video{{AID: 7, BVID: fakeBV, Title: "首页视频", Owner: bili.Author{MID: 9, Name: "UP"}, Duration: 700 * time.Second}}, nil
}
func (f *fakeBili) VideoDetail(_ context.Context, bvid string) (bili.VideoDetail, error) {
	return bili.VideoDetail{
		Video: bili.Video{AID: 7, BVID: bvid, Title: "首页视频", Owner: bili.Author{MID: 9, Name: "UP"}},
		Pages: []bili.Page{
			{CID: 11, Index: 1, Part: "上", Duration: 300 * time.Second, Width: 1920, Height: 1080},
			{CID: 12, Index: 2, Part: "下", Duration: 400 * time.Second, Width: 1920, Height: 1080},
		},
	}, nil
}
func (f *fakeBili) Related(context.Context, string) ([]bili.Video, error) { return nil, nil }
func (f *fakeBili) PlayerInfo(_ context.Context, _ string, cid int64) (bili.PlayerInfo, error) {
	return bili.PlayerInfo{LastPlayTime: 30 * time.Second, Subtitles: []bili.SubtitleTrack{
		{ID: 1, Lang: "ai-zh", Label: "中文（自动生成）", URL: "https://sub/zh"},
		{ID: 2, Lang: "ai-en", Label: "English", URL: "https://sub/en"},
	}}, nil
}
func (f *fakeBili) FetchSubtitle(_ context.Context, u string) ([]bili.SubtitleCue, error) {
	text := map[string]string{"https://sub/zh": "你好", "https://sub/en": "Hello"}[u]
	return []bili.SubtitleCue{{From: time.Second, To: 3 * time.Second, Text: text}}, nil
}
func (f *fakeBili) PlayURL(_ context.Context, _ string, cid int64, _ int) (bili.Playback, error) {
	return bili.Playback{
		CID: cid, Quality: 80, URL: fmt.Sprintf("%s/ok/bili-%d.mp4", f.cdn, cid), Duration: 400 * time.Second,
		AcceptQualities: []bili.QualityOption{{QN: 80, Label: "1080P 高清"}, {QN: 64, Label: "720P"}},
	}, nil
}
func (f *fakeBili) DanmakuSegment(_ context.Context, _ int64, segment int) ([]bili.Danmaku, error) {
	switch segment {
	case 1:
		return []bili.Danmaku{{At: 10 * time.Second, Mode: 1, Color: 0xFF0000, Text: "第一段"}}, nil
	case 2:
		return []bili.Danmaku{{At: 370 * time.Second, Mode: 5, Color: 0xFFFFFF, Text: "第二段"}}, nil
	default:
		return nil, nil
	}
}
func (f *fakeBili) Search(context.Context, string, int) ([]bili.Video, bool, error) {
	return []bili.Video{{BVID: fakeBV, Title: "搜到的"}}, false, nil
}
func (f *fakeBili) SearchPGC(context.Context, string, int) ([]bili.PGCSeason, bool, error) {
	return []bili.PGCSeason{{SeasonID: 33, Title: "番剧"}}, false, nil
}

func TestBiliFeedDetailPlayDanmakuSearch(t *testing.T) {
	cdn := fakeCDN(t)
	swap(t, &newBiliService, func(bili.Config) tvBiliService { return &fakeBili{cdn: cdn.URL} })
	c := startCore(t, Config{})

	var feed FeedPage
	call(t, c, "GET", "/api/v1/modes/bili/feed?channel=home", nil, &feed)
	if len(feed.Items) != 1 || feed.Items[0].ID != fakeBV || feed.Items[0].Aspect != Aspect16x9 {
		t.Fatalf("feed = %+v", feed.Items)
	}
	var env struct{ Error Error }
	if code := call(t, c, "GET", "/api/v1/modes/bili/feed?channel=dynamic", nil, &env); code != http.StatusUnauthorized || env.Error.Action != ActionLogin {
		t.Fatalf("dynamic signed out: %d %+v", code, env)
	}

	var d Detail
	call(t, c, "GET", "/api/v1/modes/bili/detail?id="+fakeBV, nil, &d)
	if len(d.Routes) != 1 || len(d.Routes[0].Episodes) != 2 || d.Routes[0].Episodes[1].Ref != 12 {
		t.Fatalf("detail routes = %+v", d.Routes)
	}

	s, body := playAndFetch(t, c, PlayRequest{Source: ModeBili, ID: fakeBV, EpisodeIndex: 1})
	if body != "FAKE-VIDEO:/ok/bili-12.mp4" {
		t.Fatalf("stream body = %q", body)
	}
	if s.StreamType != "progressive" || s.ResumePositionSec != 30 || s.CurrentEpisodeIndex != 1 || len(s.Qualities) != 2 || !s.Qualities[0].Active {
		t.Fatalf("session = %+v", s)
	}
	if !s.Danmaku.Supported || s.Danmaku.Mode != "vod" || len(s.Subtitles) != 3 || !s.Subtitles[0].Bilingual {
		t.Fatalf("danmaku/subtitles = %+v %+v", s.Danmaku, s.Subtitles)
	}
	if vtt := httpGet(t, s.Subtitles[0].URL); !strings.Contains(vtt, "你好\nHello") {
		t.Fatalf("bilingual vtt = %q", vtt)
	}

	var dm danmakuPage
	call(t, c, "GET", s.Danmaku.Endpoint+"&seg=1", nil, &dm)
	if len(dm.Items) != 1 || dm.Items[0].Text != "第二段" || dm.Items[0].Mode != 5 {
		t.Fatalf("danmaku seg 1 = %+v", dm.Items)
	}

	var sr searchPage
	call(t, c, "GET", "/api/v1/search?mode=bili&q="+url.QueryEscape("测试"), nil, &sr)
	if len(sr.Sections) != 1 || len(sr.Sections[0].Items) != 2 || sr.Sections[0].Items[0].ID != "ss33" {
		t.Fatalf("search = %+v", sr.Sections)
	}
}

// --- MyRenren ---

type fakeRR struct {
	rr.Service
	cdn     string
	retried bool
}

func (f *fakeRR) LoggedIn() bool                                   { return false }
func (f *fakeRR) CurrentAccount() rr.Account                       { return rr.Account{} }
func (f *fakeRR) MediaHeaders() map[string]string                  { return nil }
func (f *fakeRR) MediaClient() *http.Client                        { return nil }
func (f *fakeRR) Categories(context.Context) ([]rr.Channel, error) { return nil, errors.New("offline") }
func (f *fakeRR) HomePage(context.Context, string, int) (rr.HomePage, error) {
	return rr.HomePage{Page: 1, Sections: []rr.Section{{ID: "hot", Name: "热播", Items: []rr.Drama{{ID: "d1", Title: "人人剧", DramaType: "TV"}}}}}, nil
}
func (f *fakeRR) DramaPage(_ context.Context, id, _ string, _ bool) (rr.DramaDetail, error) {
	return rr.DramaDetail{
		Drama:    rr.Drama{ID: id, Title: "人人剧", DramaType: "TV", Actors: "甲/乙"},
		Episodes: []rr.Episode{{SID: "101", EpisodeNo: 1}, {SID: "102", EpisodeNo: 2}},
	}, nil
}
func (f *fakeRR) DramaRecommend(context.Context, string) ([]rr.Drama, error) { return nil, nil }

// ResolvePlay hands out a dead CDN first and a live one on the Alibaba
// Cloud retry, as the desktop's failover expects.
func (f *fakeRR) ResolvePlay(_ context.Context, _, sid, _ string, retryAli bool) (rr.Playback, error) {
	u := f.cdn + "/dead/" + sid + ".mp4"
	if retryAli {
		f.retried = true
		u = f.cdn + "/ok/rr-" + sid + ".mp4"
	}
	return rr.Playback{EpisodeSID: sid, Quality: "HD", URL: u, Duration: 2400 * time.Second, OpeningLength: 90 * time.Second,
		Qualities: []rr.QualityOption{{Code: "HD", Label: "高清", CanPlay: true}}}, nil
}
func (f *fakeRR) Danmaku(context.Context, string, bool) ([]rr.Danmaku, error) {
	return []rr.Danmaku{{At: 5 * time.Second, Text: " 好看 ", Color: 0x00FF00}, {At: 900 * time.Second, Text: "后面"}}, nil
}
func (f *fakeRR) Search(context.Context, string, string, int) (rr.Page[rr.Drama], error) {
	return rr.Page[rr.Drama]{Items: []rr.Drama{{ID: "d1", Title: "人人剧"}}}, nil
}

func TestRenrenFeedDetailPlayDanmakuSearch(t *testing.T) {
	cdn := fakeCDN(t)
	fake := &fakeRR{cdn: cdn.URL}
	swap(t, &newRRService, func(rr.Config) rr.Service { return fake })
	c := startCore(t, Config{})

	var feed FeedPage
	call(t, c, "GET", "/api/v1/modes/renren/feed?channel=home", nil, &feed)
	if len(feed.Shelves) != 1 || feed.Shelves[0].Items[0].ID != "d1" || feed.Shelves[0].Aspect != Aspect2x3 {
		t.Fatalf("feed = %+v", feed)
	}
	var d Detail
	call(t, c, "GET", "/api/v1/modes/renren/detail?id=d1", nil, &d)
	if len(d.Routes[0].Episodes) != 2 || d.Routes[0].Episodes[1].ID != "102" || len(d.Actors) != 2 {
		t.Fatalf("detail = %+v", d)
	}

	s, body := playAndFetch(t, c, PlayRequest{Source: ModeRenren, ID: "d1", EpisodeIndex: 1})
	if body != "FAKE-VIDEO:/ok/rr-102.mp4" || !fake.retried {
		t.Fatalf("stream body = %q (retried %v)", body, fake.retried)
	}
	if s.SkipIntroSec != 90 || s.CurrentEpisodeIndex != 1 || s.StreamType != "progressive" || len(s.Qualities) != 1 {
		t.Fatalf("session = %+v", s)
	}

	var dm danmakuPage
	call(t, c, "GET", s.Danmaku.Endpoint+"&seg=0", nil, &dm)
	if len(dm.Items) != 1 || dm.Items[0].Text != "好看" || dm.Items[0].Color != "#00FF00" {
		t.Fatalf("danmaku = %+v", dm.Items)
	}
	var sr searchPage
	call(t, c, "GET", "/api/v1/search?mode=renren&q=x", nil, &sr)
	if len(sr.Sections[0].Items) != 1 || sr.Sections[0].Error != "" {
		t.Fatalf("search = %+v", sr.Sections)
	}
}

// --- MyHongguo (via our custom Hongguo OpenAPI) ---

type fakeHGOpenAPI struct {
	cdn           string
	favState      bool
	accountRecErr error
}

var fakeHEIC = []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic")

func (f *fakeHGOpenAPI) BaseURL() string              { return f.cdn }
func (f *fakeHGOpenAPI) HasKey() bool                 { return true }
func (f *fakeHGOpenAPI) MediaClient() *http.Client    { return nil }
func (f *fakeHGOpenAPI) Known(string) (hgopenapi.Series, bool) { return hgopenapi.Series{}, false }
func (f *fakeHGOpenAPI) Remember(hgopenapi.Series)    {}
func (f *fakeHGOpenAPI) series() hgopenapi.Series {
	return hgopenapi.Series{ID: "700001", Title: "红果剧", CoverURL: f.cdn + "/heic/cover.heic", EpisodeCount: 2, ContentType: "short"}
}
func (f *fakeHGOpenAPI) Catalog(context.Context, int, string) (hgopenapi.CatalogPage, error) {
	return hgopenapi.CatalogPage{Items: []hgopenapi.Series{f.series()}}, nil
}
func (f *fakeHGOpenAPI) Search(_ context.Context, _ string, _ int, ct string) (hgopenapi.CatalogPage, error) {
	if ct == "comic" {
		return hgopenapi.CatalogPage{}, nil
	}
	return hgopenapi.CatalogPage{Items: []hgopenapi.Series{f.series()}}, nil
}
func (f *fakeHGOpenAPI) Recommendations(_ context.Context, _ int, _ string, _ []string, personalized bool) (hgopenapi.RecommendationPage, error) {
	if personalized && f.accountRecErr != nil {
		return hgopenapi.RecommendationPage{}, f.accountRecErr
	}
	return hgopenapi.RecommendationPage{Items: []hgopenapi.Series{f.series()}, NextOffset: 10, SessionID: "s1", HasMore: true}, nil
}
func (f *fakeHGOpenAPI) Detail(context.Context, string) (hgopenapi.SeriesDetail, error) {
	return hgopenapi.SeriesDetail{Series: f.series(), Episodes: []string{"9001", "9002"}}, nil
}
func (f *fakeHGOpenAPI) Engagement(context.Context, string, string) (hgopenapi.Engagement, error) {
	favs, likes := int64(12000), int64(34000)
	return hgopenapi.Engagement{Favorites: &favs, Likes: &likes}, nil
}
func (f *fakeHGOpenAPI) Playback(_ context.Context, vid string, _ int) (hgopenapi.Playback, error) {
	return hgopenapi.Playback{VideoID: vid, Quality: "1080p", MediaURL: f.cdn + "/ok/hg-" + vid + ".mp4", DurationMs: 95000, Width: 1080, Height: 1920}, nil
}
func (f *fakeHGOpenAPI) EpisodeComments(context.Context, string, string, string, int) (hgopenapi.EpisodeCommentsPage, error) {
	return hgopenapi.EpisodeCommentsPage{SeriesID: "700001", VideoID: "9001", Items: []hgopenapi.EpisodeComment{{ID: "c1", Author: "观众", Text: "好看", Likes: 7}}}, nil
}
func (f *fakeHGOpenAPI) Danmaku(_ context.Context, _, _ string, _, startMs int64) (hgopenapi.DanmakuWindow, error) {
	return hgopenapi.DanmakuWindow{Comments: []hgopenapi.DanmakuComment{{ID: "a", OffsetMs: startMs + 2000, Text: "上头"}}, NextStartMs: startMs + 360000}, nil
}
func (f *fakeHGOpenAPI) AccountStatus(context.Context) (hgopenapi.AccountStatus, error) {
	return hgopenapi.AccountStatus{LoggedIn: true, DisplayName: "共享红果账号", Reachable: true}, nil
}
func (f *fakeHGOpenAPI) AccountFavoriteIDs(context.Context) ([]string, error) {
	return []string{"700001"}, nil
}
func (f *fakeHGOpenAPI) AccountFavoriteState(context.Context, string) (bool, error) {
	return f.favState, nil
}
func (f *fakeHGOpenAPI) SetAccountFavorite(_ context.Context, _ string, fav bool) (bool, error) {
	f.favState = fav
	return fav, nil
}
func (f *fakeHGOpenAPI) AccountLikes(context.Context, int, int) (hgopenapi.AccountLikesPage, error) {
	return hgopenapi.AccountLikesPage{Items: []hgopenapi.Series{f.series()}, LikedVideoIDs: map[string]string{"700001": "9002"}}, nil
}
func (f *fakeHGOpenAPI) AccountHistory(context.Context, int, int) (hgopenapi.AccountHistoryPage, error) {
	return hgopenapi.AccountHistoryPage{Items: []hgopenapi.AccountHistoryItem{{Series: f.series(), EpisodeID: "9002", EpisodeIndex: 2, ProgressSec: 15}}}, nil
}

func TestHongguoFeedDetailPlayProgressDanmakuSearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/ok/"):
			http.ServeContent(w, r, "v.mp4", time.Time{}, strings.NewReader("FAKE-VIDEO:"+r.URL.Path))
		case r.URL.Path == "/heic/cover.heic":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(fakeHEIC)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	fake := &fakeHGOpenAPI{cdn: srv.URL}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })
	c := startCore(t, Config{})

	var feed FeedPage
	call(t, c, "GET", "/api/v1/modes/hongguo/feed?channel=recommend", nil, &feed)
	if len(feed.Items) != 1 {
		t.Fatalf("feed = %+v", feed)
	}
	card := feed.Items[0]
	if card.Aspect != Aspect3x4 || card.CoverFormat != "heic" {
		t.Fatalf("card = %+v", card)
	}
	resp, err := http.Get(card.Cover)
	if err != nil {
		t.Fatal(err)
	}
	img, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/heic" || string(img) != string(fakeHEIC) {
		t.Fatalf("cover: %s %q", resp.Header.Get("Content-Type"), img)
	}

	s, body := playAndFetch(t, c, PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: 1})
	if body != "FAKE-VIDEO:/ok/hg-9002.mp4" || !s.IsVertical || s.Qualities[0].ID != "1080" || s.Episodes[1].ID != "9002" {
		t.Fatalf("session = %+v body %q", s, body)
	}

	call(t, c, "POST", "/api/v1/play/progress", ProgressReport{Source: ModeHongguo, ID: "700001", EpisodeIndex: 1, PositionSec: 42, DurationSec: 95}, nil)
	var d Detail
	deadline := time.Now().Add(3 * time.Second)
	for {
		call(t, c, "GET", "/api/v1/modes/hongguo/detail?id=700001", nil, &d)
		if d.ResumeEpisodeIndex == 1 && d.ResumePositionSec == 42 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d.ResumeEpisodeIndex != 1 || d.ResumePositionSec != 42 || len(d.Routes[0].Episodes) != 2 {
		t.Fatalf("detail resume = ep %d at %d", d.ResumeEpisodeIndex, d.ResumePositionSec)
	}

	// Interact collect syncs to Hongguo OpenAPI favorites.
	var act PlayActions
	call(t, c, "POST", "/api/v1/play/interact", Interaction{Source: ModeHongguo, ID: "700001", Action: "collect", On: true}, &act)
	if !act.Collected || !fake.favState {
		t.Fatalf("interact collect = %+v, fake.favState=%v", act, fake.favState)
	}

	// Personalized recommendations must not silently fall back to anonymous on 503.
	fake.accountRecErr = &hgopenapi.APIError{Status: http.StatusServiceUnavailable, Message: "红果账号暂不可用，请稍后重试"}
	var errEnv struct{ Error Error }
	if code := call(t, c, "GET", "/api/v1/modes/hongguo/feed?channel=recommend_account", nil, &errEnv); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on account recommendation failure, got %d (%+v)", code, errEnv)
	}
	fake.accountRecErr = nil

	var dm danmakuPage
	call(t, c, "GET", s.Danmaku.Endpoint+"&seg=2", nil, &dm)
	if len(dm.Items) != 1 || dm.Items[0].TimeSec != 722 {
		t.Fatalf("danmaku = %+v", dm.Items)
	}
	var cm CommentPage
	call(t, c, "GET", "/api/v1/modes/hongguo/comments?id=700001", nil, &cm)
	if len(cm.Items) != 1 || cm.Items[0].Text != "好看" {
		t.Fatalf("comments = %+v", cm)
	}
	var sr searchPage
	call(t, c, "GET", "/api/v1/search?mode=hongguo&q=x", nil, &sr)
	if len(sr.Sections[0].Items) != 1 {
		t.Fatalf("search = %+v", sr.Sections)
	}
}

func TestHongguoCompatibleCoverURL(t *testing.T) {
	signedHEIC := "https://p3-reading-sign.fqnovelpic.com/novel-pic/abc123~tplv-81nmtwyey9-superreso-aifit:400:0.heic?lk3s=64477e16&x-signature=sig"
	wantJPEG := "https://p3-novel.byteimg.com/novel-pic/abc123~tplv-shrink:640:0.jpeg"
	if got := hgCompatibleCoverURL(signedHEIC); got != wantJPEG {
		t.Fatalf("hgCompatibleCoverURL(signedHEIC) = %q, want %q", got, wantJPEG)
	}
	small := "https://p3-novel.byteimg.com/novel-pic/abc123~tplv-shrink:480:0.webp"
	cands := hgImageFetchCandidates(signedHEIC)
	if len(cands) != 4 || cands[0] != small || cands[1] != wantJPEG || cands[2] != "https://p3-novel.byteimg.com/novel-pic/abc123~tplv-shrink:640:0.image" || cands[3] != signedHEIC {
		t.Fatalf("hgImageFetchCandidates(signedHEIC) = %#v", cands)
	}
	jpegCands := hgImageFetchCandidates(wantJPEG)
	if len(jpegCands) != 3 || jpegCands[0] != small || jpegCands[1] != wantJPEG || jpegCands[2] != "https://p3-novel.byteimg.com/novel-pic/abc123~tplv-shrink:640:0.image" {
		t.Fatalf("hgImageFetchCandidates(wantJPEG) = %#v", jpegCands)
	}
	for _, keep := range []string{
		"https://p3-novel.byteimg.com/novel-pic/abc123~tplv-shrink:640:0.image",
		"https://p3-reading-sign.fqnovelpic.com/novel-pic/abc123.jpg?x-signature=sig",
		"https://example.com/novel-pic/abc123~tplv.heic",
	} {
		if got := hgCompatibleCoverURL(keep); got != keep {
			t.Fatalf("hgCompatibleCoverURL(%q) = %q, want unchanged", keep, got)
		}
	}
}

// One TV's plays and preloads do not release the stream another TV on the
// same OpenAPI server is watching.
func TestPlaySessionsAreKeptPerClient(t *testing.T) {
	cdn := fakeCDN(t)
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return &fakeHGOpenAPI{cdn: cdn.URL}, nil })
	c := startCore(t, Config{})
	play := func(client string, ep int) PlaySession {
		b, _ := json.Marshal(PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: ep})
		req, _ := http.NewRequest("POST", c.Info().APIBaseURL+"/api/v1/play", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+c.Info().Token)
		req.Header.Set(headerClientID, client)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var s PlaySession
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("play: %d %v", resp.StatusCode, err)
		}
		return s
	}
	watching := play("tv-a", 0)
	for i := range keepSessions {
		play("tv-b", i%2)
	}
	if body := httpGet(t, watching.StreamURL); body != "FAKE-VIDEO:/ok/hg-9001.mp4" {
		t.Fatalf("tv-a stream = %q", body)
	}
	// The feed can prepare both the next drama and the next episode in
	// successive rounds. Those requests must leave the current stream usable.
	const preparedSessions = 4
	for i := range preparedSessions {
		play("tv-a", i%2)
	}
	if body := httpGet(t, watching.StreamURL); body != "FAKE-VIDEO:/ok/hg-9001.mp4" {
		t.Fatalf("tv-a stream after preloading = %q", body)
	}
	// A client's own sessions beyond keepSessions are still released.
	for i := preparedSessions; i < keepSessions; i++ {
		play("tv-a", i%2)
	}
	resp, err := http.Get(watching.StreamURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("tv-a's oldest session was not released")
	}
}

// A finished episode resumes the next one from its start: the hub's record of
// the finished episode (its end position) does not override that.
func TestHongguoDetailResumesNextEpisodeAfterFinished(t *testing.T) {
	cdn := fakeCDN(t)
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return &fakeHGOpenAPI{cdn: cdn.URL}, nil })
	c := startCore(t, Config{})
	var d Detail
	call(t, c, "GET", "/api/v1/modes/hongguo/detail?id=700001", nil, &d)
	call(t, c, "POST", "/api/v1/play/progress", ProgressReport{Source: ModeHongguo, ID: "700001", EpisodeIndex: 0, PositionSec: 94, DurationSec: 95, Finished: true}, nil)
	deadline := time.Now().Add(3 * time.Second)
	for {
		call(t, c, "GET", "/api/v1/modes/hongguo/detail?id=700001", nil, &d)
		if d.ResumeEpisodeIndex == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d.ResumeEpisodeIndex != 1 || d.ResumePositionSec != 0 {
		t.Fatalf("detail resume = ep %d at %d, want ep 1 at 0", d.ResumeEpisodeIndex, d.ResumePositionSec)
	}
}

// Importing a new OpenAPI key swaps the client while other requests use it.
func TestHongguoImportAuthWhileServing(t *testing.T) {
	cdn := fakeCDN(t)
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return &fakeHGOpenAPI{cdn: cdn.URL}, nil })
	c := startCore(t, Config{})
	a, err := c.mode(ModeHongguo)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			_, _ = a.Feed(context.Background(), FeedQuery{Channel: hgChShort})
		}
	}()
	for range 5 {
		if _, err := a.ImportAuth(context.Background(), []byte("hgk_new")); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

type countingHGOpenAPI struct {
	fakeHGOpenAPI
	engagements atomic.Int32
}

func (f *countingHGOpenAPI) Engagement(ctx context.Context, s, v string) (hgopenapi.Engagement, error) {
	f.engagements.Add(1)
	return f.fakeHGOpenAPI.Engagement(ctx, s, v)
}

// The detail page's engagement of episode 1 is the one playing it shows.
func TestHongguoDetailThenPlayFetchesEngagementOnce(t *testing.T) {
	cdn := fakeCDN(t)
	fake := &countingHGOpenAPI{fakeHGOpenAPI: fakeHGOpenAPI{cdn: cdn.URL}}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })
	c := startCore(t, Config{})
	var d Detail
	call(t, c, "GET", "/api/v1/modes/hongguo/detail?id=700001", nil, &d)
	s, _ := playAndFetch(t, c, PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: 0})
	if s.Actions.LikeCount != 34000 {
		t.Fatalf("like count = %d", s.Actions.LikeCount)
	}
	if n := fake.engagements.Load(); n != 1 {
		t.Fatalf("engagement fetched %d times, want 1", n)
	}
}

type bigCatalogHGOpenAPI struct{ fakeHGOpenAPI }

func (f *bigCatalogHGOpenAPI) Catalog(context.Context, int, string) (hgopenapi.CatalogPage, error) {
	titles := []string{"重生之我在豪门当保姆", "闪婚后傅先生马甲藏不住了", "离婚后她惊艳了世界", "龙王殿", "我的总裁老婆", "逆天邪神", "神医毒妃", "战神归来", "天降萌宝", "真千金她不装了"}
	var items []hgopenapi.Series
	for i := range 20 {
		items = append(items, hgopenapi.Series{
			ID: fmt.Sprintf("74%017d", 31415926535+i*7919), Title: titles[i%len(titles)],
			CoverURL:     fmt.Sprintf("https://p3-novel-sign.byteimg.com/novel-pic/p2o%032x~tplv-resize:225:300.heic?lk3s=191c1ecc&x-expires=%d&x-signature=%x", i*2654435761, 1796000000+i, i*40503),
			Description:  titles[(i+3)%len(titles)] + "：一段跌宕起伏的故事，" + titles[(i+5)%len(titles)],
			EpisodeCount: 60 + i, Category: "都市", Score: fmt.Sprintf("%d.%d", 8+i%2, i%10), ContentType: "short",
		})
	}
	return hgopenapi.CatalogPage{Items: items, HasMore: true}, nil
}

// A client that takes gzip gets a feed's JSON gzipped; small answers stay plain.
func TestJSONAnswersAreGzippedForClientsThatAcceptIt(t *testing.T) {
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) {
		return &bigCatalogHGOpenAPI{fakeHGOpenAPI{cdn: "https://cdn.example"}}, nil
	})
	c := startCore(t, Config{})
	get := func(path string, gz bool) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", c.Info().APIBaseURL+path, nil)
		req.Header.Set("Authorization", "Bearer "+c.Info().Token)
		if gz {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		resp, err := http.DefaultTransport.RoundTrip(req) // no transparent gunzip
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	const feed = "/api/v1/modes/hongguo/feed?channel=short"
	_, plain := get(feed, false)
	resp, zipped := get(feed, true)
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("feed not gzipped: %v", resp.Header)
	}
	zr, err := gzip.NewReader(bytes.NewReader(zipped))
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	if !bytes.Equal(unzipped, plain) {
		t.Fatal("gunzipped feed differs from the plain one")
	}
	t.Logf("feed: %d bytes plain, %d gzipped", len(plain), len(zipped))
	if resp, _ := get("/api/v1/health", true); resp.Header.Get("Content-Encoding") != "" {
		t.Fatal("small answer gzipped")
	}
}

type slowEngagementHGOpenAPI struct {
	fakeHGOpenAPI
	release chan struct{}
}

func (f *slowEngagementHGOpenAPI) Engagement(ctx context.Context, s, v string) (hgopenapi.Engagement, error) {
	select {
	case <-f.release:
	case <-ctx.Done():
		return hgopenapi.Engagement{}, ctx.Err()
	}
	return f.fakeHGOpenAPI.Engagement(ctx, s, v)
}

// Play answers without waiting for the episode's counts; the TV's "state"
// interaction then gets them.
func TestHongguoPlayDoesNotWaitForCounts(t *testing.T) {
	cdn := fakeCDN(t)
	fake := &slowEngagementHGOpenAPI{fakeHGOpenAPI: fakeHGOpenAPI{cdn: cdn.URL}, release: make(chan struct{})}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })
	c := startCore(t, Config{})
	start := time.Now()
	s, _ := playAndFetch(t, c, PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: 1})
	if d := time.Since(start); d > time.Second || s.Actions.LikeCount != 0 {
		t.Fatalf("play took %v with like count %d; want an answer before the counts", d, s.Actions.LikeCount)
	}
	close(fake.release)
	var a PlayActions
	if code := call(t, c, "POST", "/api/v1/play/interact", Interaction{Source: ModeHongguo, ID: "700001", Action: "state", EpisodeIndex: 1}, &a); code != http.StatusOK {
		t.Fatalf("state: HTTP %d", code)
	}
	if a.LikeCount != 34000 || a.CollectCount != 12000 || !a.CanCollect {
		t.Fatalf("state = %+v", a)
	}
}

// Concurrent and repeated requests for one cover fetch it once.
func TestImageIsFetchedOncePerCover(t *testing.T) {
	var hits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("JPEG-BYTES"))
	}))
	t.Cleanup(cdn.Close)
	c := startCore(t, Config{})
	path := "/api/v1/image?" + url.Values{"url": {cdn.URL + "/cover-" + t.Name() + ".jpg"}}.Encode()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if code := call(t, c, "GET", path, nil, nil); code != http.StatusOK {
				t.Errorf("image: HTTP %d", code)
			}
		})
	}
	wg.Wait()
	call(t, c, "GET", path, nil, nil)
	if n := hits.Load(); n != 1 {
		t.Fatalf("cover fetched %d times, want 1", n)
	}
}

// slowRecHGOpenAPI answers each recommendation page after a delay, a new
// session and new series every time.
type slowRecHGOpenAPI struct {
	fakeHGOpenAPI
	calls atomic.Int32
}

func (f *slowRecHGOpenAPI) Recommendations(_ context.Context, offset int, sessionID string, _ []string, _ bool) (hgopenapi.RecommendationPage, error) {
	time.Sleep(150 * time.Millisecond)
	n := f.calls.Add(1)
	if sessionID == "" {
		sessionID = fmt.Sprintf("s%d", n)
	}
	s := f.series()
	s.ID = fmt.Sprintf("%d", 800000+n)
	return hgopenapi.RecommendationPage{Items: []hgopenapi.Series{s}, NextOffset: offset + 6, SessionID: sessionID, HasMore: true}, nil
}

// The page after the one served, and the next fresh first page, are ready
// before the TV asks for them.
func TestHongguoRecommendationsAreFetchedAhead(t *testing.T) {
	fake := &slowRecHGOpenAPI{fakeHGOpenAPI: fakeHGOpenAPI{cdn: "http://127.0.0.1:1"}}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })
	c := startCore(t, Config{})
	var first FeedPage
	call(t, c, "GET", "/api/v1/modes/hongguo/feed?channel=recommend", nil, &first)
	// The 2 pages after it, and a new first page with its 2: 6 fetches.
	deadline := time.Now().Add(5 * time.Second)
	for fake.calls.Load() < 6 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if n := fake.calls.Load(); n != 6 {
		t.Fatalf("%d fetches, want 6", n)
	}
	start := time.Now()
	var next FeedPage
	call(t, c, "GET", "/api/v1/modes/hongguo/feed?channel=recommend&cursor="+url.QueryEscape(first.NextCursor), nil, &next)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("next page took %v; want it fetched ahead", d)
	}
	start = time.Now()
	var again FeedPage
	call(t, c, "GET", "/api/v1/modes/hongguo/feed?channel=recommend", nil, &again)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("reopened feed took %v; want a first page fetched ahead", d)
	}
	if again.Items[0].ID == first.Items[0].ID || next.Items[0].ID == first.Items[0].ID {
		t.Fatalf("pages repeat: first %s, next %s, again %s", first.Items[0].ID, next.Items[0].ID, again.Items[0].ID)
	}
}

// 榜单 reads the website's ranking pages: the board picked by the filter, a
// page at a time, each page fetched once.
func TestHongguoRankReadsTheSitesBoards(t *testing.T) {
	var hits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/rank/hot-comic-drama" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `<script>_ROUTER_DATA = {"content":{"isSuccess":true,"rankList":[`+
			`{"seriesId":"901","rank":%[1]s1,"title":"万妖图录","cover":"https://p3-novel.byteimg.com/a.image","heatText":"7371万热度","scoreText":"9.6分","episodeCount":187,"tags":["漫剧","玄幻"]}`+
			`],"pagination":{"pageNum":%[1]s,"totalPages":2}}};</script>`, r.URL.Query().Get("page"))
	}))
	t.Cleanup(site.Close)
	swap(t, &hgRankSite, site.URL)
	fake := &fakeHGOpenAPI{}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })
	c := startCore(t, Config{})

	var feed FeedPage
	path := "/api/v1/modes/hongguo/feed?channel=rank&filter=" + url.QueryEscape("board=hot-comic-drama")
	for range 2 {
		call(t, c, "GET", path, nil, &feed)
	}
	if hits.Load() != 1 || len(feed.Items) != 1 || !feed.HasMore || feed.NextCursor != "2" || len(feed.Filters) != 1 {
		t.Fatalf("hits %d, feed = %+v", hits.Load(), feed)
	}
	if card := feed.Items[0]; card.ID != "901" || card.Badge != "TOP 11" || card.Score != "9.6" || card.TotalEpisodes != 187 {
		t.Fatalf("card = %+v", card)
	}
	call(t, c, "GET", path+"&cursor=2", nil, &feed)
	if feed.HasMore || feed.Items[0].Badge != "TOP 21" {
		t.Fatalf("page 2 = %+v", feed)
	}
}

func TestActivePrefetchedSessionNotEvictedOnMediaReadOrProgress(t *testing.T) {
	cdn := fakeCDN(t)
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return &fakeHGOpenAPI{cdn: cdn.URL}, nil })
	c := startCore(t, Config{ExposeMediaOnAPI: true})

	play := func(ep int) PlaySession {
		b, _ := json.Marshal(PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: ep})
		req, _ := http.NewRequest("POST", c.Info().APIBaseURL+"/api/v1/play", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+c.Info().Token)
		req.Header.Set(headerClientID, "tv-mru")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var s PlaySession
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("play: %d %v", resp.StatusCode, err)
		}
		return s
	}

	readMedia := func(streamURL string) (int, string) {
		req, _ := http.NewRequest("GET", streamURL, nil)
		req.Header.Set("Authorization", "Bearer "+c.Info().Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	prefetched := play(0)
	// Simulate half-window prefetches before user switches to prefetched session.
	for i := range keepSessions - 2 {
		play(i % 2)
	}
	// Reading /v1/media/s/... touches prefetched session to MRU.
	if code, body := readMedia(prefetched.StreamURL); code != http.StatusOK || body != "FAKE-VIDEO:/ok/hg-9001.mp4" {
		t.Fatalf("first read = %d %q", code, body)
	}
	// Additional prefetches beyond keepSessions must evict idle preloads, not prefetched.
	for i := range 6 {
		play(i % 2)
	}
	if code, body := readMedia(prefetched.StreamURL); code != http.StatusOK || body != "FAKE-VIDEO:/ok/hg-9001.mp4" {
		t.Fatalf("read after extra prefetches = %d %q", code, body)
	}
}

func TestDouyinChannelsAndAuthGating(t *testing.T) {
	c := startCore(t, Config{ExposeMediaOnAPI: true})
	var chs struct {
		Channels []ChannelTab `json:"channels"`
	}
	if code := call(t, c, "GET", "/api/v1/modes/douyin/channels", nil, &chs); code != http.StatusOK {
		t.Fatalf("douyin channels status = %d", code)
	}
	ids := make([]string, 0, len(chs.Channels))
	for _, ch := range chs.Channels {
		ids = append(ids, ch.ID)
	}
	for _, want := range []string{"recommend", "jingxuan", "live", "follow", "likes", "favorites", "history"} {
		if !slices.Contains(ids, want) {
			t.Fatalf("douyin channels %v missing %q", ids, want)
		}
	}
	for _, authCh := range []string{"follow", "likes", "favorites"} {
		var errEnv struct{ Error Error }
		if code := call(t, c, "GET", "/api/v1/modes/douyin/feed?channel="+authCh, nil, &errEnv); code != http.StatusUnauthorized {
			t.Fatalf("channel %s without login = %d (%+v), want 401", authCh, code, errEnv)
		}
	}

	var ttChs struct {
		Channels []ChannelTab `json:"channels"`
	}
	if code := call(t, c, "GET", "/api/v1/modes/tiktok/channels", nil, &ttChs); code != http.StatusOK {
		t.Fatalf("tiktok channels status = %d", code)
	}
	ttIDs := make([]string, 0, len(ttChs.Channels))
	for _, ch := range ttChs.Channels {
		ttIDs = append(ttIDs, ch.ID)
	}
	for _, want := range []string{"foryou", "explore", "live", "following", "likes", "favorites"} {
		if !slices.Contains(ttIDs, want) {
			t.Fatalf("tiktok channels %v missing %q", ttIDs, want)
		}
	}
	for _, authCh := range []string{"following", "likes", "favorites"} {
		var errEnv struct{ Error Error }
		if code := call(t, c, "GET", "/api/v1/modes/tiktok/feed?channel="+authCh, nil, &errEnv); code != http.StatusUnauthorized {
			t.Fatalf("tiktok channel %s without login = %d (%+v), want 401", authCh, code, errEnv)
		}
	}
}
