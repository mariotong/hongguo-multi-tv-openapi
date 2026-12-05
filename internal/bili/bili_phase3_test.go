package bili

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/coder/websocket"
)

func TestDynamicHistoryFavWatchLaterAndSpace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":77,"uname":"小明","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/polymer/web-dynamic/v1/feed/all":
			_, _ = w.Write([]byte(`{"code":0,"data":{"has_more":true,"offset":"off_2","items":[{"type":"DYNAMIC_TYPE_AV","modules":{"module_author":{"mid":99,"name":"影视飓风","face":"http://i0.hdslb.com/a.jpg","pub_ts":1735000000},"module_dynamic":{"major":{"archive":{"aid":"500","bvid":"BV1dyn000001","title":"动态新片","cover":"http://i0.hdslb.com/c.jpg","duration_text":"12:34","stat":{"play":"15.2万","danmaku":"1.2万"}}}}}}]}}`))
		case "/x/web-interface/history/cursor":
			_, _ = w.Write([]byte(`{"code":0,"data":{"cursor":{"max":900,"view_at":1735000000,"ps":20},"list":[{"title":"历史视频","cover":"http://i0.hdslb.com/h.jpg","duration":300,"progress":125,"view_at":1735000000,"author_name":"UP甲","author_mid":88,"history":{"oid":600,"bvid":"BV1his000001","cid":6001,"part":"P1"}}]}}`))
		case "/x/v3/fav/resource/list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"has_more":false,"medias":[{"id":700,"bvid":"BV1fav000001","title":"收藏视频","cover":"http://i0.hdslb.com/f.jpg","duration":180,"pubtime":1735000000,"upper":{"mid":88,"name":"UP甲"},"cnt_info":{"play":9000,"danmaku":50,"collect":100}}]}}`))
		case "/x/v2/history/toview":
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"aid":800,"bvid":"BV1wl0000001","cid":8001,"title":"稍后再看视频","pic":"http://i0.hdslb.com/w.jpg","duration":90,"owner":{"mid":88,"name":"UP甲"}}]}}`))
		case "/x/v2/history/toview/add", "/x/v2/history/toview/del":
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/x/web-interface/card":
			_, _ = w.Write([]byte(`{"code":0,"data":{"card":{"mid":"99","name":"影视飓风","face":"http://i0.hdslb.com/a.jpg","sign":"无限进步","attention":10,"fans":19000000,"level_info":{"current_level":6},"vip":{"status":1,"label":{"text":"年度大会员"}}},"archive_count":500,"follower":19000000,"like_num":130000000,"following":true}}`))
		case "/x/relation":
			_, _ = w.Write([]byte(`{"code":0,"data":{"attribute":2}}`))
		case "/x/space/wbi/arc/search":
			if !strings.Contains(r.Header.Get("Cookie"), "SESSDATA=") {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":{"vlist":[{"aid":901,"bvid":"BV1spc000001","title":"空间视频1","pic":"http://i0.hdslb.com/s.jpg","author":"影视飓风","mid":99,"length":"05:20","created":1735000000,"play":50000,"video_review":200}]},"page":{"pn":1,"ps":20,"count":1}}}`))
		case "/x/space/top/arc":
			_, _ = w.Write([]byte(`{"code":0,"data":{"aid":902,"bvid":"BV1top000001","title":"置顶视频","pic":"http://i0.hdslb.com/t.jpg","duration":120,"owner":{"mid":99,"name":"影视飓风"}}}`))
		case "/x/polymer/web-space/home/seasons_series":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items_lists":{"seasons_list":[],"series_list":[]}}}`))
		case "/x/web-interface/wbi/search/type":
			switch r.URL.Query().Get("search_type") {
			case "bili_user":
				_, _ = w.Write([]byte(`{"code":0,"data":{"numPages":1,"result":[{"mid":99,"uname":"<em>影视飓风</em>","upic":"//i0.hdslb.com/u.jpg","usign":"无限进步","fans":19000000,"videos":500,"level":6}]}}`))
			case "video":
				_, _ = w.Write([]byte(`{"code":0,"data":{"numPages":1,"result":[]}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL})
	c.backoffFn = func(context.Context, int) error { return nil }

	// Guest UP Space gracefully falls back to pinned/public archives on HTTP 412.
	prof, err := c.SpaceProfile(ctx, 99)
	if err != nil || prof.Name != "影视飓风" || prof.Fans != 19000000 {
		t.Fatalf("SpaceProfile: %+v err=%v", prof, err)
	}
	fbItems, _, isFB, err := c.SpaceVideos(ctx, 99, 1, "pubdate", "影视飓风")
	if err != nil || !isFB || len(fbItems) != 1 || fbItems[0].BVID != "BV1top000001" {
		t.Fatalf("guest SpaceVideos fallback: items=%+v fb=%v err=%v", fbItems, isFB, err)
	}

	// Sign in and verify Dynamic, History, FavResources, WatchLater, SpaceVideos, SearchUsers.
	c.SetSession(Session{SESSDATA: "S1", BiliJCT: "J1", Account: Account{MID: 77}})
	dyn, err := c.DynamicVideos(ctx, "")
	if err != nil || len(dyn.Items) != 1 || dyn.Items[0].Stat.View != 152000 || !dyn.HasMore || dyn.NextOffset != "off_2" {
		t.Fatalf("DynamicVideos: %+v err=%v", dyn, err)
	}
	hist, err := c.History(ctx, HistoryCursor{})
	if err != nil || len(hist.Items) != 1 || hist.Items[0].Progress != 125*time.Second || !hist.HasMore {
		t.Fatalf("History: %+v err=%v", hist, err)
	}
	favs, more, err := c.FavResources(ctx, 501, 1)
	if err != nil || len(favs) != 1 || more {
		t.Fatalf("FavResources: %+v more=%v err=%v", favs, more, err)
	}
	wl, err := c.WatchLater(ctx)
	if err != nil || len(wl) != 1 || wl[0].BVID != "BV1wl0000001" {
		t.Fatalf("WatchLater: %+v err=%v", wl, err)
	}
	if err := c.AddWatchLater(ctx, "BV1wl0000001"); err != nil {
		t.Fatalf("AddWatchLater: %v", err)
	}
	if err := c.RemoveWatchLater(ctx, 800); err != nil {
		t.Fatalf("RemoveWatchLater: %v", err)
	}
	spVids, _, isFB2, err := c.SpaceVideos(ctx, 99, 1, "pubdate", "影视飓风")
	if err != nil || isFB2 || len(spVids) != 1 || spVids[0].BVID != "BV1spc000001" {
		t.Fatalf("authed SpaceVideos: %+v fb=%v err=%v", spVids, isFB2, err)
	}
	users, _, err := c.SearchUsers(ctx, "影视飓风", 1)
	if err != nil || len(users) != 1 || users[0].Name != "影视飓风" {
		t.Fatalf("SearchUsers: %+v err=%v", users, err)
	}
}

func TestPGCAndLiveAPIs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":-101,"data":{"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/pgc/season/index/result":
			_, _ = w.Write([]byte(`{"code":0,"data":{"has_next":1,"list":[{"season_id":47836,"media_id":100,"title":"测试番剧","cover":"http://i0.hdslb.com/b.jpg","badge":"大会员","index_show":"全12话","score":"9.8"}]}}`))
		case "/pgc/view/web/season":
			_, _ = w.Write([]byte(`{"code":0,"result":{"season_id":47836,"title":"测试番剧","cover":"http://i0.hdslb.com/b.jpg","evaluate":"精彩剧情","rating":{"score":9.8},"areas":[{"name":"日本"}],"new_ep":{"desc":"全12话"},"episodes":[{"id":826497,"aid":101,"cid":202,"bvid":"BV1pgc000001","title":"1","long_title":"第一话","duration":1440000,"badge":""}]}}`))
		case "/pgc/player/web/v2/playurl":
			_, _ = w.Write([]byte(`{"code":0,"result":{"video_info":{"quality":64,"timelength":1440000,"accept_quality":[64,32],"accept_description":["720P","480P"],"durl":[{"url":"https://upos-sz-mirrorcos.bilivideo.com/pgc.mp4","length":1440000}]}}}`))
		case "/x/web-interface/wbi/search/type":
			switch r.URL.Query().Get("search_type") {
			case "media_bangumi":
				_, _ = w.Write([]byte(`{"code":0,"data":{"numPages":1,"result":[{"season_id":10,"title":"<em>番剧</em>A","cover":"//i0.hdslb.com/1.jpg","season_type_name":"番剧"}]}}`))
			case "media_ft":
				_, _ = w.Write([]byte(`{"code":0,"data":{"numPages":1,"result":[{"season_id":20,"title":"纪录片B","cover":"//i0.hdslb.com/2.jpg","season_type_name":"纪录片"},{"season_id":10,"title":"重复番剧A"}]}}`))
			case "live_room":
				_, _ = w.Write([]byte(`{"code":0,"data":{"numPages":1,"result":[{"roomid":22174141,"uid":55,"title":"<em>LOL</em>解说","uname":"主播A","uface":"//i0.hdslb.com/f.jpg","user_cover":"//i0.hdslb.com/c.jpg","cate_name":"英雄联盟","online":8888,"live_status":1}]}}`))
			}
		case "/xlive/web-interface/v1/webMain/getList":
			_, _ = w.Write([]byte(`{"code":0,"data":{"recommend_room_list":[{"roomid":1001,"uid":10,"uname":"主播1","title":"直播间1","cover":"http://i0.hdslb.com/l1.jpg","online":5000,"area_v2_name":"网游"}],"ranking_list":[{"roomid":1002,"uid":11,"uname":"主播2","title":"直播间2","cover":"http://i0.hdslb.com/l2.jpg","online":9000}]}}`))
		case "/room/v1/Room/get_info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":1001,"uid":10,"title":"直播间1详情","online":5555,"live_status":1,"area_name":"网游"}}`))
		case "/xlive/web-room/v2/index/getRoomPlayInfo":
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":1001,"live_status":1,"playurl_info":{"playurl":{"g_qn_desc":[{"qn":10000,"desc":"原画"},{"qn":250,"desc":"超清"}],"stream":[{"protocol_name":"http_stream","format":[{"format_name":"flv","codec":[{"codec_name":"avc","current_qn":250,"accept_qn":[10000,250],"base_url":"/live.flv","url_info":[{"host":"https://flv.example","extra":"?a=1"}]}]}]},{"protocol_name":"http_hls","format":[{"format_name":"ts","codec":[{"codec_name":"avc","current_qn":250,"accept_qn":[10000,250],"base_url":"/live.m3u8","url_info":[{"host":"https://hls.example","extra":"?b=2"}]}]}]}]}}}}`))
		case "/xlive/web-room/v1/index/getDanmuInfo":
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"DM_TOKEN_XYZ","host_list":[{"host":"chat.example","wss_port":2245}]}}`))
		case "/msg/send":
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL, LiveBaseURL: srv.URL})

	// PGC index, search merge (bangumi + ft deduped), detail, and playurl
	pgcs, more, err := c.PGCIndex(ctx, 1, 1)
	if err != nil || len(pgcs) != 1 || !more || pgcs[0].SeasonID != 47836 {
		t.Fatalf("PGCIndex: %+v more=%v err=%v", pgcs, more, err)
	}
	merged, _, err := c.SearchPGC(ctx, "测试", 1)
	if err != nil || len(merged) != 2 {
		t.Fatalf("SearchPGC expected 2 deduplicated seasons (bangumi+ft), got %+v err=%v", merged, err)
	}
	det, err := c.PGCSeasonDetail(ctx, 47836, 0)
	if err != nil || len(det.Episodes) != 1 || det.Episodes[0].EPID != 826497 {
		t.Fatalf("PGCSeasonDetail: %+v err=%v", det, err)
	}
	ppb, err := c.PGCPlayURL(ctx, 826497, 202, 64)
	if err != nil || !strings.Contains(ppb.URL, "pgc.mp4") {
		t.Fatalf("PGCPlayURL: %+v err=%v", ppb, err)
	}

	// Live lobby, search, room info, HLS-TS preference, danmuInfo, send
	rooms, _, err := c.LiveRecommend(ctx, 1)
	if err != nil || len(rooms) != 2 {
		t.Fatalf("LiveRecommend: %+v err=%v", rooms, err)
	}
	sRooms, _, err := c.SearchLive(ctx, "LOL", 1)
	if err != nil || len(sRooms) != 1 || sRooms[0].Title != "LOL解说" {
		t.Fatalf("SearchLive: %+v err=%v", sRooms, err)
	}
	ri, err := c.LiveRoomInfo(ctx, 1001)
	if err != nil || ri.Online != 5555 {
		t.Fatalf("LiveRoomInfo: %+v err=%v", ri, err)
	}
	lpb, err := c.LivePlayURL(ctx, 1001, 250)
	if err != nil || len(lpb.URLs) == 0 || !strings.HasPrefix(lpb.URLs[0], "https://hls.example/live.m3u8") {
		t.Fatalf("expected http_hls+ts+avc selected over flv, got %+v err=%v", lpb, err)
	}
	di, err := c.LiveDanmuInfo(ctx, 1001)
	if err != nil || di.Token != "DM_TOKEN_XYZ" || len(di.Hosts) != 1 || di.Hosts[0].WSSPort != 2245 {
		t.Fatalf("LiveDanmuInfo: %+v err=%v", di, err)
	}
	c.SetSession(Session{SESSDATA: "S", BiliJCT: "J"})
	if err := c.SendLiveDanmaku(ctx, 1001, "666"); err != nil {
		t.Fatalf("SendLiveDanmaku: %v", err)
	}
}

func TestLiveWSBinaryProtocolZlibAndBrotli(t *testing.T) {
	dmJSON, _ := json.Marshal(map[string]any{
		"cmd": "DANMU_MSG:4:0:2:2:2:0",
		"info": []any{
			[]any{0, 1, 25, 0xFF6699},
			"233333",
			[]any{12345, "观众甲"},
		},
	})
	scJSON, _ := json.Marshal(map[string]any{
		"cmd": "SUPER_CHAT_MESSAGE",
		"data": map[string]any{
			"message":   "主播加油",
			"price":     50,
			"user_info": map[string]any{"uname": "土豪乙"},
		},
	})
	giftJSON, _ := json.Marshal(map[string]any{
		"cmd":  "SEND_GIFT",
		"data": map[string]any{"uname": "粉丝丙", "giftName": "小花花", "num": 3},
	})

	innerBatch := append(encodeLivePacket(liveProtoJSON, liveOpCommand, dmJSON), encodeLivePacket(liveProtoJSON, liveOpCommand, scJSON)...)

	// 1. Test ProtoVer=2 (zlib) nested batch
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write(innerBatch)
	_ = zw.Close()
	zFrames, err := decodeLiveFrames(encodeLivePacket(liveProtoZlib, liveOpCommand, zbuf.Bytes()))
	if err != nil || len(zFrames) != 2 {
		t.Fatalf("zlib decodeLiveFrames: len=%d err=%v", len(zFrames), err)
	}
	ev0, ok0 := parseLiveCommand(zFrames[0].body)
	ev1, ok1 := parseLiveCommand(zFrames[1].body)
	if !ok0 || ev0.Kind != LiveEventDanmaku || ev0.User != "观众甲" || ev0.Text != "233333" || ev0.Color != 0xFF6699 {
		t.Fatalf("unexpected danmaku event: %+v ok=%v", ev0, ok0)
	}
	if !ok1 || ev1.Kind != LiveEventSuperChat || ev1.User != "土豪乙" || ev1.PriceCNY != 50 {
		t.Fatalf("unexpected SC event: %+v ok=%v", ev1, ok1)
	}

	// 2. Test ProtoVer=3 (brotli) nested batch
	var bbuf bytes.Buffer
	bw := brotli.NewWriter(&bbuf)
	_, _ = bw.Write(encodeLivePacket(liveProtoJSON, liveOpCommand, giftJSON))
	_ = bw.Close()
	bFrames, err := decodeLiveFrames(encodeLivePacket(liveProtoBrotli, liveOpCommand, bbuf.Bytes()))
	if err != nil || len(bFrames) != 1 {
		t.Fatalf("brotli decodeLiveFrames: len=%d err=%v", len(bFrames), err)
	}
	ev2, ok2 := parseLiveCommand(bFrames[0].body)
	if !ok2 || ev2.Kind != LiveEventGift || ev2.GiftName != "小花花" || ev2.GiftNum != 3 {
		t.Fatalf("unexpected gift event: %+v ok=%v", ev2, ok2)
	}

	// 3. Test end-to-end WebSocket handshake + popularity + brotli command over local WS server
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		// Expect op=7 auth packet
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		frames, _ := decodeLiveFrames(data)
		if len(frames) != 1 || frames[0].op != liveOpAuth {
			return
		}
		popBody := make([]byte, 4)
		binary.BigEndian.PutUint32(popBody, 98765)
		_ = conn.Write(r.Context(), websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpHeartbeatReply, popBody))
		_ = conn.Write(r.Context(), websocket.MessageBinary, encodeLivePacket(liveProtoBrotli, liveOpCommand, bbuf.Bytes()))
		time.Sleep(100 * time.Millisecond)
	}))
	defer wsSrv.Close()

	// Exercise real websocket client framing using wsSrv directly
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial test WS: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := conn.Write(ctx, websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpAuth, []byte(`{"roomid":1}`))); err != nil {
		t.Fatalf("Write auth: %v", err)
	}
	var gotPop uint32
	var gotGift bool
	for range 2 {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		fs, _ := decodeLiveFrames(msg)
		for _, f := range fs {
			if f.op == liveOpHeartbeatReply && len(f.body) >= 4 {
				gotPop = binary.BigEndian.Uint32(f.body[:4])
			} else if f.op == liveOpCommand {
				if ev, ok := parseLiveCommand(f.body); ok && ev.Kind == LiveEventGift {
					gotGift = true
				}
			}
		}
	}
	if gotPop != 98765 || !gotGift {
		t.Fatalf("WS roundtrip failed: pop=%d gift=%v", gotPop, gotGift)
	}
}

// TestLiveBiliPhase3Smoke runs live checks against real Bilibili Live, PGC, and
// UP Space APIs (including real live WebSocket connection!) when BILI_LIVE_TEST=1.
func TestLiveBiliPhase3Smoke(t *testing.T) {
	if os.Getenv("BILI_LIVE_TEST") == "" {
		t.Skip("set BILI_LIVE_TEST=1 to run live Bilibili Phase 3 smoke test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	c := New(Config{ProfileDir: t.TempDir(), Direct: true})

	// 1. Live lobby + playInfo (HLS-TS) + live WS danmaku connection!
	rooms, _, err := c.LiveRecommend(ctx, 1)
	if err != nil || len(rooms) == 0 {
		t.Fatalf("LiveRecommend: len=%d err=%v", len(rooms), err)
	}
	t.Logf("LiveRecommend: %d rooms, [0]=%d %q (%s)", len(rooms), rooms[0].RoomID, rooms[0].Title, rooms[0].UName)

	var lpb LivePlayback
	var liveRoom LiveRoom
	for _, r := range rooms[:min(5, len(rooms))] {
		pb, perr := c.LivePlayURL(ctx, r.RoomID, 250)
		if perr == nil && len(pb.URLs) > 0 {
			lpb = pb
			liveRoom = r
			break
		}
	}
	if len(lpb.URLs) == 0 {
		t.Fatal("failed to resolve any live room HLS URL")
	}
	t.Logf("LivePlayURL(%d): qn=%d (%s) url=%s", liveRoom.RoomID, lpb.Quality, lpb.QualityLabel, lpb.URLs[0][:min(70, len(lpb.URLs[0]))])

	var (
		mu       sync.Mutex
		evCount  int
		gotReady = make(chan struct{}, 1)
	)
	stopWS, err := c.LiveConnect(ctx, liveRoom.RoomID, func(ev LiveEvent) {
		mu.Lock()
		evCount++
		n := evCount
		mu.Unlock()
		if n == 1 {
			select {
			case gotReady <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		t.Fatalf("LiveConnect(%d): %v", liveRoom.RoomID, err)
	}
	select {
	case <-gotReady:
	case <-time.After(6 * time.Second):
	}
	stopWS()
	mu.Lock()
	t.Logf("LiveConnect(%d): WS connected cleanly, received %d events within 6s", liveRoom.RoomID, evCount)
	mu.Unlock()

	// 2. PGC index + season detail + PGC playurl
	pgcs, _, err := c.PGCIndex(ctx, 1, 1)
	if err != nil || len(pgcs) == 0 {
		t.Fatalf("PGCIndex: len=%d err=%v", len(pgcs), err)
	}
	det, err := c.PGCSeasonDetail(ctx, pgcs[0].SeasonID, 0)
	if err != nil || len(det.Episodes) == 0 {
		t.Fatalf("PGCSeasonDetail(%d): eps=%d err=%v", pgcs[0].SeasonID, len(det.Episodes), err)
	}
	t.Logf("PGCSeasonDetail(%d): %q eps=%d", det.SeasonID, det.Title, len(det.Episodes))

	// 3. UP Space profile + guest fallback
	prof, err := c.SpaceProfile(ctx, 946974)
	if err != nil || prof.Name == "" {
		t.Fatalf("SpaceProfile(946974): %+v err=%v", prof, err)
	}
	vids, _, fb, err := c.SpaceVideos(ctx, 946974, 1, "pubdate", prof.Name)
	if err != nil {
		t.Fatalf("SpaceVideos(946974): err=%v", err)
	}
	t.Logf("SpaceProfile(946974): %q fans=%d videos=%d guestFallback=%v", prof.Name, prof.Fans, len(vids), fb)
}

func TestDynamicStringPubTSAndFlexJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":"77","uname":"Margma","vipStatus":0,"vip":{"status":1,"type":2,"label":{"text":"年度大会员"}},"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/polymer/web-dynamic/v1/feed/all":
			// Reproduces exact production bug: pub_ts returned as JSON string & empty string!
			_, _ = w.Write([]byte(`{"code":0,"data":{"has_more":false,"offset":"off1","items":[
				{"type":"DYNAMIC_TYPE_AV","modules":{
					"module_author":{"mid":"946974","name":"影视飓风","face":"//i0.hdslb.com/a.jpg","pub_ts":"1735000000","pub_time":"2小时前"},
					"module_dynamic":{"major":{"archive":{"aid":"9001","bvid":"BV1dynstr001","title":"字符串时间戳动态","cover":"//i0.hdslb.com/c.jpg","duration_text":"10:05","stat":{"play":"12.5万","danmaku":"500"}}}}
				}},
				{"type":"DYNAMIC_TYPE_AV","modules":{
					"module_author":{"mid":946975,"name":"二号UP","face":"//i0.hdslb.com/b.jpg","pub_ts":"","pub_time":"昨天"},
					"module_dynamic":{"major":{"ugc_season":{"aid":9002,"bvid":"BV1dynstr002","title":"合集更新动态","cover":"//i0.hdslb.com/c2.jpg","duration_text":"05:00","stat":{"play":"3200","danmaku":"12"}}}}
				}}
			]}}`))
		case "/x/space/wbi/arc/search":
			// Bilibili returns "--" for play on charging/new videos!
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":{"vlist":[
				{"aid":"111","bvid":"BV1chg000001","title":"充电专属视频","pic":"//i0.hdslb.com/p.jpg","author":"UP","mid":"946974","length":"08:30","created":"1735000000","play":"--","video_review":"10","comment":5}
			]},"page":{"pn":1,"ps":20,"count":1}}}`))
		case "/x/web-interface/history/cursor":
			_, _ = w.Write([]byte(`{"code":0,"data":{"cursor":{"max":"100","view_at":"1735000000","business":"pgc"},"list":[
				{"title":"凡人修仙传","show_title":"第1话 凡人风起天南1重制版","cover":"//i0.hdslb.com/f.jpg","kid":"28747","duration":"1203","progress":"300","view_at":"1735000000","badge":"国创","history":{"oid":"28747","epid":"733316","cid":"1022370693","business":"pgc"}}
			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client()})
	c.SetSession(Session{SESSDATA: "s", BiliJCT: "j", DedeUserID: "77"})

	acc, ok, err := c.NavAccount(context.Background())
	if err != nil || !ok || !acc.IsVIP() || acc.VIPLabel != "年度大会员" {
		t.Fatalf("NavAccount VIP nested fallback failed: acc=%+v ok=%v err=%v", acc, ok, err)
	}

	dyn, err := c.DynamicVideos(context.Background(), "")
	if err != nil || len(dyn.Items) != 2 {
		t.Fatalf("DynamicVideos(string pub_ts): len=%d err=%v", len(dyn.Items), err)
	}
	if dyn.Items[0].PubDate.Unix() != 1735000000 || dyn.Items[0].Owner.MID != 946974 {
		t.Fatalf("unexpected dyn[0]: %+v", dyn.Items[0])
	}
	if dyn.Items[1].BVID != "BV1dynstr002" || dyn.Items[1].PubText != "昨天" {
		t.Fatalf("unexpected dyn[1]: %+v", dyn.Items[1])
	}

	sv, _, _, err := c.SpaceVideos(context.Background(), 946974, 1, "pubdate", "UP")
	if err != nil || len(sv) != 1 || sv[0].Stat.View != 0 || sv[0].Stat.Danmaku != 10 {
		t.Fatalf("SpaceVideos(play=--): sv=%+v err=%v", sv, err)
	}

	hist, err := c.History(context.Background(), HistoryCursor{})
	if err != nil || len(hist.Items) != 1 || hist.Items[0].Business != "pgc" || hist.Items[0].SeasonID != 28747 || hist.Items[0].EPID != 733316 {
		t.Fatalf("History(pgc): %+v err=%v", hist, err)
	}
}

func TestPlayURLAutoCapsSDRAndBuildsFallbacks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pgc/player/web/v2/playurl":
			// Mirrors real VIP 凡人修仙传 EP1: 125 HDR + 120 4K (hev1 & avc1) + 112 1080P+ (SegmentBase camelCase indexRange!) + durls fallback
			_, _ = w.Write([]byte(`{"code":0,"result":{"video_info":{
				"quality":125,"timelength":1203000,
				"accept_quality":[125,120,112,80],
				"accept_description":["真彩 HDR","超清 4K","高清 1080P+","高清 1080P"],
				"durls":[{"quality":80,"durl":[{"url":"https://upos.bilivideo.com/fallback80.mp4","length":1203000}]}],
				"dash":{
					"duration":1203,
					"video":[
						{"id":125,"baseUrl":"https://upos.bilivideo.com/hdr125.m4s","bandwidth":12000000,"codecs":"hvc1.2.4.L153.90","codecid":12,"width":3840,"height":2160,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
						{"id":120,"baseUrl":"https://upos.bilivideo.com/4k_hev1.m4s","bandwidth":8000000,"codecs":"hev1.1.6.L153.90","codecid":12,"width":3840,"height":2160,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
						{"id":120,"baseUrl":"https://upos.bilivideo.com/4k_avc1.m4s","bandwidth":9000000,"codecs":"avc1.640033","codecid":7,"width":3840,"height":2160,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
						{"id":112,"baseUrl":"https://upos.bilivideo.com/1080p_avc1.m4s","bandwidth":4000000,"codecs":"avc1.640032","codecid":7,"width":1920,"height":1080,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}}
					],
					"audio":[
						{"id":30280,"baseUrl":"https://upos.bilivideo.com/a192.m4s","bandwidth":192000,"codecs":"mp4a.40.2","SegmentBase":{"Initialization":"0-600","indexRange":"601-900"}}
					]
				}
			}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client()})
	c.SetSession(Session{SESSDATA: "s", BiliJCT: "j", Account: Account{MID: 77, VIPType: 2}})

	// Auto (qn=0): must NOT pick 125 HDR; must pick 120 avc1 ahead of 120 hev1; must populate FallbackDASH + DurlURL!
	pb, err := c.PGCPlayURL(context.Background(), 733316, 1022370693, 0)
	if err != nil {
		t.Fatalf("PGCPlayURL(auto): %v", err)
	}
	if pb.Quality != 120 || pb.DASH == nil || pb.DASH.Video.Codecs != "avc1.640033" {
		t.Fatalf("expected auto to pick 120 avc1 (not 125 HDR / hev1), got qn=%d video=%+v", pb.Quality, pb.DASH)
	}
	if pb.DASH.Video.IndexRange != "1000-1500" {
		t.Fatalf("camelCase SegmentBase.indexRange not parsed: %+v", pb.DASH.Video)
	}
	if len(pb.FallbackDASH) < 2 || pb.DurlURL == "" {
		t.Fatalf("expected FallbackDASH (>=2) and DurlURL fallback, got fb=%d durl=%q", len(pb.FallbackDASH), pb.DurlURL)
	}

	// Explicit HDR request (qn=125): honors user selection while still attaching SDR fallbacks!
	pbHDR, err := c.PGCPlayURL(context.Background(), 733316, 1022370693, 125)
	if err != nil {
		t.Fatalf("PGCPlayURL(125): %v", err)
	}
	if pbHDR.Quality != 125 || pbHDR.DASH.Video.Codecs != "hvc1.2.4.L153.90" || len(pbHDR.FallbackDASH) == 0 {
		t.Fatalf("expected explicit 125 HDR + fallbacks, got qn=%d fb=%d", pbHDR.Quality, len(pbHDR.FallbackDASH))
	}
}

// Dolby (E-AC-3 / Atmos) and Hi-Res FLAC are parsed and chosen where the
// player carries them; Windows' muxed fMP4 bridge keeps to AAC.
func TestPlayURLPicksDolbyAudioWhereCarried(t *testing.T) {
	for _, c := range []struct {
		name, dolby, flac string
		want              int
	}{
		{"dolby and flac", `{"type":1,"audio":[{"id":30250,"baseUrl":"https://upos.bilivideo.com/dolby.m4s","bandwidth":448000,"codecs":"ec-3","SegmentBase":{"Initialization":"0-700","indexRange":"701-900"}}]}`,
			`{"display":true,"audio":{"id":30251,"baseUrl":"https://upos.bilivideo.com/flac.m4s","bandwidth":1500000,"codecs":"fLaC","SegmentBase":{"Initialization":"0-700","indexRange":"701-900"}}}`, 30250},
		{"flac only", `{"type":0,"audio":null}`,
			`{"display":true,"audio":{"id":30251,"baseUrl":"https://upos.bilivideo.com/flac.m4s","bandwidth":1500000,"codecs":"fLaC","SegmentBase":{"Initialization":"0-700","indexRange":"701-900"}}}`, 30251},
		{"neither", `null`, `{"display":false,"audio":null}`, 30280},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":0,"result":{"video_info":{"quality":80,"timelength":60000,"accept_quality":[80],
				"dash":{"duration":60,
					"video":[{"id":80,"baseUrl":"https://upos.bilivideo.com/v.m4s","bandwidth":3000000,"codecs":"avc1.640032","codecid":7,"width":1920,"height":1080,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}}],
					"audio":[{"id":30280,"baseUrl":"https://upos.bilivideo.com/a192.m4s","bandwidth":192000,"codecs":"mp4a.40.2","SegmentBase":{"Initialization":"0-600","indexRange":"601-900"}}],
					"dolby":` + c.dolby + `,"flac":` + c.flac + `}}}}`))
		}))
		cl := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client()})
		cl.SetSession(Session{SESSDATA: "s", BiliJCT: "j", Account: Account{MID: 77, VIPType: 2}})
		pb, err := cl.PGCPlayURL(context.Background(), 1, 2, 0)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		want := c.want
		if runtime.GOOS == "windows" {
			want = 30280
		}
		if pb.DASH == nil || pb.DASH.Audio == nil || pb.DASH.Audio.ID != want {
			t.Fatalf("%s: audio %+v, want id %d", c.name, pb.DASH, want)
		}
		for _, fb := range pb.FallbackDASH {
			if fb.Audio == nil || fb.Audio.ID != want {
				t.Fatalf("%s: a fallback plays audio %+v, want id %d", c.name, fb.Audio, want)
			}
		}
	}
}

func TestPlayURLPreferH264AutoSkipsHEVCOnly4K(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pgc/player/web/v2/playurl" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"result":{"video_info":{
			"quality":120,"timelength":120000,
			"accept_quality":[120,116,80],
			"accept_description":["超清 4K","高清 1080P60","高清 1080P"],
			"dash":{
				"duration":120,
				"video":[
					{"id":120,"baseUrl":"https://upos.bilivideo.com/4k_hvc1.m4s","bandwidth":9000000,"codecs":"hvc1.1.6.L153.90","codecid":12,"width":3840,"height":2160,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
					{"id":116,"baseUrl":"https://upos.bilivideo.com/1080p60_hvc1.m4s","bandwidth":6000000,"codecs":"hvc1.1.6.L123.90","codecid":12,"width":1920,"height":1080,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
					{"id":80,"baseUrl":"https://upos.bilivideo.com/1080p_hvc1.m4s","bandwidth":2500000,"codecs":"hvc1.1.6.L120.90","codecid":12,"width":1920,"height":1080,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}},
					{"id":80,"baseUrl":"https://upos.bilivideo.com/1080p_avc1.m4s","bandwidth":3000000,"codecs":"avc1.640032","codecid":7,"width":1920,"height":1080,"SegmentBase":{"Initialization":"0-999","indexRange":"1000-1500"}}
				],
				"audio":[
					{"id":30280,"baseUrl":"https://upos.bilivideo.com/a192.m4s","bandwidth":192000,"codecs":"mp4a.40.2","SegmentBase":{"Initialization":"0-600","indexRange":"601-900"}}
				]
			}
		}}}`))
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, HTTPClient: srv.Client(), PreferH264: true})
	c.SetSession(Session{SESSDATA: "s", BiliJCT: "j", Account: Account{MID: 77, VIPType: 2}})

	// Auto mode (qn=0) with PreferH264 must skip HEVC-only 4K/1080P60 and pick 1080P AVC.
	pbAuto, err := c.PGCPlayURL(context.Background(), 1, 2, 0)
	if err != nil {
		t.Fatalf("PGCPlayURL(auto): %v", err)
	}
	if pbAuto.DASH == nil || pbAuto.Quality != 80 || pbAuto.DASH.Video.CodecID != 7 || pbAuto.DASH.Video.Codecs != "avc1.640032" {
		t.Fatalf("PreferH264 auto should pick 1080P AVC, got qn=%d dash=%+v", pbAuto.Quality, pbAuto.DASH)
	}

	// Explicit 4K (qn=120) honors user request for 4K HEVC while keeping 1080P AVC in FallbackDASH.
	pb4K, err := c.PGCPlayURL(context.Background(), 1, 2, 120)
	if err != nil {
		t.Fatalf("PGCPlayURL(120): %v", err)
	}
	if pb4K.DASH == nil || pb4K.Quality != 120 || pb4K.DASH.Video.CodecID != 12 {
		t.Fatalf("explicit qn=120 should pick 4K HEVC, got qn=%d dash=%+v", pb4K.Quality, pb4K.DASH)
	}
	has1080AVC := false
	for _, fb := range pb4K.FallbackDASH {
		if fb.Video.ID == 80 && fb.Video.CodecID == 7 {
			has1080AVC = true
			break
		}
	}
	if !has1080AVC {
		t.Fatalf("explicit qn=120 missing 1080P AVC in FallbackDASH: %+v", pb4K.FallbackDASH)
	}
}

func TestScoreLiveStream(t *testing.T) {
	// Windows HEVC-only live room: fmp4 > flv > ts (never unplayable HEVC-in-MPEG-TS).
	winHEVCFMP4 := scoreLiveStream("windows", "http_hls", "fmp4", "hevc")
	winHEVCFLV := scoreLiveStream("windows", "http_stream", "flv", "hevc")
	winHEVCTS := scoreLiveStream("windows", "http_hls", "ts", "hevc")
	if !(winHEVCFMP4 > winHEVCFLV && winHEVCFLV > winHEVCTS) {
		t.Fatalf("windows HEVC-only ordering wrong: fmp4=%d flv=%d ts=%d", winHEVCFMP4, winHEVCFLV, winHEVCTS)
	}

	// Windows AVC+HEVC live room: ts/avc > fmp4/avc > fmp4/hevc > ts/hevc.
	winAVCTS := scoreLiveStream("windows", "http_hls", "ts", "avc")
	winAVCFMP4 := scoreLiveStream("windows", "http_hls", "fmp4", "avc")
	if !(winAVCTS > winAVCFMP4 && winAVCFMP4 > winHEVCFMP4 && winHEVCFMP4 > winHEVCTS) {
		t.Fatalf("windows AVC+HEVC ordering wrong: ts/avc=%d fmp4/avc=%d fmp4/hevc=%d ts/hevc=%d",
			winAVCTS, winAVCFMP4, winHEVCFMP4, winHEVCTS)
	}

	// macOS: fmp4/avc > ts/avc.
	macAVCFMP4 := scoreLiveStream("darwin", "http_hls", "fmp4", "avc")
	macAVCTS := scoreLiveStream("darwin", "http_hls", "ts", "avc")
	if !(macAVCFMP4 > macAVCTS) {
		t.Fatalf("darwin ordering wrong: fmp4/avc=%d ts/avc=%d", macAVCFMP4, macAVCTS)
	}
}
