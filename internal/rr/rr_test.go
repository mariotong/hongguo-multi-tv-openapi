package rr

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pkcs7PadForTest(b []byte) []byte {
	pad := aes.BlockSize - (len(b) % aes.BlockSize)
	return append(b, bytes.Repeat([]byte{byte(pad)}, pad)...)
}

func encryptECBForTest(t *testing.T, plain []byte) string {
	t.Helper()
	block, err := aes.NewCipher([]byte(responseAESKey))
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	padded := pkcs7PadForTest(plain)
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(out[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}
	return base64.StdEncoding.EncodeToString(out)
}

func encryptPlayURLForTest(t *testing.T, plainURL, newSign string) string {
	t.Helper()
	block, err := aes.NewCipher([]byte(newSign[4:20]))
	if err != nil {
		t.Fatalf("aes play cipher: %v", err)
	}
	padded := pkcs7PadForTest([]byte(plainURL))
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(playURLIV)).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

func verifySignedRequest(t *testing.T, r *http.Request) {
	t.Helper()
	for k, want := range map[string]string{
		"Accept":        "application/json, text/plain, */*",
		"User-Agent":    DefaultUserAgent,
		"Origin":        DefaultWebOrigin,
		"Referer":       DefaultWebReferer,
		"clientType":    "web_pc",
		"ct":            "web_pc",
		"clientVersion": "1.0.0",
		"cv":            "1.0.0",
		"uet":           "9",
	} {
		if got := r.Header.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	aliID := r.Header.Get("aliId")
	if aliID == "" || r.Header.Get("deviceId") != aliID || r.Header.Get("umid") != aliID {
		t.Errorf("inconsistent device headers: deviceId=%q umid=%q aliId=%q",
			r.Header.Get("deviceId"), r.Header.Get("umid"), aliID)
	}
	ts := r.Header.Get("t")
	if ts == "" {
		t.Errorf("missing t header")
	}
	signPath := r.URL.Path
	if r.URL.RawQuery != "" {
		signPath += "?" + r.URL.RawQuery
	}
	msg := fmt.Sprintf("%s\naliId:%s\nct:web_pc\ncv:1.0.0\nt:%s\n%s", r.Method, aliID, ts, signPath)
	mac := hmac.New(sha256.New, []byte(signSecret))
	mac.Write([]byte(msg))
	wantSig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotSig := r.Header.Get("x-ca-sign"); gotSig != wantSig {
		t.Errorf("x-ca-sign = %q, want %q (msg=%q)", gotSig, wantSig, msg)
	}
}

func TestSignAndDecryptFlow(t *testing.T) {
	const (
		testNewSign = "abcd0123456789ABCDEFzzzz"
		wantPlayURL = "https://ali-cdn-play.bwcgee.cn/video/ep1.mp4?auth_key=1890000000-abc-0-def"
		want5MinURL = "https://ali-cdn-play.bwcgee.cn/video/preview5m.mp4?auth_key=1890000500-xyz-0-123"
	)
	encPlay := encryptPlayURLForTest(t, wantPlayURL, testNewSign)
	enc5Min := encryptPlayURLForTest(t, want5MinURL, testNewSign)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		switch r.URL.Path {
		case "/m-station/app/category":
			// Plaintext JSON response path.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":[{"id":571,"name":"精选","target":"CHANNEL_INDEX"},{"id":721,"name":"电影","target":""}]}`)
		case "/m-station/drama/page":
			// AES-128-ECB encrypted response path.
			dramaID := r.URL.Query().Get("dramaId")
			var resp map[string]any
			if dramaID == "58458" {
				resp = map[string]any{
					"code": "0000",
					"msg":  "Success",
					"data": map[string]any{
						"newSign": testNewSign,
						"dramaInfo": map[string]any{
							"dramaId":      58458,
							"title":        "终极名单 第二季",
							"enName":       "The Terminal List S2",
							"subtitle":     "硬核动作谍战",
							"cover":        "http://img.bwcgee.cn/cover.jpg",
							"dramaType":    "TV",
							"area":         "美国",
							"year":         2026,
							"score":        9.3,
							"playStatus":   "已完结·全8集",
							"serialStatus": "END",
							"plotType":     "动作/惊悚",
							"feeMode":      "free",
							"cornerMark":   "4K",
						},
						"authorityInfo": map[string]any{
							"playRestricted":    1,
							"commentRestricted": false,
						},
						"episodeList": []map[string]any{
							{"id": 438434, "sid": "438434", "episodeNo": 1, "title": "第1集", "feeMode": "free"},
						},
						"watchInfo": map[string]any{
							"m3u8": map[string]any{
								"url":              encPlay,
								"currentQuality":   "SD",
								"startingLength":   15000,
								"openingLength":    90000,
								"episodeSid":       "438434",
								"mainDuration":     "3136",
								"aspectRatio":      2.35,
								"isHaveRawMeat":    false,
								"isHaveCookedMeat": true,
							},
							"sortedItems": []map[string]any{
								{"qualityCode": "SD", "qualityDescription": "标清", "canPlay": true, "initialQuality": true},
								{"qualityCode": "AI4K", "qualityDescription": "AI 4K", "canPlay": false, "canShowVip": true, "canShowLogin": true},
							},
						},
					},
				}
			} else {
				// Guest 5-minute preview case.
				resp = map[string]any{
					"code": "0000",
					"msg":  "Success",
					"data": map[string]any{
						"newSign": testNewSign,
						"dramaInfo": map[string]any{
							"dramaId":   99999,
							"title":     "VIP 试看剧",
							"dramaType": "TV",
						},
						"episodeList": []map[string]any{
							{"id": 1001, "sid": "1001", "episodeNo": 1},
						},
						"watchInfo": map[string]any{
							"m3u8": map[string]any{"url": ""},
						},
						"fiveMinutePlayInfo": map[string]any{
							"fiveMinutePlayUrl": enc5Min,
							"currentQuality":    "HD",
							"startingLength":    5000,
							"duration":          300,
						},
					},
				}
			}
			plain, _ := json.Marshal(resp)
			_, _ = io.WriteString(w, encryptECBForTest(t, plain))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	ctx := context.Background()

	cats, err := c.Categories(ctx)
	if err != nil {
		t.Fatalf("Categories: %v", err)
	}
	if len(cats) != 2 || cats[0].Position != "CHANNEL_INDEX" || cats[1].Position != "CHANNEL_INDEX" {
		t.Fatalf("unexpected categories: %+v", cats)
	}

	detail, err := c.DramaPage(ctx, "58458", "", true)
	if err != nil {
		t.Fatalf("DramaPage: %v", err)
	}
	if detail.Drama.Title != "终极名单 第二季" || detail.Drama.Score != "9.3" {
		t.Errorf("unexpected drama: %+v", detail.Drama)
	}
	if detail.Drama.CoverURL != "https://img.bwcgee.cn/cover.jpg" {
		t.Errorf("cover url not upgraded: %q", detail.Drama.CoverURL)
	}
	if detail.InitialPlay == nil {
		t.Fatalf("expected InitialPlay")
	}
	if detail.InitialPlay.URL != wantPlayURL {
		t.Errorf("play url = %q, want %q", detail.InitialPlay.URL, wantPlayURL)
	}
	if detail.InitialPlay.Duration != 3136*time.Second {
		t.Errorf("duration = %v, want 3136s", detail.InitialPlay.Duration)
	}
	if detail.InitialPlay.StartingLength != 15*time.Second || detail.InitialPlay.OpeningLength != 90*time.Second {
		t.Errorf("ad/opening = %v/%v, want 15s/90s", detail.InitialPlay.StartingLength, detail.InitialPlay.OpeningLength)
	}
	if detail.InitialPlay.ExpiresAt.Unix() != 1890000000 {
		t.Errorf("expiresAt = %d, want 1890000000", detail.InitialPlay.ExpiresAt.Unix())
	}
	if detail.InitialPlay.FiveMinutePreview {
		t.Errorf("expected FiveMinutePreview=false for full stream")
	}

	preview, err := c.DramaPage(ctx, "99999", "HD", false)
	if err != nil {
		t.Fatalf("DramaPage preview: %v", err)
	}
	if preview.InitialPlay == nil || !preview.InitialPlay.FiveMinutePreview || preview.InitialPlay.URL != want5MinURL {
		t.Fatalf("unexpected preview playback: %+v", preview.InitialPlay)
	}

	// Plain HTTP play URL passes through DecryptPlayURL unchanged.
	if got, err := DecryptPlayURL("https://example.com/a.mp4", ""); err != nil || got != "https://example.com/a.mp4" {
		t.Errorf("plain URL passthrough failed: got=%q err=%v", got, err)
	}
}

func TestServerTimestampClockCalibration(t *testing.T) {
	baseNow := time.UnixMilli(1700000000000)
	const shiftMs int64 = 60_000
	var seenT []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		seenT = append(seenT, r.Header.Get("t"))
		w.Header().Set("servertimestamp", fmt.Sprintf("%d", baseNow.UnixMilli()+shiftMs))
		_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":[]}`)
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	c.nowFn = func() time.Time { return baseNow }

	ctx := context.Background()
	if _, err := c.Categories(ctx); err != nil {
		t.Fatalf("first Categories: %v", err)
	}
	if _, err := c.Categories(ctx); err != nil {
		t.Fatalf("second Categories: %v", err)
	}
	if len(seenT) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seenT))
	}
	if seenT[0] != "1700000000000" {
		t.Errorf("first t = %q, want 1700000000000", seenT[0])
	}
	if seenT[1] != "1700000060000" {
		t.Errorf("second t = %q, want 1700000060000 (calibrated)", seenT[1])
	}
}

func TestRateLimitRetryAndError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		n := hits.Add(1)
		if r.URL.Query().Get("episodeSid") == "retry-ok" && n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Query().Get("episodeSid") == "always-429" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"newSign":"12345678901234567890","m3u8":{"url":"https://ali-cdn-play.bwcgee.cn/ok.mp4","currentQuality":"SD"}}}`)
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	c.retry429Gap = 5 * time.Millisecond
	ctx := context.Background()

	pb, err := c.ResolvePlay(ctx, "1", "retry-ok", "SD", false)
	if err != nil {
		t.Fatalf("expected retry to recover from single 429, got: %v", err)
	}
	if pb.URL != "https://ali-cdn-play.bwcgee.cn/ok.mp4" {
		t.Errorf("unexpected url: %q", pb.URL)
	}
	if hits.Load() != 2 {
		t.Errorf("expected 2 attempts for retry-ok, got %d", hits.Load())
	}

	_, err = c.ResolvePlay(ctx, "1", "always-429", "SD", false)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on persistent 429, got %v", err)
	}
}

func TestRetryFlagAliCDNPropagation(t *testing.T) {
	var gotQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		gotQueries = append(gotQueries, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/m-station/drama/page":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"dramaInfo":{"dramaId":10,"title":"T"}}}`)
		case "/m-station/drama/play":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"m3u8":{"url":"https://ali-cdn-play.bwcgee.cn/x.mp4","currentQuality":"SD"}}}`)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	cDefault := New(Config{APIBase: srv.URL, Direct: true, PreferAliCDN: false, AllowHEVC: false})
	if _, err := cDefault.DramaPage(ctx, "10", "SD", false); err != nil {
		t.Fatalf("DramaPage default: %v", err)
	}
	if _, err := cDefault.DramaPage(ctx, "10", "SD", true); err != nil {
		t.Fatalf("DramaPage forceAliCDN: %v", err)
	}
	if _, err := cDefault.ResolvePlay(ctx, "10", "ep1", "SD", true); err != nil {
		t.Fatalf("ResolvePlay retryAliCDN: %v", err)
	}

	cPrefer := New(Config{APIBase: srv.URL, Direct: true, PreferAliCDN: true, AllowHEVC: true})
	if _, err := cPrefer.ResolvePlay(ctx, "10", "ep1", "AI4K", false); err != nil {
		t.Fatalf("ResolvePlay PreferAliCDN: %v", err)
	}

	if len(gotQueries) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(gotQueries))
	}
	if strings.Contains(gotQueries[0], "retryFlag=") {
		t.Errorf("expected no retryFlag on default call, got %s", gotQueries[0])
	}
	if !strings.Contains(gotQueries[0], "hevcOpen=0") {
		t.Errorf("expected hevcOpen=0, got %s", gotQueries[0])
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(gotQueries[i], "retryFlag=3") {
			t.Errorf("call[%d] missing retryFlag=3: %s", i, gotQueries[i])
		}
	}
	if !strings.Contains(gotQueries[3], "hevcOpen=1") {
		t.Errorf("expected hevcOpen=1 when AllowHEVC=true, got %s", gotQueries[3])
	}
}

func TestPrimaryToFallbackFailover(t *testing.T) {
	var fallbackHits atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		fallbackHits.Add(1)
		_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":[{"id":1,"name":"精选","target":"CHANNEL_INDEX"}]}`)
	}))
	defer fallback.Close()

	primary503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary503.Close()

	c1 := New(Config{APIBase: primary503.URL, FallbackBase: fallback.URL, Direct: true})
	cats, err := c1.Categories(context.Background())
	if err != nil || len(cats) != 1 {
		t.Fatalf("5xx failover failed: cats=%+v err=%v", cats, err)
	}

	// Transport error failover (closed primary listener).
	deadPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadPrimary.URL
	deadPrimary.Close()

	c2 := New(Config{APIBase: deadURL, FallbackBase: fallback.URL, Direct: true})
	cats2, err := c2.Categories(context.Background())
	if err != nil || len(cats2) != 1 {
		t.Fatalf("transport failover failed: cats=%+v err=%v", cats2, err)
	}
	if fallbackHits.Load() != 2 {
		t.Errorf("expected 2 fallback hits, got %d", fallbackHits.Load())
	}
}

func TestQRLoginPersistenceAndLogout(t *testing.T) {
	var pollStep atomic.Int32
	var logoutCalled atomic.Bool
	var lastDeviceID atomic.Value
	var expireProfile atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		lastDeviceID.Store(r.Header.Get("deviceId"))
		switch r.URL.Path {
		case "/m-station/user/scan/mark":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"mark":"PC_QR_CODE::test-uuid-1"}}`)
		case "/m-station/user/scan/status":
			mark := r.URL.Query().Get("mark")
			if mark == "PC_QR_CODE::expired" {
				_, _ = io.WriteString(w, `{"code":"2002","msg":"二维码已过期","data":null}`)
				return
			}
			if pollStep.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":null}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"token":"tok-abc-123","vipMedal":{"isExpired":false,"endTime":1900000000000},"user":{"id":4242,"nickName":"测试用户","headImgUrl":"http://img.bwcgee.cn/avatar.jpg","mobile":"13800000000","level":9}}}`)
		case "/m-station/user/profile":
			tok := r.Header.Get("token")
			if expireProfile.Load() {
				_, _ = io.WriteString(w, `{"code":"10032","msg":"登录失效","data":null}`)
				return
			}
			if tok != "tok-abc-123" && tok != "tok-manual-999" {
				_, _ = io.WriteString(w, `{"code":"1024","msg":"未登录","data":null}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"user":{"id":4242,"nickName":"已验证用户","headImgUrl":"http://img.bwcgee.cn/avatar2.jpg","mobile":"13800000000","level":10,"vipMedal":{"isExpired":false,"endTime":1900000000000}}}}`)
		case "/m-station/user/logout":
			logoutCalled.Store(true)
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":null}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	profileDir := t.TempDir()
	ctx := context.Background()
	c := New(Config{APIBase: srv.URL, ProfileDir: profileDir, Direct: true})

	qr, err := c.QRStart(ctx)
	if err != nil || qr.Mark != "PC_QR_CODE::test-uuid-1" || qr.Content != qr.Mark {
		t.Fatalf("QRStart = %+v, err=%v", qr, err)
	}
	firstDevID := lastDeviceID.Load().(string)

	// Expired QR returns QRExpired without error.
	expRes, err := c.QRPoll(ctx, "PC_QR_CODE::expired")
	if err != nil || expRes.Status != QRExpired {
		t.Fatalf("expected QRExpired, got %+v err=%v", expRes, err)
	}

	// First poll waits, second succeeds.
	waitRes, err := c.QRPoll(ctx, qr.Mark)
	if err != nil || waitRes.Status != QRWaiting {
		t.Fatalf("expected QRWaiting, got %+v err=%v", waitRes, err)
	}
	okRes, err := c.QRPoll(ctx, qr.Mark)
	if err != nil || okRes.Status != QRSuccess {
		t.Fatalf("expected QRSuccess, got %+v err=%v", okRes, err)
	}
	if !c.LoggedIn() || okRes.Account.ID != "4242" || !okRes.Account.IsVIP || okRes.Account.Avatar != "https://img.bwcgee.cn/avatar.jpg" {
		t.Fatalf("unexpected account after QRSuccess: %+v", okRes.Account)
	}

	// Verify session file permissions & reload in a fresh client.
	sessPath := filepath.Join(profileDir, "renren-session.json")
	info, err := os.Stat(sessPath)
	if err != nil {
		t.Fatalf("expected session file at %s: %v", sessPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("session file perm = %o, want 0600", info.Mode().Perm())
	}

	reloaded := New(Config{APIBase: srv.URL, ProfileDir: profileDir, Direct: true})
	if !reloaded.LoggedIn() || reloaded.CurrentAccount().ID != "4242" {
		t.Fatalf("reloaded client did not restore session: loggedIn=%v acc=%+v", reloaded.LoggedIn(), reloaded.CurrentAccount())
	}

	// Invalid SaveToken must fail with ErrNeedLogin without clobbering active session.
	if _, err := reloaded.SaveToken(ctx, "bad-token"); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("SaveToken(bad) = %v, want ErrNeedLogin", err)
	}
	if !reloaded.LoggedIn() || reloaded.CurrentAccount().Token != "tok-abc-123" {
		t.Fatalf("SaveToken(bad) clobbered active session: %+v", reloaded.CurrentAccount())
	}

	// Valid SaveToken verifies via Profile and persists.
	acc, err := reloaded.SaveToken(ctx, "  tok-manual-999  ")
	if err != nil || acc.Nickname != "已验证用户" || acc.Token != "tok-manual-999" {
		t.Fatalf("SaveToken(valid) = %+v, err=%v", acc, err)
	}
	if gotDev := lastDeviceID.Load().(string); gotDev != firstDevID {
		t.Errorf("deviceId changed across reload: %q vs %q", gotDev, firstDevID)
	}

	// Expired profile response (code 10032) clears local token.
	expireProfile.Store(true)
	_, ok, err := reloaded.Profile(ctx)
	if err != nil || ok || reloaded.LoggedIn() {
		t.Fatalf("Profile expired should clear auth: ok=%v loggedIn=%v err=%v", ok, reloaded.LoggedIn(), err)
	}

	// Re-authenticate then test Logout clears token while keeping deviceId.
	expireProfile.Store(false)
	if _, err := reloaded.SaveToken(ctx, "tok-manual-999"); err != nil {
		t.Fatalf("re-login: %v", err)
	}
	if err := reloaded.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if !logoutCalled.Load() || reloaded.LoggedIn() {
		t.Fatalf("Logout state wrong: called=%v loggedIn=%v", logoutCalled.Load(), reloaded.LoggedIn())
	}
	afterLogout := New(Config{APIBase: srv.URL, ProfileDir: profileDir, Direct: true})
	if afterLogout.LoggedIn() {
		t.Fatalf("expected logged out after reload")
	}
	if _, err := afterLogout.QRStart(ctx); err != nil {
		t.Fatalf("QRStart after logout: %v", err)
	}
	if gotDev := lastDeviceID.Load().(string); gotDev != firstDevID {
		t.Errorf("deviceId not preserved after logout: %q vs %q", gotDev, firstDevID)
	}
}

func TestHistoryAndFavorites(t *testing.T) {
	var savedHistoryBody []map[string]any
	var favOps []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		switch r.URL.Path {
		case "/m-station/user/profile":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"user":{"id":7,"nickName":"u7"}}}`)
		case "/user/history/save":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &savedHistoryBody)
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":null}`)
		case "/user/history/list":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"total":1,"isEnd":true,"content":[{"seasonId":"58458","episodeId":"438434","episode":2,"title":"终极名单","verticalCoverUrl":"http://img.bwcgee.cn/v.jpg","dramaType":"TV","quality":"HD","seekToPosition":120000,"totalLen":3600000,"finish":false,"localTime":1796000000000}]}}`)
		case "/m-station/user/behavior/page":
			if r.URL.Query().Get("sort") != "CreateTime" || r.URL.Query().Get("order") != "DESC" {
				t.Errorf("unexpected favorites query: %s", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"results":[{"id":58458,"title":"终极名单","verticalUrl":"http://img.bwcgee.cn/f.jpg","dramaType":"TV","cornerMark":"4K"}]}}`)
		case "/m-station/behavior/add":
			favOps = append(favOps, r.Method+":"+r.URL.Query().Get("seasonId"))
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":null}`)
		case "/m-station/behavior/delete":
			favOps = append(favOps, r.Method+":"+r.URL.Query().Get("seasonId"))
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":null}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(Config{APIBase: srv.URL, Direct: true})

	// Logged-out guards.
	if _, err := c.History(ctx, 1, 20); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("History logged out = %v, want ErrNeedLogin", err)
	}
	if _, err := c.Favorites(ctx, 1, 20); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("Favorites logged out = %v, want ErrNeedLogin", err)
	}
	if err := c.SetFavorite(ctx, "58458", true); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("SetFavorite logged out = %v, want ErrNeedLogin", err)
	}
	if err := c.SaveHistory(ctx, HistoryItem{DramaID: "58458"}); err != nil {
		t.Fatalf("SaveHistory logged out should be no-op, got %v", err)
	}

	// Sign in and test authenticated behavior.
	if _, err := c.SaveToken(ctx, "tok-7"); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := c.SaveHistory(ctx, HistoryItem{
		DramaID:    "58458",
		EpisodeSID: "438434",
		EpisodeNo:  2,
		Title:      "终极名单",
		DramaType:  "TV",
		Quality:    "HD",
		Position:   120 * time.Second,
		Duration:   3600 * time.Second,
	}); err != nil {
		t.Fatalf("SaveHistory: %v", err)
	}
	if len(savedHistoryBody) != 1 || savedHistoryBody[0]["seekToPosition"] != float64(120000) || savedHistoryBody[0]["totalLen"] != float64(3600000) {
		t.Fatalf("unexpected SaveHistory payload: %+v", savedHistoryBody)
	}

	hist, err := c.History(ctx, 1, 20)
	if err != nil || len(hist.Items) != 1 {
		t.Fatalf("History = %+v err=%v", hist, err)
	}
	if hist.Items[0].Position != 120*time.Second || hist.Items[0].Duration != 3600*time.Second || hist.Items[0].EpisodeNo != 2 {
		t.Errorf("unexpected history item: %+v", hist.Items[0])
	}

	favs, err := c.Favorites(ctx, 1, 30)
	if err != nil || len(favs.Items) != 1 || favs.Items[0].ID != "58458" || favs.Items[0].CoverURL != "https://img.bwcgee.cn/f.jpg" {
		t.Fatalf("Favorites = %+v err=%v", favs, err)
	}
	if err := c.SetFavorite(ctx, "58458", true); err != nil {
		t.Fatalf("SetFavorite(true): %v", err)
	}
	if err := c.SetFavorite(ctx, "58458", false); err != nil {
		t.Fatalf("SetFavorite(false): %v", err)
	}
	if strings.Join(favOps, ",") != "POST:58458,DELETE:58458" {
		t.Errorf("unexpected favorite operations: %v", favOps)
	}
}

func TestDanmakuParsingAnd404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/produce/danmu/EPISODE/ep-ok":
			_, _ = io.WriteString(w, `[
				{"d":"第二条","p":"12.500,5,28,#FF00AA,1792674180711,0,222,dm-2,10,0,7"},
				{"d":"第一条","p":"2.000,1,25,16777215,1792674180711,0,111,dm-1,30,0,3"},
				{"d":"   ","p":"5.000,1,25,16777215,0,0,0,dm-empty,0,0,0"}
			]`)
		case "/v1/produce/danmu/choice/EPISODE/ep-choice":
			_, _ = io.WriteString(w, `[{"d":"精选弹幕","p":"3.500,1,25,14463824,1792674180711,0,333,dm-c,20,0,9"}]`)
		case "/v1/produce/danmu/EPISODE/ep-404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `Document not found`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/produce/danmu/EPISODE/ep-failover" {
			_, _ = io.WriteString(w, `[{"d":"备用弹幕","p":"1.000,1,25,16777215,0,0,444,dm-fb,0,0,1"}]`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fallback.Close()

	c := New(Config{DanmuBase: srv.URL, Direct: true})
	c.fallbackDanmuBase = fallback.URL
	ctx := context.Background()

	list, err := c.Danmaku(ctx, "ep-ok", false)
	if err != nil {
		t.Fatalf("Danmaku(ep-ok): %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 non-empty danmaku, got %d: %+v", len(list), list)
	}
	if list[0].Text != "第一条" || list[0].At != 2*time.Second || list[0].ID != "dm-1" || list[0].AuthorID != "111" || list[0].Color != 0xFFFFFF || list[0].Likes != 3 {
		t.Errorf("unexpected list[0]: %+v", list[0])
	}
	if list[1].Text != "第二条" || list[1].At != 12500*time.Millisecond || list[1].Mode != 5 || list[1].Color != 0xFF00AA || list[1].Likes != 7 {
		t.Errorf("unexpected list[1]: %+v", list[1])
	}

	choice, err := c.Danmaku(ctx, "ep-choice", true)
	if err != nil || len(choice) != 1 || choice[0].Text != "精选弹幕" {
		t.Fatalf("Danmaku(choice): %+v err=%v", choice, err)
	}

	empty, err := c.Danmaku(ctx, "ep-404", false)
	if err != nil || len(empty) != 0 {
		t.Fatalf("Danmaku(404) = %+v err=%v, want empty nil err", empty, err)
	}

	fb, err := c.Danmaku(ctx, "ep-failover", false)
	if err != nil || len(fb) != 1 || fb[0].Text != "备用弹幕" {
		t.Fatalf("Danmaku(failover) = %+v err=%v", fb, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestImageNormalizationAndHeaders(t *testing.T) {
	var seen []*http.Request
	c := New(Config{Direct: true})
	c.http = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("WEBP-BYTES")),
				Header:     make(http.Header),
			}, nil
		}),
	}

	ctx := context.Background()
	data, err := c.Image(ctx, "http://img.bwcgee.cn/friday/drama/cover.jpg")
	if err != nil || string(data) != "WEBP-BYTES" {
		t.Fatalf("Image failed: data=%q err=%v", string(data), err)
	}
	if _, err := c.Image(ctx, "http://img.bwcgee.cn/friday/drama/cover.jpg?x=1"); err != nil {
		t.Fatalf("Image existing query failed: %v", err)
	}

	if len(seen) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seen))
	}
	wantFirst := "https://img.bwcgee.cn/friday/drama/cover.jpg?imageMogr2/thumbnail/400x/strip/quality/70/format/webp"
	if seen[0].URL.String() != wantFirst {
		t.Errorf("first image url = %q, want %q", seen[0].URL.String(), wantFirst)
	}
	if seen[0].Header.Get("Referer") != DefaultWebReferer || seen[0].Header.Get("User-Agent") != DefaultUserAgent {
		t.Errorf("missing referer/ua: %+v", seen[0].Header)
	}
	if seen[1].URL.String() != "https://img.bwcgee.cn/friday/drama/cover.jpg?x=1" {
		t.Errorf("second image url duplicated query: %q", seen[1].URL.String())
	}

	// Verify MediaHeaders returns a fresh mutable map and MediaClient has no total timeout.
	h1 := c.MediaHeaders()
	h1["Referer"] = "mutated"
	if h2 := c.MediaHeaders(); h2["Referer"] != DefaultWebReferer {
		t.Errorf("MediaHeaders did not return fresh map")
	}
	if mc := c.MediaClient(); mc == nil || mc.Timeout != 0 {
		t.Errorf("MediaClient should have zero total timeout, got %+v", mc)
	}
}

func TestSearchAndComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		switch r.URL.Path {
		case "/m-station/search/drama":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"searchDramaList":[{"id":"16119","title":"<em>绝命毒师</em>：续命之徒","subtitle":"<em>番外</em>","cover":"http://img.bwcgee.cn/c.jpg","classify":"电影","area":"美国","year":"2019","score":"9.5","search_after":"483.39,16119"}]}}`)
		case "/m-station/comment/list":
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"total":5,"isEnd":false,"content":[{"id":"c1","createTime":1786268013008,"authorId":5229,"authorName":null,"content":"好看","likeCount":12,"replyCount":2,"author":{"id":5229,"nickName":"主评作者","headImgUrl":"http://img.bwcgee.cn/h.png"},"replies":[{"id":"r1","createTime":1787495610671,"authorId":888,"author":null,"authorName":"回复者","content":"同感","likeCount":3}]}]}}`)
		case "/m-station/comment/replies":
			if r.URL.Query().Get("id") != "c1" {
				t.Errorf("expected comment reply param id=c1, got %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"total":1,"isEnd":true,"content":[{"id":"r1","createTime":1787495610671,"authorName":"回复者","content":"同感","likeCount":3}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	ctx := context.Background()

	sr, err := c.Search(ctx, "绝命毒师", "", 1)
	if err != nil || len(sr.Items) != 1 {
		t.Fatalf("Search = %+v err=%v", sr, err)
	}
	if sr.Items[0].Title != "绝命毒师：续命之徒" || sr.Items[0].DramaType != "MOVIE" || sr.NextCursor != "483.39,16119" || !sr.HasMore {
		t.Errorf("unexpected search result: %+v", sr)
	}

	cm, err := c.Comments(ctx, "58458", 1, 20, "")
	if err != nil || len(cm.Items) != 1 {
		t.Fatalf("Comments = %+v err=%v", cm, err)
	}
	if cm.Items[0].Author != "主评作者" || cm.Items[0].Avatar != "https://img.bwcgee.cn/h.png" || len(cm.Items[0].Replies) != 1 || cm.Items[0].Replies[0].Author != "回复者" {
		t.Errorf("unexpected comment: %+v", cm.Items[0])
	}

	rep, err := c.CommentReplies(ctx, "c1", 1, 20)
	if err != nil || len(rep.Items) != 1 || rep.HasMore {
		t.Fatalf("CommentReplies = %+v err=%v", rep, err)
	}
}

func TestSMSLoginFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		var body map[string]string
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)

		switch r.URL.Path {
		case "/m-station/user/send/code":
			if body["mobile"] != "13800138000" {
				t.Errorf("unexpected mobile %q", body["mobile"])
			}
			switch body["rid"] {
			case "":
				_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"verificationCode":3001}}`)
			case "bad-rid":
				_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"verificationCode":3000}}`)
			case "good-rid":
				_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"verificationCode":0}}`)
			default:
				http.Error(w, "unexpected rid", http.StatusBadRequest)
			}
		case "/m-station/user/login":
			if body["mobile"] != "13800138000" || body["captcha"] != "123456" {
				t.Errorf("unexpected login body %+v", body)
			}
			_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"token":"rrtv-sms-tok","user":{"id":77,"nickName":"短信用户","headImgUrl":"http://img.bwcgee.cn/a.png","level":4},"vipMedal":{"isExpired":false,"endTime":"2027-01-01 00:00:00"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New(Config{ProfileDir: dir, APIBase: srv.URL, Direct: true})
	ctx := context.Background()

	if err := c.SendSMSCode(ctx, "13800138000", ""); !errors.Is(err, ErrCaptchaRequired) {
		t.Fatalf("SendSMSCode without rid err = %v, want ErrCaptchaRequired", err)
	}
	if err := c.SendSMSCode(ctx, "13800138000", "bad-rid"); !errors.Is(err, ErrCaptchaInvalid) {
		t.Fatalf("SendSMSCode with bad rid err = %v, want ErrCaptchaInvalid", err)
	}
	if err := c.SendSMSCode(ctx, "13800138000", "good-rid"); err != nil {
		t.Fatalf("SendSMSCode with good rid err = %v", err)
	}

	acc, err := c.LoginWithSMS(ctx, "13800138000", "123456")
	if err != nil {
		t.Fatalf("LoginWithSMS: %v", err)
	}
	if !c.LoggedIn() || acc.ID != "77" || acc.Nickname != "短信用户" || !acc.IsVIP || acc.Mobile != "13800138000" {
		t.Fatalf("unexpected account: %+v", acc)
	}

	// Persisted session reloads cleanly.
	c2 := New(Config{ProfileDir: dir, APIBase: srv.URL, Direct: true})
	if !c2.LoggedIn() || c2.CurrentAccount().Nickname != "短信用户" {
		t.Fatalf("reloaded SMS session failed: loggedIn=%v acc=%+v", c2.LoggedIn(), c2.CurrentAccount())
	}
}

func TestDramaSecondarySeasonMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		if r.URL.Path != "/m-station/drama/secondary" || r.URL.Query().Get("dramaId") != "58458" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"code":"0000","msg":"Success","data":{"dramaSeriesList":[`+
			`{"dramaId":39634,"dramaType":"TV","name":" 终极名单 ","seriesName":" 第一季 ","cover":"http://img.bwcgee.cn/s1.jpg"},`+
			`{"dramaId":53657,"dramaType":"TV","name":"终极名单：黑狼","seriesName":"黑狼","cover":"http://img.bwcgee.cn/sp.jpg"},`+
			`{"dramaId":58458,"dramaType":"TV","name":"终极名单","seriesName":"第二季","coverUrl":"http://img.bwcgee.cn/s2.jpg"},`+
			`{"dramaId":60000,"dramaType":"TV","name":"终极名单 特别篇","seriesName":"","cover":""}`+
			`],"favoriteStatus":"FAVORITE","likeCount":42}}`)
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	seasons, fav, likes, err := c.DramaSecondary(context.Background(), "58458")
	if err != nil {
		t.Fatalf("DramaSecondary: %v", err)
	}
	if !fav || likes != 42 {
		t.Fatalf("fav=%v likes=%d, want true/42", fav, likes)
	}
	want := []Season{
		{DramaID: "39634", Label: "第一季", Title: "终极名单", CoverURL: "https://img.bwcgee.cn/s1.jpg", DramaType: "TV"},
		{DramaID: "53657", Label: "黑狼", Title: "终极名单：黑狼", CoverURL: "https://img.bwcgee.cn/sp.jpg", DramaType: "TV"},
		{DramaID: "58458", Label: "第二季", Title: "终极名单", CoverURL: "https://img.bwcgee.cn/s2.jpg", DramaType: "TV"},
		{DramaID: "60000", Label: "", Title: "终极名单 特别篇", CoverURL: "", DramaType: "TV"},
	}
	if len(seasons) != len(want) {
		t.Fatalf("len(seasons) = %d, want %d: %+v", len(seasons), len(want), seasons)
	}
	for i := range want {
		if seasons[i] != want[i] {
			t.Errorf("seasons[%d] = %+v, want %+v", i, seasons[i], want[i])
		}
	}
}

// A channel's 猜你喜欢 section carries no dramas: HomePage hands it back as a
// flow, and RecommendFlow pages it the way web_pc does for 短剧 and the rest.
func TestHomeInfoFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySignedRequest(t, r)
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/m-station/app/page":
			_, _ = io.WriteString(w, `{"code":"0000","data":{"bannerTop":null,"sections":[`+
				`{"id":6972,"name":"猜你喜欢","sectionType":"PLAYLET_INFO_FLOW","sectionContents":[]}],"isEnd":true}}`)
		case r.URL.Path == "/m-station/group/recommend" && q.Get("componentType") == "PLAYLET_INFO_FLOW" && q.Get("componentId") == "6972" && q.Get("position") == "0":
			_, _ = io.WriteString(w, `{"code":"0000","data":{"content":[`+
				`{"recommendType":"DRAMA","recommendContent":{"dramaId":61481,"title":"阎王出山","dramaType":"PLAYLET"}},`+
				`{"recommendType":"AD","recommendContent":{"dramaId":1,"title":"广告"}}`+
				`],"end":false,"nextPosition":20}}`)
		case r.URL.Path == "/m-station/group/recommend" && q.Get("onlyDrama") == "true" && q.Get("componentId") == "2858" && q.Get("position") == "40":
			_, _ = io.WriteString(w, `{"code":"0000","data":{"content":[`+
				`{"recommendType":"DRAMA","recommendContent":{"dramaId":50115,"title":"无人区","dramaType":"MOVIE"}}],"end":false}}`)
		case r.URL.Path == "/m-station/group/recommend":
			_, _ = io.WriteString(w, `{"code":"0000","data":{"content":[],"end":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{APIBase: srv.URL, Direct: true})
	ctx := context.Background()
	hp, err := c.HomePage(ctx, "CHANNEL_PLAYLET", 1)
	if err != nil {
		t.Fatalf("HomePage: %v", err)
	}
	if hp.Flow == nil || *hp.Flow != (InfoFlow{ComponentID: "6972", Name: "猜你喜欢", Playlet: true}) || len(hp.Sections) != 0 {
		t.Fatalf("flow = %+v, sections = %+v", hp.Flow, hp.Sections)
	}

	fp, err := c.RecommendFlow(ctx, *hp.Flow, 0)
	if err != nil {
		t.Fatalf("RecommendFlow playlet: %v", err)
	}
	if len(fp.Items) != 1 || fp.Items[0].ID != "61481" || fp.Next != 20 || !fp.HasMore {
		t.Fatalf("playlet flow = %+v", fp)
	}

	fp, err = c.RecommendFlow(ctx, InfoFlow{ComponentID: "2858", Name: "猜你喜欢"}, 40)
	if err != nil {
		t.Fatalf("RecommendFlow movie: %v", err)
	}
	if len(fp.Items) != 1 || fp.Items[0].Title != "无人区" || fp.Next != 60 || !fp.HasMore {
		t.Fatalf("movie flow = %+v", fp)
	}

	fp, err = c.RecommendFlow(ctx, InfoFlow{ComponentID: "2858"}, 60)
	if err != nil || len(fp.Items) != 0 || fp.HasMore {
		t.Fatalf("flow end = %+v, %v", fp, err)
	}
}

func TestLive(t *testing.T) {
	if os.Getenv("DY_RR_LIVE") != "1" {
		t.Skip("set DY_RR_LIVE=1 to run live Renren Video smoke test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c := New(Config{
		ProfileDir:   t.TempDir(),
		Direct:       true,
		PreferAliCDN: true,
	})

	cats, err := c.Categories(ctx)
	if err != nil || len(cats) == 0 {
		t.Fatalf("Categories: len=%d err=%v", len(cats), err)
	}
	t.Logf("Categories: %d (first=%s/%s)", len(cats), cats[0].Name, cats[0].Position)

	hp, err := c.HomePage(ctx, cats[0].Position, 1)
	if err != nil || len(hp.Sections) == 0 {
		t.Fatalf("HomePage: banners=%d sections=%d err=%v", len(hp.Banners), len(hp.Sections), err)
	}
	t.Logf("HomePage: banners=%d sections=%d hasMore=%v", len(hp.Banners), len(hp.Sections), hp.HasMore)

	fp, err := c.FilterPanel(ctx)
	if err != nil || len(fp) == 0 {
		t.Fatalf("FilterPanel: len=%d err=%v", len(fp), err)
	}

	fs, err := c.FilterSearch(ctx, FilterQuery{Sort: "hot", Page: 1, Rows: 5})
	if err != nil || len(fs.Items) == 0 {
		t.Fatalf("FilterSearch: len=%d err=%v", len(fs.Items), err)
	}

	rh, err := c.RankHome(ctx)
	if err != nil || len(rh) == 0 || len(rh[0].Boards) == 0 {
		t.Fatalf("RankHome: len=%d err=%v", len(rh), err)
	}

	rl, err := c.RankList(ctx, rh[0].Boards[0].ID, 1, 5)
	if err != nil || len(rl.Items) == 0 {
		t.Fatalf("RankList: len=%d err=%v", len(rl.Items), err)
	}

	hs, err := c.HotSearch(ctx)
	if err != nil || len(hs) == 0 {
		t.Fatalf("HotSearch: len=%d err=%v", len(hs), err)
	}

	sr, err := c.Search(ctx, "绝命毒师", "", 5)
	if err != nil || len(sr.Items) == 0 {
		t.Fatalf("Search: len=%d err=%v", len(sr.Items), err)
	}
	if strings.Contains(sr.Items[0].Title, "<em>") {
		t.Errorf("Search title still contains HTML tags: %q", sr.Items[0].Title)
	}

	sugs, err := c.Suggest(ctx, "绝命")
	if err != nil || len(sugs) == 0 {
		t.Fatalf("Suggest: len=%d err=%v", len(sugs), err)
	}

	const dramaID = "58458"
	detail, err := c.DramaPage(ctx, dramaID, "AI4K", true)
	if err != nil {
		t.Fatalf("DramaPage(%s): %v", dramaID, err)
	}
	if detail.Drama.Title == "" || len(detail.Episodes) == 0 || detail.InitialPlay == nil || detail.InitialPlay.URL == "" {
		t.Fatalf("DramaPage incomplete: title=%q eps=%d play=%+v", detail.Drama.Title, len(detail.Episodes), detail.InitialPlay)
	}
	if !strings.HasPrefix(detail.InitialPlay.URL, "https://") {
		t.Errorf("unexpected decrypted play url: %q", detail.InitialPlay.URL)
	}
	t.Logf("DramaPage: %q eps=%d quality=%s url=%s", detail.Drama.Title, len(detail.Episodes), detail.InitialPlay.Quality, detail.InitialPlay.URL[:min(80, len(detail.InitialPlay.URL))])

	intro, err := c.DramaIntro(ctx, dramaID)
	if err != nil || intro == "" {
		t.Fatalf("DramaIntro: len=%d err=%v", len(intro), err)
	}

	seasons, _, _, err := c.DramaSecondary(ctx, dramaID)
	if err != nil || len(seasons) == 0 {
		t.Fatalf("DramaSecondary: seasons=%d err=%v", len(seasons), err)
	}

	rec, err := c.DramaRecommend(ctx, dramaID)
	if err != nil || len(rec) == 0 {
		t.Fatalf("DramaRecommend: len=%d err=%v", len(rec), err)
	}

	// Sequential ResolvePlay tests pacing (no HTTP 429) and Ali CDN URL decryption.
	pb, err := c.ResolvePlay(ctx, dramaID, detail.Episodes[0].SID, "AI4K", true)
	if err != nil || !strings.HasPrefix(pb.URL, "https://") {
		t.Fatalf("ResolvePlay: url=%q err=%v", pb.URL, err)
	}

	dm, err := c.Danmaku(ctx, detail.Episodes[0].SID, false)
	if err != nil {
		t.Fatalf("Danmaku: %v", err)
	}
	t.Logf("Danmaku count: %d", len(dm))

	cm, err := c.Comments(ctx, dramaID, 1, 5, "likeCount")
	if err != nil || len(cm.Items) == 0 {
		t.Fatalf("Comments: len=%d err=%v", len(cm.Items), err)
	}
	if cm.Items[0].ReplyCount > 0 {
		rep, err := c.CommentReplies(ctx, cm.Items[0].ID, 1, 5)
		if err != nil || len(rep.Items) == 0 {
			t.Fatalf("CommentReplies(%s): len=%d err=%v", cm.Items[0].ID, len(rep.Items), err)
		}
		t.Logf("CommentReplies: %d (total=%d)", len(rep.Items), rep.Total)
	}

	qr, err := c.QRStart(ctx)
	if err != nil || !strings.HasPrefix(qr.Mark, "PC_QR_CODE::") {
		t.Fatalf("QRStart: %+v err=%v", qr, err)
	}

	img, err := c.Image(ctx, detail.Drama.CoverURL)
	if err != nil || len(img) < 100 {
		t.Fatalf("Image(%s): bytes=%d err=%v", detail.Drama.CoverURL, len(img), err)
	}
	t.Logf("Image fetched: %d bytes", len(img))
}
