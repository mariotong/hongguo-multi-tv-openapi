package bili

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestQRLoginSessionPersistAndLogout(t *testing.T) {
	var (
		mu         sync.Mutex
		pollCount  int
		logoutSeen bool
		navCookie  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3_TEST","b_4":"B4_TEST"}}`))
		case "/x/passport-login/web/qrcode/generate":
			_, _ = w.Write([]byte(`{"code":0,"data":{"url":"https://passport.bilibili.com/h5-app/passport/login/scan?navhide=1&qrcode_key=QRKEY123","qrcode_key":"QRKEY123"}}`))
		case "/x/passport-login/web/qrcode/poll":
			if r.URL.Query().Get("qrcode_key") != "QRKEY123" {
				http.Error(w, "bad key", http.StatusBadRequest)
				return
			}
			mu.Lock()
			pollCount++
			n := pollCount
			mu.Unlock()
			switch n {
			case 1:
				_, _ = w.Write([]byte(`{"code":0,"data":{"code":86101,"message":"未扫码"}}`))
			case 2:
				_, _ = w.Write([]byte(`{"code":0,"data":{"code":86090,"message":"已扫码"}}`))
			default:
				http.SetCookie(w, &http.Cookie{Name: "SESSDATA", Value: "SESS_VAL_1"})
				http.SetCookie(w, &http.Cookie{Name: "bili_jct", Value: "CSRF_VAL_1"})
				http.SetCookie(w, &http.Cookie{Name: "DedeUserID", Value: "42000"})
				http.SetCookie(w, &http.Cookie{Name: "DedeUserID__ckMd5", Value: "MD5_VAL_1"})
				_, _ = w.Write([]byte(`{"code":0,"data":{"code":0,"url":"https://www.bilibili.com/?DedeUserID=42000","refresh_token":"REF_TOK_1","message":""}}`))
			}
		case "/x/web-interface/nav":
			mu.Lock()
			navCookie = r.Header.Get("Cookie")
			mu.Unlock()
			if strings.Contains(r.Header.Get("Cookie"), "SESSDATA=SESS_VAL_1") {
				_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":42000,"uname":"测试UP","face":"http://i0.hdslb.com/bfs/face/test.jpg","money":99.5,"vipType":2,"vipStatus":1,"level_info":{"current_level":6},"vip_label":{"text":"年度大会员"},"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
			} else {
				_, _ = w.Write([]byte(`{"code":-101,"data":{"isLogin":false}}`))
			}
		case "/login/exit/v2":
			_ = r.ParseForm()
			if r.FormValue("biliCSRF") == "CSRF_VAL_1" {
				mu.Lock()
				logoutSeen = true
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New(Config{
		ProfileDir:  dir,
		HTTPClient:  srv.Client(),
		BaseURL:     srv.URL,
		PassportURL: srv.URL,
		WebURL:      srv.URL,
	})
	ctx := context.Background()

	qr, err := c.QRGenerate(ctx)
	if err != nil || qr.Key != "QRKEY123" || !strings.Contains(qr.URL, "QRKEY123") {
		t.Fatalf("QRGenerate: %+v err=%v", qr, err)
	}
	res1, err := c.QRPoll(ctx, qr.Key)
	if err != nil || res1.Status != QRWaiting {
		t.Fatalf("poll 1: %+v err=%v", res1, err)
	}
	res2, err := c.QRPoll(ctx, qr.Key)
	if err != nil || res2.Status != QRScanned {
		t.Fatalf("poll 2: %+v err=%v", res2, err)
	}
	res3, err := c.QRPoll(ctx, qr.Key)
	if err != nil || res3.Status != QRSuccess {
		t.Fatalf("poll 3: %+v err=%v", res3, err)
	}
	if !c.LoggedIn() || res3.Account.MID != 42000 || res3.Account.Name != "测试UP" || !res3.Account.IsVIP() || res3.Account.Level != 6 {
		t.Fatalf("unexpected account after login: %+v", res3.Account)
	}
	mu.Lock()
	nc := navCookie
	mu.Unlock()
	if !strings.Contains(nc, "SESSDATA=SESS_VAL_1") || !strings.Contains(nc, "bili_jct=CSRF_VAL_1") {
		t.Fatalf("nav cookie missing session fields: %q", nc)
	}

	// Verify bilibili-session.json is persisted with 0600 permissions and reloaded by a new Client.
	sessPath := filepath.Join(dir, "bilibili-session.json")
	info, err := os.Stat(sessPath)
	if err != nil {
		t.Fatalf("session file missing: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode = %o, want 0600", info.Mode().Perm())
	}
	c2 := New(Config{
		ProfileDir:  dir,
		HTTPClient:  srv.Client(),
		BaseURL:     srv.URL,
		PassportURL: srv.URL,
		WebURL:      srv.URL,
	})
	if !c2.LoggedIn() || c2.CurrentAccount().MID != 42000 {
		t.Fatalf("new client failed to restore persisted session: loggedIn=%v acc=%+v", c2.LoggedIn(), c2.CurrentAccount())
	}

	if err := c2.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if c2.LoggedIn() {
		t.Fatal("expected LoggedIn()==false after Logout")
	}
	mu.Lock()
	ls := logoutSeen
	mu.Unlock()
	if !ls {
		t.Fatal("expected /login/exit/v2 called with biliCSRF")
	}
	if _, err := os.Stat(sessPath); !os.IsNotExist(err) {
		t.Fatalf("expected session file removed on logout, stat err=%v", err)
	}
}

func TestCookieRefreshRSAOAEP(t *testing.T) {
	cp, err := CorrespondPath(time.UnixMilli(1735000000000))
	if err != nil {
		t.Fatalf("CorrespondPath: %v", err)
	}
	if len(cp) != 256 { // 1024-bit RSA block = 128 bytes = 256 lowercase hex chars
		t.Fatalf("CorrespondPath len = %d, want 256", len(cp))
	}

	var (
		mu             sync.Mutex
		sawCorrespond  bool
		sawRefresh     bool
		sawConfirm     bool
		confirmCookie  string
		confirmOldTok  string
		confirmNewCSRF string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case r.URL.Path == "/x/passport-login/web/cookie/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"refresh":true,"timestamp":1735000000000}}`))
		case strings.HasPrefix(r.URL.Path, "/correspond/1/"):
			hexPart := strings.TrimPrefix(r.URL.Path, "/correspond/1/")
			if len(hexPart) == 256 {
				mu.Lock()
				sawCorrespond = true
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`<html><body><div id="1-name">RCSRF_XYZ</div></body></html>`))
		case r.URL.Path == "/x/passport-login/web/cookie/refresh":
			_ = r.ParseForm()
			if r.FormValue("refresh_csrf") == "RCSRF_XYZ" && r.FormValue("refresh_token") == "OLD_REF" && r.FormValue("csrf") == "OLD_CSRF" {
				mu.Lock()
				sawRefresh = true
				mu.Unlock()
			}
			http.SetCookie(w, &http.Cookie{Name: "SESSDATA", Value: "NEW_SESS"})
			http.SetCookie(w, &http.Cookie{Name: "bili_jct", Value: "NEW_CSRF"})
			_, _ = w.Write([]byte(`{"code":0,"data":{"refresh_token":"NEW_REF"}}`))
		case r.URL.Path == "/x/passport-login/web/confirm/refresh":
			_ = r.ParseForm()
			mu.Lock()
			sawConfirm = true
			confirmCookie = r.Header.Get("Cookie")
			confirmOldTok = r.FormValue("refresh_token")
			confirmNewCSRF = r.FormValue("csrf")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{
		ProfileDir:  t.TempDir(),
		HTTPClient:  srv.Client(),
		BaseURL:     srv.URL,
		PassportURL: srv.URL,
		WebURL:      srv.URL,
	})
	c.SetSession(Session{
		SESSDATA:     "OLD_SESS",
		BiliJCT:      "OLD_CSRF",
		DedeUserID:   "42",
		RefreshToken: "OLD_REF",
	})

	refreshed, err := c.CheckAndRefreshCookie(context.Background())
	if err != nil || !refreshed {
		t.Fatalf("CheckAndRefreshCookie: refreshed=%v err=%v", refreshed, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawCorrespond || !sawRefresh || !sawConfirm {
		t.Fatalf("missing refresh step: correspond=%v refresh=%v confirm=%v", sawCorrespond, sawRefresh, sawConfirm)
	}
	if !strings.Contains(confirmCookie, "SESSDATA=NEW_SESS") || confirmNewCSRF != "NEW_CSRF" || confirmOldTok != "OLD_REF" {
		t.Fatalf("confirm/refresh received wrong credentials: cookie=%q csrf=%q tok=%q", confirmCookie, confirmNewCSRF, confirmOldTok)
	}
}

func TestPlayURLDASHCodecAndGuestFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":-101,"data":{"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/playurl":
			if r.URL.Query().Get("fnval") == "4048" {
				_, _ = w.Write([]byte(`{
					"code":0,
					"data":{
						"quality":80,
						"timelength":120000,
						"accept_quality":[120,80,64],
						"accept_description":["超清 4K","高清 1080P","高清 720P"],
						"dash":{
							"duration":120,
							"video":[
								{"id":80,"baseUrl":"https://mcdn.bilivideo.cn/av1.m4s","backupUrl":["https://upos-sz-mirrorcos.bilivideo.com/av1.m4s"],"bandwidth":1500000,"codecs":"av01.0.08M.08","codecid":13,"width":1920,"height":1080,"frameRate":"30","SegmentBase":{"initialization":"0-900","index_range":"901-1400"}},
								{"id":80,"baseUrl":"https://mcdn.bilivideo.cn/avc.m4s","backupUrl":["https://upos-sz-mirrorcos.bilivideo.com/avc.m4s"],"bandwidth":2200000,"codecs":"avc1.640032","codecid":7,"width":1920,"height":1080,"frameRate":"30","SegmentBase":{"initialization":"0-983","index_range":"984-1527"}},
								{"id":120,"baseUrl":"https://upos-sz-mirrorcos.bilivideo.com/4k.m4s","bandwidth":8000000,"codecs":"hev1.1.6.L150.90","codecid":12,"width":3840,"height":2160,"frameRate":"60","SegmentBase":{"initialization":"0-1000","index_range":"1001-2000"}}
							],
							"audio":[
								{"id":30216,"baseUrl":"https://upos-sz-mirrorcos.bilivideo.com/a64.m4s","bandwidth":64000,"codecs":"mp4a.40.2","SegmentBase":{"initialization":"0-600","index_range":"601-900"}},
								{"id":30280,"baseUrl":"https://upos-sz-mirrorcos.bilivideo.com/a192.m4s","bandwidth":192000,"codecs":"mp4a.40.2","SegmentBase":{"initialization":"0-650","index_range":"651-950"}}
							]
						}
					}
				}`))
			} else {
				_, _ = w.Write([]byte(`{
					"code":0,
					"data":{
						"quality":64,
						"timelength":60000,
						"accept_quality":[64,32],
						"accept_description":["高清 720P","清晰 480P"],
						"durl":[{"url":"https://upos-sz-mirrorcos.bilivideo.com/720.mp4","length":60000}]
					}
				}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Guest mode gets 720P durl + advertises login-gated 1080P.
	guest := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL})
	gpb, err := guest.PlayURL(context.Background(), "BV1test000001", 1001, 0)
	if err != nil {
		t.Fatalf("guest PlayURL: %v", err)
	}
	if gpb.DASH != nil || gpb.Quality != 64 || len(gpb.AcceptQualities) < 3 || !gpb.AcceptQualities[0].NeedLogin {
		t.Fatalf("unexpected guest playback: %+v", gpb)
	}

	// Logged-in mode gets DASH, prefers AVC over AV1 at 1080P, orders official CDN before mcdn, and picks 30280 audio.
	authed := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL, PreferH264: true})
	authed.SetSession(Session{SESSDATA: "S", BiliJCT: "J", Account: Account{MID: 1, VIPType: 2}})
	pb, err := authed.PlayURL(context.Background(), "BV1test000001", 1001, 80)
	if err != nil {
		t.Fatalf("authed PlayURL(80): %v", err)
	}
	if pb.DASH == nil || pb.Quality != 80 || pb.DASH.Video.CodecID != 7 {
		t.Fatalf("expected 1080P AVC DASH stream, got %+v", pb)
	}
	if !strings.Contains(pb.DASH.Video.URLs[0], "upos-sz-mirrorcos.bilivideo.com") {
		t.Fatalf("expected official bilivideo mirror ordered ahead of mcdn, got %v", pb.DASH.Video.URLs)
	}
	if pb.DASH.Audio == nil || pb.DASH.Audio.ID != 30280 {
		t.Fatalf("expected highest AAC 30280 audio, got %+v", pb.DASH.Audio)
	}

	// Explicit 4K (qn=120) picks HEVC 4K stream cleanly.
	pb4k, err := authed.PlayURL(context.Background(), "BV1test000001", 1001, 120)
	if err != nil || pb4k.DASH == nil || pb4k.Quality != 120 || pb4k.DASH.Video.CodecID != 12 {
		t.Fatalf("expected 4K HEVC DASH stream, got %+v err=%v", pb4k, err)
	}
}

func TestSubtitlesChaptersAndInteractions(t *testing.T) {
	var (
		mu       sync.Mutex
		requests = map[string]map[string]string{}
	)
	record := func(r *http.Request) {
		_ = r.ParseForm()
		m := map[string]string{}
		for k, v := range r.Form {
			if len(v) > 0 {
				m[k] = v[0]
			}
		}
		mu.Lock()
		requests[r.URL.Path] = m
		mu.Unlock()
	}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":77,"uname":"小明","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/v2":
			resp := map[string]any{
				"code": 0,
				"data": map[string]any{
					"last_play_time": 42000,
					"subtitle": map[string]any{
						"need_login_subtitle": false,
						"subtitles": []map[string]any{
							{"id": 10, "lan": "ai-zh", "lan_doc": "中文（自动生成）", "subtitle_url": srvURL + "/sub/zh.json"},
						},
					},
					"view_points": []map[string]any{
						{"type": 2, "from": 0, "to": 30, "content": "开场简介"},
						{"type": 2, "from": 30, "to": 90, "content": "核心演示"},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/sub/zh.json":
			_, _ = w.Write([]byte(`{"body":[{"from":1.0,"to":4.5,"content":"大家好欢迎来到本期视频"},{"from":5.0,"to":8.0,"content":"今天我们来看 DASH 播放"}]}`))
		case "/x/web-interface/archive/has/like":
			_, _ = w.Write([]byte(`{"code":0,"data":1}`))
		case "/x/web-interface/archive/coins":
			_, _ = w.Write([]byte(`{"code":0,"data":{"multiply":1}}`))
		case "/x/v2/fav/video/favoured":
			_, _ = w.Write([]byte(`{"code":0,"data":{"favoured":true}}`))
		case "/x/relation":
			_, _ = w.Write([]byte(`{"code":0,"data":{"attribute":2}}`))
		case "/x/web-interface/archive/like", "/x/web-interface/coin/add", "/x/v3/fav/resource/deal",
			"/x/relation/modify", "/x/v2/reply/action", "/x/v2/history/report":
			record(r)
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/x/web-interface/archive/like/triple":
			record(r)
			_, _ = w.Write([]byte(`{"code":0,"data":{"like":true,"coin":true,"fav":true,"multiply":2}}`))
		case "/x/v3/fav/folder/created/list-all":
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":501,"title":"默认收藏夹","media_count":12,"fav_state":1}]}}`))
		case "/x/v2/reply/add":
			record(r)
			_, _ = w.Write([]byte(`{"code":0,"data":{"rpid":9999,"reply":{"rpid":9999,"mid":77,"ctime":1735000000,"content":{"message":"太棒了"},"member":{"uname":"小明"}}}}`))
		case "/x/v2/dm/post":
			record(r)
			_, _ = w.Write([]byte(`{"code":0,"data":{"dmid":88888}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL})
	ctx := context.Background()

	// Unauthenticated writes must be rejected cleanly before network call.
	if err := c.LikeVideo(ctx, "BV1test000001", true); err == nil {
		t.Fatal("expected LikeVideo to require login")
	}

	c.SetSession(Session{SESSDATA: "S1", BiliJCT: "CSRF1", Account: Account{MID: 77, Name: "小明"}})

	info, err := c.PlayerInfo(ctx, "BV1test000001", 1234)
	if err != nil || len(info.Subtitles) != 1 || len(info.Chapters) != 2 || info.LastPlayTime != 42*time.Second {
		t.Fatalf("PlayerInfo: %+v err=%v", info, err)
	}
	cues, err := c.FetchSubtitle(ctx, info.Subtitles[0].URL)
	if err != nil || len(cues) != 2 {
		t.Fatalf("FetchSubtitle: %+v err=%v", cues, err)
	}
	if got := ActiveSubtitle(cues, 2*time.Second); got != "大家好欢迎来到本期视频" {
		t.Fatalf("ActiveSubtitle(2s) = %q", got)
	}
	if ch, ok := ActiveChapter(info.Chapters, 45*time.Second); !ok || ch.Title != "核心演示" {
		t.Fatalf("ActiveChapter(45s) = %+v ok=%v", ch, ok)
	}

	rel, err := c.VideoRelation(ctx, "BV1test000001")
	if err != nil || !rel.Liked || rel.Coins != 1 || !rel.Favorited {
		t.Fatalf("VideoRelation: %+v err=%v", rel, err)
	}
	following, err := c.AuthorRelation(ctx, 999)
	if err != nil || !following {
		t.Fatalf("AuthorRelation: %v err=%v", following, err)
	}
	if err := c.LikeVideo(ctx, "BV1test000001", true); err != nil {
		t.Fatalf("LikeVideo: %v", err)
	}
	if err := c.CoinVideo(ctx, "BV1test000001", 2, true); err != nil {
		t.Fatalf("CoinVideo: %v", err)
	}
	trel, err := c.TripleVideo(ctx, "BV1test000001")
	if err != nil || !trel.Liked || trel.Coins != 2 || !trel.Favorited {
		t.Fatalf("TripleVideo: %+v err=%v", trel, err)
	}
	folders, err := c.FavFolders(ctx, 100)
	if err != nil || len(folders) != 1 || !folders[0].Contains {
		t.Fatalf("FavFolders: %+v err=%v", folders, err)
	}
	if err := c.FavoriteVideo(ctx, 100, []int64{501}, nil); err != nil {
		t.Fatalf("FavoriteVideo: %v", err)
	}
	if err := c.FollowAuthor(ctx, 999, true); err != nil {
		t.Fatalf("FollowAuthor: %v", err)
	}
	cm, err := c.PostComment(ctx, 100, 0, 0, "太棒了")
	if err != nil || cm.RPID != 9999 || cm.Content != "太棒了" {
		t.Fatalf("PostComment: %+v err=%v", cm, err)
	}
	if err := c.LikeComment(ctx, 100, 9999, true); err != nil {
		t.Fatalf("LikeComment: %v", err)
	}
	dmid, err := c.SendDanmaku(ctx, 100, 1234, 12500*time.Millisecond, "高能预警", 0xFFFFFF, 1)
	if err != nil || dmid != 88888 {
		t.Fatalf("SendDanmaku: id=%d err=%v", dmid, err)
	}
	if err := c.ReportProgress(ctx, 100, 1234, 65*time.Second); err != nil {
		t.Fatalf("ReportProgress: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ep := range []string{"/x/web-interface/archive/like", "/x/web-interface/coin/add", "/x/v2/reply/add", "/x/v2/dm/post", "/x/v2/history/report"} {
		if requests[ep]["csrf"] != "CSRF1" {
			t.Fatalf("endpoint %s missing csrf=CSRF1: %+v", ep, requests[ep])
		}
	}
	if requests["/x/v2/dm/post"]["progress"] != "12500" || requests["/x/v2/history/report"]["progress"] != "65" {
		t.Fatalf("unexpected progress payloads: dm=%+v hist=%+v", requests["/x/v2/dm/post"], requests["/x/v2/history/report"])
	}
}
