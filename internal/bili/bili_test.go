package bili

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWBISignAndMixinKey(t *testing.T) {
	img := "7cd084941338484aae1ad9425b84077c"
	sub := "4932caff0ff746eab6f01bf08b70ac45"
	mixin := wbiMixinKey(img, sub)
	if len(mixin) != 32 {
		t.Fatalf("mixin key len = %d, want 32 (%q)", len(mixin), mixin)
	}
	if mixin != "ea1db124af3c7062474693fa704f4ff8" {
		t.Fatalf("mixin key = %q, want known official vector", mixin)
	}

	signed := SignWBI(map[string]string{
		"foo": "114",
		"bar": "514",
		"baz": "1919810!()*'",
	}, mixin, time.Unix(1702204169, 0))
	if signed["wts"] != "1702204169" {
		t.Fatalf("wts = %q, want 1702204169", signed["wts"])
	}
	if len(signed["w_rid"]) != 32 {
		t.Fatalf("w_rid = %q, want 32-char md5", signed["w_rid"])
	}
	if got := filterWBIValue("a!b'c(d)e*f"); got != "abcdef" {
		t.Fatalf("filterWBIValue = %q, want abcdef", got)
	}
}

func TestBuvidSingleflightPersistenceAndNavGuest(t *testing.T) {
	var spiCalls atomic.Int32
	var navCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			spiCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"b_3": "B3-TEST-UUID", "b_4": "B4-TEST-UUID"},
			})
		case "/x/web-interface/nav":
			navCalls.Add(1)
			// Logged-out nav returns code=-101 while still carrying wbi_img.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": -101,
				"data": map[string]any{
					"wbi_img": map[string]any{
						"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
					},
				},
			})
		case "/x/web-interface/wbi/index/top/feed/rcmd":
			if !strings.Contains(r.Header.Get("Cookie"), "buvid3=B3-TEST-UUID") {
				t.Errorf("missing buvid3 cookie: %q", r.Header.Get("Cookie"))
			}
			if r.URL.Query().Get("w_rid") == "" || r.URL.Query().Get("wts") == "" {
				t.Errorf("missing WBI signature params: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": []map[string]any{
						{"id": 100, "bvid": "BV1xx411c7mD", "cid": 200, "goto": "ad", "title": "广告"},
						{
							"id": 101, "bvid": "BV1yy411c7mE", "cid": 201, "goto": "av",
							"title": "实测视频", "pic": "http://i0.hdslb.com/bfs/archive/a.jpg",
							"duration": 185, "pubdate": 1700000000,
							"owner": map[string]any{"mid": 7, "name": "UP甲", "face": "//i0.hdslb.com/bfs/face/u.jpg"},
							"stat":  map[string]any{"view": 12345, "danmaku": 67, "like": 890},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New(Config{ProfileDir: dir, BaseURL: srv.URL, HTTPClient: srv.Client()})

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := c.Recommend(context.Background(), 1)
			if err != nil {
				t.Errorf("Recommend error: %v", err)
				return
			}
			if len(list) != 1 || list[0].BVID != "BV1yy411c7mE" {
				t.Errorf("Recommend filtered list = %+v", list)
			}
		}()
	}
	wg.Wait()

	if got := spiCalls.Load(); got != 1 {
		t.Fatalf("spiCalls = %d, want 1 (serialized)", got)
	}
	if got := navCalls.Load(); got != 1 {
		t.Fatalf("navCalls = %d, want 1 (cached)", got)
	}

	// Verify persisted device file is reloaded by a fresh Client without calling spi again.
	if _, err := os.Stat(filepath.Join(dir, "bilibili-device.json")); err != nil {
		t.Fatalf("expected persisted device file: %v", err)
	}
	c2 := New(Config{ProfileDir: dir, BaseURL: srv.URL, HTTPClient: srv.Client()})
	if _, err := c2.Recommend(context.Background(), 2); err != nil {
		t.Fatalf("second client Recommend: %v", err)
	}
	if got := spiCalls.Load(); got != 1 {
		t.Fatalf("second client should reuse persisted buvid, spiCalls = %d", got)
	}
}

func TestRateLimitRetryRegionFeedSearchPlayURLComments(t *testing.T) {
	var popCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"b_3": "b3", "b_4": "b4"}})
		case "/x/web-interface/nav":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": -101,
				"data": map[string]any{"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				}},
			})
		case "/x/web-interface/popular":
			if popCalls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": -412, "message": "request was banned"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"no_more": false,
					"list": []map[string]any{
						{"aid": 1, "bvid": "BV1aa411c7m1", "cid": 10, "title": "热门1", "pic": "http://i0.hdslb.com/p.jpg", "duration": 90},
					},
				},
			})
		case "/x/web-interface/region/feed/rcmd":
			if r.URL.Query().Get("display_id") == "2" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 62013, "message": "暂时没有更多内容了"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"archives": []map[string]any{
						{
							"aid": 2, "bvid": "BV1bb411c7m2", "cid": 20, "title": "美食探店",
							"cover":  "https://i0.hdslb.com/bfs/archive/food.jpg",
							"author": map[string]any{"mid": 88, "name": "厨师乙"},
							"stat":   map[string]any{"view": 5000, "danmaku": 33},
						},
					},
				},
			})
		case "/x/web-interface/wbi/search/type":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"numPages": 2,
					"result": []map[string]any{
						{
							"aid": 3, "bvid": "BV1cc411c7m3",
							"title":    `<em class="keyword">Go</em> &amp; 原生开发`,
							"pic":      "//i0.hdslb.com/bfs/archive/go.jpg",
							"author":   "极客丙",
							"duration": "12:34",
							"play":     999,
							"danmaku":  12,
						},
					},
				},
			})
		case "/x/player/wbi/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":            64,
					"timelength":         754000,
					"accept_quality":     []int{64, 16},
					"accept_description": []string{"高清 720P", "流畅 360P"},
					"durl": []map[string]any{
						{"url": "https://cdn1.example/v.mp4", "backup_url": []string{"https://cdn2.example/v.mp4"}, "length": 754000},
					},
				},
			})
		case "/x/v2/reply/wbi/main":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"cursor": map[string]any{
						"all_count":        120,
						"is_end":           true,
						"pagination_reply": map[string]any{"next_offset": ""},
					},
					"replies": []map[string]any{
						{
							"rpid": 77, "mid": 9, "ctime": 1700000100, "like": 42, "rcount": 3,
							"member":        map[string]any{"uname": "评论者", "avatar": "http://i0.hdslb.com/a.jpg"},
							"content":       map[string]any{"message": "太强了"},
							"reply_control": map[string]any{"location": "IP属地：上海"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client()})
	c.backoffFn = func(context.Context, int) error { return nil }

	pop, more, err := c.Popular(context.Background(), 1)
	if err != nil || !more || len(pop) != 1 || popCalls.Load() != 2 {
		t.Fatalf("Popular retry = (%d, more=%v, calls=%d, err=%v)", len(pop), more, popCalls.Load(), err)
	}

	reg, more, err := c.RegionFeed(context.Background(), 1020, 1)
	if err != nil || !more || len(reg) != 1 || reg[0].Cover != "https://i0.hdslb.com/bfs/archive/food.jpg" || reg[0].Owner.Name != "厨师乙" {
		t.Fatalf("RegionFeed page 1 = %+v, more=%v, err=%v", reg, more, err)
	}
	regEnd, moreEnd, err := c.RegionFeed(context.Background(), 1020, 2)
	if err != nil || moreEnd || len(regEnd) != 0 {
		t.Fatalf("RegionFeed 62013 end = (%+v, more=%v, err=%v)", regEnd, moreEnd, err)
	}

	sr, smore, err := c.Search(context.Background(), "Go", 1)
	if err != nil || !smore || len(sr) != 1 {
		t.Fatalf("Search = (%+v, more=%v, err=%v)", sr, smore, err)
	}
	if sr[0].Title != "Go & 原生开发" || sr[0].Cover != "https://i0.hdslb.com/bfs/archive/go.jpg" || sr[0].Duration != 12*time.Minute+34*time.Second {
		t.Fatalf("Search parsed item = %+v", sr[0])
	}

	pb, err := c.PlayURL(context.Background(), "BV1cc411c7m3", 10, 80)
	if err != nil || pb.URL != "https://cdn1.example/v.mp4" || len(pb.BackupURLs) != 1 || pb.Quality != 64 {
		t.Fatalf("PlayURL = %+v, err=%v", pb, err)
	}
	if pb.MediaHeaders["Referer"] == "" || pb.MediaHeaders["User-Agent"] == "" {
		t.Fatalf("PlayURL missing headers: %+v", pb.MediaHeaders)
	}

	cp, err := c.Comments(context.Background(), 3, "", 3)
	if err != nil || len(cp.Items) != 1 || !cp.GuestLimited || cp.Items[0].Location != "上海" {
		t.Fatalf("Comments = %+v, err=%v", cp, err)
	}
}

func encodeTestDanmakuElem(id int64, progressMs, mode int32, color uint32, text string) []byte {
	var b []byte
	putVarint := func(field int, val uint64) {
		b = binary.AppendUvarint(b, uint64(field<<3))
		b = binary.AppendUvarint(b, val)
	}
	putBytes := func(field int, s string) {
		b = binary.AppendUvarint(b, uint64(field<<3|2))
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	putVarint(1, uint64(id))
	putVarint(2, uint64(progressMs))
	putVarint(3, uint64(mode))
	putVarint(5, uint64(color))
	putBytes(7, text)
	return b
}

func TestParseDanmakuSeg(t *testing.T) {
	e1 := encodeTestDanmakuElem(1001, 4500, 1, 0xFB7299, "前方高能")
	e2 := encodeTestDanmakuElem(1002, 12000, 6, 255255255, "哈哈哈")
	var wire []byte
	for _, e := range [][]byte{e1, e2} {
		wire = binary.AppendUvarint(wire, uint64(1<<3|2))
		wire = binary.AppendUvarint(wire, uint64(len(e)))
		wire = append(wire, e...)
	}
	got := ParseDanmakuSeg(wire, 100)
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].Text != "前方高能" || got[0].At != 4500*time.Millisecond || got[0].Color != 0xFB7299 {
		t.Fatalf("dm[0] = %+v", got[0])
	}
	if got[1].Mode != 1 || got[1].Color != 0xFFFFFF {
		t.Fatalf("dm[1] normalization failed: %+v", got[1])
	}
	// Truncated trailing bytes must return already-parsed entries without panicking.
	trunc := append(append([]byte(nil), wire...), 0x0a, 0x40, 0x01)
	if partial := ParseDanmakuSeg(trunc, 100); len(partial) != 2 {
		t.Fatalf("truncated parse len = %d, want 2", len(partial))
	}
}

func TestExtractBVIDAndResizeURL(t *testing.T) {
	if got := ExtractBVID("https://www.bilibili.com/video/BV1nVs16tESg/?spm_id_from=333"); got != "BV1nVs16tESg" {
		t.Fatalf("ExtractBVID URL = %q", got)
	}
	if got := ExtractBVID("bv1nVs16tESg"); got != "BV1nVs16tESg" {
		t.Fatalf("ExtractBVID case = %q", got)
	}
	if got := ExtractBVID("golang 教程"); got != "" {
		t.Fatalf("ExtractBVID plain query = %q, want empty", got)
	}
	if got := ResizeImageURL("http://i0.hdslb.com/bfs/archive/test.jpg", 672, 378); got != "https://i0.hdslb.com/bfs/archive/test.jpg@672w_378h_1c.jpg" {
		t.Fatalf("ResizeImageURL = %q", got)
	}
}

func TestLiveBiliSmoke(t *testing.T) {
	if os.Getenv("BILI_LIVE_TEST") != "1" {
		t.Skip("set BILI_LIVE_TEST=1 to run live Bilibili smoke check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := New(Config{ProfileDir: t.TempDir(), Direct: true})

	rcmd, err := c.Recommend(ctx, 1)
	if err != nil || len(rcmd) == 0 {
		t.Fatalf("Recommend failed: len=%d err=%v", len(rcmd), err)
	}
	t.Logf("Recommend: %d items, [0]=%s %q", len(rcmd), rcmd[0].BVID, rcmd[0].Title)

	reg, more, err := c.RegionFeed(ctx, 1020, 1)
	if err != nil || len(reg) == 0 {
		t.Fatalf("RegionFeed(1020) failed: len=%d more=%v err=%v", len(reg), more, err)
	}
	t.Logf("RegionFeed(美食 1020): %d items, more=%v, cover=%v owner=%q", len(reg), more, reg[0].Cover != "", reg[0].Owner.Name)

	pop, pmore, err := c.Popular(ctx, 1)
	if err != nil || len(pop) == 0 {
		t.Fatalf("Popular failed: len=%d err=%v", len(pop), err)
	}
	t.Logf("Popular: %d items, more=%v", len(pop), pmore)

	rk, err := c.Ranking(ctx, 0)
	if err != nil || len(rk) == 0 {
		t.Fatalf("Ranking failed: len=%d err=%v", len(rk), err)
	}
	t.Logf("Ranking(全站): %d items", len(rk))

	hot, err := c.HotSearch(ctx)
	if err != nil || len(hot) == 0 {
		t.Fatalf("HotSearch failed: len=%d err=%v", len(hot), err)
	}
	t.Logf("HotSearch: %d words, [0]=%q", len(hot), hot[0].ShowName)

	sug, err := c.Suggest(ctx, "golang")
	if err != nil || len(sug) == 0 {
		t.Fatalf("Suggest failed: len=%d err=%v", len(sug), err)
	}
	t.Logf("Suggest: %d terms, [0]=%q", len(sug), sug[0])

	sr, smore, err := c.Search(ctx, "golang", 1)
	if err != nil || len(sr) == 0 {
		t.Fatalf("Search failed: len=%d err=%v", len(sr), err)
	}
	t.Logf("Search: %d items, more=%v, [0]=%s dur=%v", len(sr), smore, sr[0].BVID, sr[0].Duration)

	v := pop[0]
	det, err := c.VideoDetail(ctx, v.BVID)
	if err != nil || det.CID == 0 {
		t.Fatalf("VideoDetail failed: err=%v", err)
	}
	t.Logf("VideoDetail(%s): pages=%d hasSeason=%v", det.BVID, len(det.Pages), det.Season != nil)

	pb, err := c.PlayURL(ctx, det.BVID, det.CID, 64)
	if err != nil || pb.URL == "" {
		t.Fatalf("PlayURL failed: err=%v", err)
	}
	t.Logf("PlayURL(%s): qn=%d (%s) backups=%d dur=%v", det.BVID, pb.Quality, pb.QualityLabel, len(pb.BackupURLs), pb.Duration)

	dm, err := c.Danmaku(ctx, det.CID, det.Duration)
	if err != nil {
		t.Fatalf("Danmaku failed: err=%v", err)
	}
	t.Logf("Danmaku: %d bullets", len(dm))

	cm, err := c.Comments(ctx, det.AID, "", 3)
	if err != nil {
		t.Fatalf("Comments failed: err=%v", err)
	}
	t.Logf("Comments: %d items, total=%d, guestLimited=%v", len(cm.Items), cm.Total, cm.GuestLimited)

	rel, err := c.Related(ctx, det.BVID)
	if err != nil || len(rel) == 0 {
		t.Fatalf("Related failed: len=%d err=%v", len(rel), err)
	}
	t.Logf("Related: %d items", len(rel))

	imgBytes, err := c.FetchImage(ctx, ResizeImageURL(v.Cover, 672, 378))
	if err != nil || len(imgBytes) < 1000 {
		t.Fatalf("FetchImage failed: bytes=%d err=%v", len(imgBytes), err)
	}
	t.Logf("FetchImage(@672w_378h_1c.jpg): %d bytes", len(imgBytes))
}

// A busy long video's bullet comments come from every six minutes of it, not
// only from the first ones until some total fills up: the last segment's
// still show near the end.
func TestDanmakuCoversWholeLongVideo(t *testing.T) {
	const segs, perSeg = 19, 2000 // 1:53:02 of a popular upload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx, _ := strconv.Atoi(r.URL.Query().Get("segment_index"))
		var wire []byte
		for i := range perSeg {
			at := (idx-1)*dmSegmentSeconds*1000 + i*dmSegmentSeconds*1000/perSeg
			e := encodeTestDanmakuElem(int64(idx*perSeg+i), int32(at), 1, 0xFFFFFF, "弹幕")
			wire = binary.AppendUvarint(wire, uint64(1<<3|2))
			wire = binary.AppendUvarint(wire, uint64(len(e)))
			wire = append(wire, e...)
		}
		w.Write(wire)
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client()})
	got, err := c.Danmaku(context.Background(), 42, time.Hour+53*time.Minute+2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != segs*perSeg {
		t.Fatalf("got %d, want all %d", len(got), segs*perSeg)
	}
	if last := got[len(got)-1].At; last < 108*time.Minute {
		t.Fatalf("latest comment at %v, none in the last segment", last)
	}
}

// The words Bilibili links in a comment come out as their own runs: one it
// links to its search as a search, one naming a video as a link to it.
func TestCommentJumpWords(t *testing.T) {
	var r rawReply
	if err := json.Unmarshal([]byte(`{"rpid":1,"mid":2,"member":{"uname":"甲"},"content":{
		"message":"原神的新视频 BV1Lk0000009 好看",
		"jump_url":{"原神":{"pc_url":"","extra":{"is_word_search":true}},"BV1Lk0000009":{"pc_url":"https://www.bilibili.com/video/BV1Lk0000009"}}}}`), &r); err != nil {
		t.Fatal(err)
	}
	segs := r.toComment().Segments
	var got []string
	for _, s := range segs {
		got = append(got, fmt.Sprintf("%d:%s:%s", s.Kind, s.Text, s.URL))
	}
	want := []string{
		fmt.Sprintf("%d:原神:", SegmentSearch),
		fmt.Sprintf("%d:的新视频 :", SegmentText),
		fmt.Sprintf("%d:BV1Lk0000009:https://www.bilibili.com/video/BV1Lk0000009", SegmentURL),
		fmt.Sprintf("%d: 好看:", SegmentText),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("segments\n got %q\nwant %q", got, want)
	}
}
