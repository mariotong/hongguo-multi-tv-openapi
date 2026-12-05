package yt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractVideoID(t *testing.T) {
	cases := map[string]string{
		"M7lc1UVf-VE":                                 "M7lc1UVf-VE",
		"https://www.youtube.com/watch?v=LXb3EKWsInQ": "LXb3EKWsInQ",
		"https://youtu.be/dQw4w9WgXcQ?t=42":           "dQw4w9WgXcQ",
		"https://www.youtube.com/shorts/abcdefghijk":  "abcdefghijk",
		"https://www.youtube.com/live/rFZHOHl-L8A":    "rFZHOHl-L8A",
		"youtube.com/embed/M7lc1UVf-VE":               "M7lc1UVf-VE",
		"not a video":                                 "",
		"https://example.com/watch?v=M7lc1UVf-VE":     "",
	}
	for in, want := range cases {
		if got := ExtractVideoID(in); got != want {
			t.Fatalf("ExtractVideoID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPickFormatsCodecConstraints(t *testing.T) {
	fmts := []Format{
		{Itag: 313, MimeType: `video/webm; codecs="vp9"`, Codecs: "vp9", Height: 2160, Bitrate: 15_000_000, IsVideo: true},
		{Itag: 401, MimeType: `video/mp4; codecs="av01.0.12M.08"`, Codecs: "av01.0.12M.08", Height: 2160, Bitrate: 12_000_000, IsVideo: true},
		{Itag: 137, MimeType: `video/mp4; codecs="avc1.640028"`, Codecs: "avc1.640028", Height: 1080, FPS: 30, Bitrate: 4_000_000, IsVideo: true},
		{Itag: 136, MimeType: `video/mp4; codecs="avc1.4D401F"`, Codecs: "avc1.4D401F", Height: 720, FPS: 30, Bitrate: 2_000_000, IsVideo: true},
		{Itag: 251, MimeType: `audio/webm; codecs="opus"`, Codecs: "opus", Bitrate: 160_000, IsAudio: true},
		{Itag: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, Codecs: "mp4a.40.2", Bitrate: 128_000, IsAudio: true},
		{Itag: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, Codecs: "mp4a.40.2", Bitrate: 130_000, IsDRC: true, IsAudio: true},
	}

	// Default H.264-only (Windows & M1/M2 macOS): picks 1080p AVC + non-DRC AAC 140.
	v, a := PickFormats(fmts, 0, true, false)
	if v == nil || v.Itag != 137 {
		t.Fatalf("expected avc1 1080p itag=137, got %+v", v)
	}
	if a == nil || a.Itag != 140 || a.IsDRC {
		t.Fatalf("expected non-DRC mp4a itag=140, got %+v", a)
	}
	heights := AvailableHeights(fmts, false)
	if len(heights) != 2 || heights[0] != 1080 || heights[1] != 720 {
		t.Fatalf("AvailableHeights(allowAV1=false) = %v, want [1080 720]", heights)
	}

	// M3+ macOS with allowAV1=true: allows 4K AV1.
	v4k, _ := PickFormats(fmts, 2160, false, true)
	if v4k == nil || v4k.Itag != 401 {
		t.Fatalf("expected av01 2160p itag=401, got %+v", v4k)
	}
}

func TestMockInnerTubeWatchSearchCommentsAndSubtitles(t *testing.T) {
	cfgB64 := base64.StdEncoding.EncodeToString([]byte("ustreamer-test"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/watch"):
			html := `<html><script>
ytcfg.set({"INNERTUBE_CLIENT_VERSION":"2.20261125.00.00","VISITOR_DATA":"vis123","DATASYNC_ID":"ds||123","PLAYER_JS_URL":"/s/player/abc12345/base.js"});
window.ytAtN({R:'{"bgChallenge":{"program":"prog1","globalName":"bgGlobal","interpreterUrl":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//www.google.com/js/th/test.js"}}}'});
var ytInitialPlayerResponse = {"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"M7lc1UVf-VE","title":"Demo Video","author":"Demo Chan","channelId":"UC1234567890123456789012","lengthSeconds":"125","shortDescription":"0:00 Intro\n0:30 Main\n1:00 End"},"streamingData":{"serverAbrStreamingUrl":"https://rr1.googlevideo.com/videoplayback?n=abc","adaptiveFormats":[{"itag":137,"mimeType":"video/mp4; codecs=\"avc1.640028\"","width":1920,"height":1080,"fps":30,"bitrate":3000000,"lastModified":"1700000000"},{"itag":140,"mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":128000,"audioChannels":2,"lastModified":"1700000000"}]},"playerConfig":{"mediaCommonConfig":{"mediaUstreamerRequestConfig":{"videoPlaybackUstreamerConfig":"` + cfgB64 + `"}}},"captions":{"playerCaptionsTracklistRenderer":{"captionTracks":[{"baseUrl":"` + srv.URL + `/timedtext","languageCode":"en","name":{"simpleText":"English"}}]}}};
var ytInitialData = {"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[{"itemSectionRenderer":{"sectionIdentifier":"comment-item-section","contents":[{"continuationItemRenderer":{"continuationEndpoint":{"continuationCommand":{"token":"cmt-tok-1"}}}}]}}]}},"secondaryResults":{"secondaryResults":{"results":[{"lockupViewModel":{"contentType":"LOCKUP_CONTENT_TYPE_VIDEO","contentId":"LXb3EKWsInQ","metadata":{"lockupMetadataViewModel":{"title":{"content":"Related Lockup"},"metadata":{"contentMetadataViewModel":{"metadataRows":[{"metadataParts":[{"text":{"content":"Rel Author"}}]},{"metadataParts":[{"text":{"content":"10K views"}}]}]}}}}}}]}}}}};
</script></html>`
			_, _ = w.Write([]byte(html))
		case strings.HasPrefix(r.URL.Path, "/youtubei/v1/search"):
			_, _ = w.Write([]byte(`{"contents":{"twoColumnSearchResultsRenderer":{"primaryContents":{"sectionListRenderer":{"contents":[{"itemSectionRenderer":{"contents":[{"videoRenderer":{"videoId":"LXb3EKWsInQ","title":{"runs":[{"text":"4K Nature"}]},"ownerText":{"runs":[{"text":"Earth"}]},"lengthText":{"simpleText":"5:14"}}}]}}]}}}}}`))
		case strings.HasPrefix(r.URL.Path, "/youtubei/v1/next"):
			_, _ = w.Write([]byte(`{"onResponseReceivedEndpoints":[{"reloadContinuationItemsCommand":{"continuationItems":[{"commentThreadRenderer":{"commentViewModel":{"commentViewModel":{"commentKey":"ck1"}}}}]}}],"frameworkUpdates":{"entityBatchUpdate":{"mutations":[{"entityKey":"ck1","payload":{"commentEntityPayload":{"properties":{"commentId":"cid1","content":{"content":"Awesome video!"},"publishedTime":"1 day ago"},"author":{"displayName":"Alice","channelId":"UCalice"},"toolbar":{"likeCountNotliked":"42","replyCount":"3"}}}}]}}}`))
		case strings.HasPrefix(r.URL.Path, "/complete/search"):
			_, _ = w.Write([]byte(`window.google.ac.h(["go",[["golang",0],["go tutorial",0]]])`))
		case strings.HasPrefix(r.URL.Path, "/timedtext"):
			_, _ = w.Write([]byte(`{"events":[{"tStartMs":1000,"dDurationMs":2500,"segs":[{"utf8":"Hello world"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{
		ProfileDir: t.TempDir(),
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
		SuggestURL: srv.URL,
	})

	ws, err := c.Watch(context.Background(), "M7lc1UVf-VE")
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if ws.Detail.Title != "Demo Video" || len(ws.Formats) != 2 || string(ws.UstreamerConfig) != "ustreamer-test" {
		t.Fatalf("unexpected WatchSession: title=%q fmts=%d cfg=%q", ws.Detail.Title, len(ws.Formats), string(ws.UstreamerConfig))
	}
	if ws.BgChallenge == nil || ws.BgChallenge.Program != "prog1" || ws.BgChallenge.GlobalName != "bgGlobal" {
		t.Fatalf("unexpected BgChallenge: %+v", ws.BgChallenge)
	}
	if len(ws.Detail.Chapters) != 3 || ws.Detail.Chapters[1].StartSec != 30 {
		t.Fatalf("unexpected chapters: %+v", ws.Detail.Chapters)
	}
	if len(ws.Detail.Related) != 1 || ws.Detail.Related[0].ID != "LXb3EKWsInQ" {
		t.Fatalf("expected lockupViewModel related video, got %+v", ws.Detail.Related)
	}
	if ws.Detail.CommentsToken != "cmt-tok-1" {
		t.Fatalf("CommentsToken = %q, want cmt-tok-1", ws.Detail.CommentsToken)
	}

	cp, err := c.Comments(context.Background(), ws.Detail.CommentsToken)
	if err != nil || len(cp.Items) != 1 || cp.Items[0].Author != "Alice" || cp.Items[0].Text != "Awesome video!" {
		t.Fatalf("unexpected Comments: err=%v page=%+v", err, cp)
	}

	sp, err := c.Search(context.Background(), "nature", "")
	if err != nil || len(sp.Items) != 1 || sp.Items[0].ID != "LXb3EKWsInQ" {
		t.Fatalf("unexpected Search: err=%v page=%+v", err, sp)
	}

	sugs, err := c.Suggest(context.Background(), "go")
	if err != nil || len(sugs) != 2 || sugs[0] != "golang" {
		t.Fatalf("unexpected Suggest: err=%v sugs=%v", err, sugs)
	}

	cues, err := c.FetchSubtitles(context.Background(), ws.Subtitles[0])
	if err != nil || len(cues) != 1 || cues[0].Text != "Hello world" {
		t.Fatalf("unexpected Subtitles: err=%v cues=%+v", err, cues)
	}
}

func TestOAuthDeviceLoginRefreshAndTVTileParsing(t *testing.T) {
	pollCalls := 0
	refreshCalls := 0
	var lastAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv":
			_, _ = w.Write([]byte(`var oa={clientId:"861556708454-testdevice.apps.googleusercontent.com",u:"testsecret"};"INNERTUBE_CLIENT_VERSION":"7.20261129.00.00"`))
		case "/o/oauth2/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dev-code-1","user_code":"ABC-DEF-GHI","expires_in":1800,"interval":5,"verification_url":"https://www.google.com/device"}`))
		case "/o/oauth2/token":
			pollCalls++
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["grant_type"] == "refresh_token" {
				refreshCalls++
				_, _ = w.Write([]byte(`{"access_token":"tok-refreshed","expires_in":3600}`))
				return
			}
			if pollCalls == 1 {
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tok-initial","refresh_token":"ref-123","expires_in":3600}`))
		case "/youtubei/v1/account/accounts_list":
			lastAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"actions":[{"getMultiPageMenuAction":{"menu":{"multiPageMenuRenderer":{"sections":[{"accountSectionListRenderer":{"contents":[{"accountItemSectionRenderer":{"contents":[{"accountItem":{"accountName":{"simpleText":"Alice YT"},"channelHandle":{"simpleText":"@aliceyt"},"accountPhoto":{"thumbnails":[{"url":"https://yt3.ggpht.com/a.jpg"}]},"isSelected":true}}]}}]}}]}}}}]}`))
		case "/youtubei/v1/browse":
			lastAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"contents":{"tvBrowseRenderer":{"content":{"tvSurfaceContentRenderer":{"content":{"sectionListRenderer":{"contents":[{"shelfRenderer":{"content":{"horizontalListRenderer":{"items":[{"tileRenderer":{"contentType":"TILE_CONTENT_TYPE_VIDEO","contentId":"M7lc1UVf-VE","header":{"tileHeaderRenderer":{"thumbnail":{"thumbnails":[{"url":"https://i.ytimg.com/vi/M7lc1UVf-VE/hqdefault.jpg"}]},"thumbnailOverlays":[{"thumbnailOverlayTimeStatusRenderer":{"text":{"simpleText":"12:34"}}}]}},"metadata":{"tileMetadataRenderer":{"title":{"simpleText":"TV Personalized Video"},"lines":[{"lineRenderer":{"items":[{"lineItemRenderer":{"text":{"runs":[{"text":"Creator TV","navigationEndpoint":{"browseEndpoint":{"browseId":"UCcreator123"}}}]}}}]}},{"lineRenderer":{"items":[{"lineItemRenderer":{"text":{"simpleText":"50万次观看"}}},{"lineItemRenderer":{"text":{"runs":[{"text":"•"}]}}},{"lineItemRenderer":{"text":{"simpleText":"3天前"}}}]}}]}},"onSelectCommand":{"watchEndpoint":{"videoId":"M7lc1UVf-VE"}}}}],"continuations":[{"nextContinuationData":{"continuation":"row-next"}}]}}}}],"continuations":[{"nextContinuationData":{"continuation":"tv-next-1"}}]}}}}}}}`))
		case "/youtubei/v1/next":
			_, _ = w.Write([]byte(`{"contents":{"singleColumnWatchNextResults":{"results":{"results":{"contents":[{"itemSectionRenderer":{"contents":[{"videoMetadataRenderer":{"owner":{"videoOwnerRenderer":{"thumbnail":{"thumbnails":[{"url":"https://yt3.ggpht.com/other=s48","width":48},{"url":"https://yt3.ggpht.com/other=s88","width":88}]},"navigationEndpoint":{"browseEndpoint":{"browseId":"UCother456"}}}}}}]}}]}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	c := New(Config{ProfileDir: dir, HTTPClient: srv.Client(), BaseURL: srv.URL})
	c.nowFn = func() time.Time { return now }

	code, err := c.StartDeviceLogin(context.Background())
	if err != nil {
		t.Fatalf("StartDeviceLogin: %v", err)
	}
	if code.UserCode != "ABC-DEF-GHI" || !strings.Contains(code.ActivateURL, "user_code=ABC-DEF-GHI") {
		t.Fatalf("unexpected DeviceAuthCode: %+v", code)
	}

	// First poll: pending
	p1, err := c.PollDeviceLogin(context.Background(), code.DeviceCode)
	if err != nil || p1.Status != DeviceAuthWaiting {
		t.Fatalf("first poll = %+v, err=%v", p1, err)
	}

	// Second poll: approved + account loaded
	p2, err := c.PollDeviceLogin(context.Background(), code.DeviceCode)
	if err != nil || p2.Status != DeviceAuthSuccess || p2.Account.Name != "Alice YT" {
		t.Fatalf("second poll = %+v, err=%v", p2, err)
	}
	if !c.HasSession() {
		t.Fatal("expected HasSession() true after OAuth login")
	}

	// Reload from disk on fresh Client and advance clock past expiry -> auto refresh + TV tile parsing.
	c2 := New(Config{ProfileDir: dir, HTTPClient: srv.Client(), BaseURL: srv.URL})
	c2.nowFn = func() time.Time { return now.Add(2 * time.Hour) }
	if !c2.HasSession() || c2.CurrentAccount().Name != "Alice YT" {
		t.Fatalf("persisted session not restored: has=%v acc=%+v", c2.HasSession(), c2.CurrentAccount())
	}
	page, err := c2.Home(context.Background(), "")
	if err != nil {
		t.Fatalf("Home with OAuth refresh: %v", err)
	}
	if refreshCalls != 1 || lastAuth != "Bearer tok-refreshed" {
		t.Fatalf("expected auto refresh: refreshCalls=%d lastAuth=%q", refreshCalls, lastAuth)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "M7lc1UVf-VE" || page.Items[0].Author != "Creator TV" || page.Items[0].ChannelID != "UCcreator123" || page.Continuation != "tv-next-1" {
		t.Fatalf("unexpected TVHTML5 Home page: %+v", page)
	}
	if v := page.Items[0]; v.ViewText != "50万次观看" || v.PublishText != "3天前" {
		t.Fatalf("views and date of a TV tile: %q, %q", v.ViewText, v.PublishText)
	}

	// The TV tile names its author but has no avatar: the video's TV watch-next has it.
	items := []Video{{ID: "dQw4w9WgXcQ", Title: "Other", Author: "Other"}}
	c2.FillOwners(context.Background(), items)
	if items[0].AuthorAvatar != "https://yt3.ggpht.com/other=s88" || items[0].ChannelID != "UCother456" {
		t.Fatalf("owner of a TV tile: %+v", items[0])
	}
}

// With a web sign-in the home is the account's: the web app's browse, sent
// with the cookies and their SAPISIDHASH, not the anonymous topic wall.
func TestHomeUsesWebSignIn(t *testing.T) {
	const signedIn = "SID=s; SAPISID=abc/def"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/youtubei/v1/browse" || r.Header.Get("Cookie") != signedIn || !strings.HasPrefix(r.Header.Get("Authorization"), "SAPISIDHASH ") {
			http.Error(w, "anonymous", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"contents":{"richGridRenderer":{"contents":[{"richItemRenderer":{"content":{"lockupViewModel":{"contentType":"LOCKUP_CONTENT_TYPE_VIDEO","contentId":"LXb3EKWsInQ","metadata":{"lockupMetadataViewModel":{"title":{"content":"For You"}}}}}}},{"continuationItemRenderer":{"continuationEndpoint":{"continuationCommand":{"token":"home-2"}}}}]}}}`))
	}))
	defer srv.Close()

	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL, WebCookies: func() string { return signedIn }})
	if !c.HasSession() {
		t.Fatal("a web sign-in is a session")
	}
	page, err := c.Home(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Title != "For You" || page.Continuation != "home-2" {
		t.Fatalf("home = %+v", page)
	}
}

// A track is translated by YouTube only for the web sign-in, which asks for
// it with tlang and the cookies; without one there is nothing to ask with.
func TestTranslatedSubtitlesNeedWebSignIn(t *testing.T) {
	const signedIn = "SID=s; SAPISID=abc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tlang") != "zh-Hans" || r.Header.Get("Cookie") != signedIn {
			http.Error(w, "Sorry...", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"events":[{"tStartMs":3919,"dDurationMs":2000,"segs":[{"utf8":"今天"}]}]}`))
	}))
	defer srv.Close()
	track := SubtitleTrack{Lang: "ko", BaseURL: srv.URL + "/api/timedtext?v=n1EMIDignbs&lang=ko", TranslateTo: "zh-Hans"}

	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL, WebCookies: func() string { return signedIn }})
	cues, err := c.FetchSubtitles(context.Background(), track)
	if err != nil || len(cues) != 1 || cues[0].Text != "今天" || cues[0].Start != 3919*time.Millisecond {
		t.Fatalf("translated = %+v, %v", cues, err)
	}
	if _, err := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL}).FetchSubtitles(context.Background(), track); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("without a sign-in: %v", err)
	}
}

func TestWatchUsesWebSignInWhenYouTubeWantsOne(t *testing.T) {
	const signedIn = "SAPISID=abc; LOGIN_INFO=xyz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		player := `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you’re not a bot"}}`
		if r.Header.Get("Cookie") == signedIn {
			player = `{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"M7lc1UVf-VE","title":"Demo"},"streamingData":{"serverAbrStreamingUrl":"https://rr1.googlevideo.com/videoplayback"}}`
		}
		_, _ = w.Write([]byte(`<script>var ytInitialPlayerResponse = ` + player + `;</script>`))
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name     string
		cookies  func() string
		wantSign bool
	}{
		{"no web sign-in", nil, true},
		{"web sign-in empty", func() string { return "" }, true},
		{"web sign-in", func() string { return signedIn }, false},
	} {
		c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL, WebCookies: tc.cookies})
		ws, err := c.Watch(context.Background(), "M7lc1UVf-VE")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ws.NeedSignIn != tc.wantSign || (ws.ServerABRURL != "") == tc.wantSign {
			t.Fatalf("%s: NeedSignIn=%v sabr=%q err=%q", tc.name, ws.NeedSignIn, ws.ServerABRURL, ws.PlayabilityErr)
		}
	}
}

func TestWatchFastPlayerPathAndAsyncDetail(t *testing.T) {
	cfgB64 := base64.StdEncoding.EncodeToString([]byte("fast-cfg"))
	var watchHits, playerHits, webNextHits, tvNextHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			watchHits++
			http.Error(w, "should not fetch /watch when sts is valid", http.StatusInternalServerError)
		case "/youtubei/v1/player":
			playerHits++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if sts := asInt(getPath(body, "playbackContext", "contentPlaybackContext", "signatureTimestamp")); sts != 20779 {
				t.Errorf("signatureTimestamp = %d, want 20779", sts)
			}
			_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"M7lc1UVf-VE","title":"Fast Video","author":"Fast Chan","channelId":"UCfast1234567890123456","lengthSeconds":"180","shortDescription":"0:00 Intro\n0:30 Body\n1:00 Outro"},"streamingData":{"serverAbrStreamingUrl":"https://rr1.googlevideo.com/videoplayback?n=abc","adaptiveFormats":[{"itag":137,"mimeType":"video/mp4; codecs=\"avc1.640028\"","width":1920,"height":1080,"fps":30,"bitrate":3000000}]},"playerConfig":{"mediaCommonConfig":{"mediaUstreamerRequestConfig":{"videoPlaybackUstreamerConfig":"` + cfgB64 + `"}}}}`))
		case "/youtubei/v1/next":
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				tvNextHits++
				_, _ = w.Write([]byte(`{"contents":{"likeButtonRenderer":{"target":{"videoId":"M7lc1UVf-VE"},"likeStatus":"LIKE"},"subscribeButtonRenderer":{"channelId":"UCfast1234567890123456","subscribed":true}}}`))
				return
			}
			webNextHits++
			_, _ = w.Write([]byte(`{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[{"videoPrimaryInfoRenderer":{"viewCount":{"videoViewCountRenderer":{"shortViewCount":{"simpleText":"1.2M views"}}}}},{"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":{"subscriberCountText":{"simpleText":"500K subscribers"}}}}},{"itemSectionRenderer":{"sectionIdentifier":"comment-item-section","contents":[{"continuationItemRenderer":{"continuationEndpoint":{"continuationCommand":{"token":"tok-async"}}}}]}}]}},"secondaryResults":{"secondaryResults":{"results":[{"lockupViewModel":{"contentType":"LOCKUP_CONTENT_TYPE_VIDEO","contentId":"LXb3EKWsInQ","metadata":{"lockupMetadataViewModel":{"title":{"content":"Next Vid"}}}}}]}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{ProfileDir: t.TempDir(), HTTPClient: srv.Client(), BaseURL: srv.URL})
	c.mu.Lock()
	c.session.OAuth = &oauthToken{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour)}
	c.mu.Unlock()
	if got := ExtractSTS(`foo={signatureTimestamp:20779,bar:1}`); got != 20779 {
		t.Fatalf("ExtractSTS = %d, want 20779", got)
	}
	c.SetSigning(srv.URL+"/s/player/abc/base.js", 20779)

	ws, err := c.Watch(context.Background(), "M7lc1UVf-VE")
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if watchHits != 0 || playerHits != 1 || webNextHits != 0 || tvNextHits != 0 {
		t.Fatalf("hits after Watch: watch=%d player=%d webNext=%d tvNext=%d", watchHits, playerHits, webNextHits, tvNextHits)
	}
	if !ws.DetailPending || !ws.AccountPending || ws.PlayerJSURL != srv.URL+"/s/player/abc/base.js" {
		t.Fatalf("unexpected fast WatchSession flags: detailPending=%v accountPending=%v js=%q", ws.DetailPending, ws.AccountPending, ws.PlayerJSURL)
	}
	if ws.Detail.Title != "Fast Video" || len(ws.Detail.Chapters) != 3 {
		t.Fatalf("unexpected basic detail: title=%q chapters=%d", ws.Detail.Title, len(ws.Detail.Chapters))
	}

	det, err := c.WatchDetail(context.Background(), ws.VideoID, ws.Detail.ChannelID, ws.DetailPending)
	if err != nil {
		t.Fatalf("WatchDetail: %v", err)
	}
	if webNextHits != 1 || tvNextHits != 1 {
		t.Fatalf("WatchDetail hits: webNext=%d tvNext=%d", webNextHits, tvNextHits)
	}
	if det.CommentsToken != "tok-async" || len(det.Related) != 1 || !det.Liked || !det.Subscribed || det.SubCountText != "500K subscribers" {
		t.Fatalf("unexpected WatchDetail: %+v", det)
	}
}

func TestWatchFastPlayerFallsBackOnStaleSTS(t *testing.T) {
	var playerHits, watchHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			playerHits++
			_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"UNPLAYABLE","reason":"stale sts"}}`))
		case "/watch":
			watchHits++
			_, _ = w.Write([]byte(`<script>ytcfg.set({"INNERTUBE_CLIENT_VERSION":"2.20261125.00.00","PLAYER_JS_URL":"/s/player/new/base.js"});var ytInitialPlayerResponse = {"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"M7lc1UVf-VE","title":"Fallback"},"streamingData":{"serverAbrStreamingUrl":"https://rr1.googlevideo.com/videoplayback"}};</script>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL})
	c.SetSigning(srv.URL+"/s/player/old/base.js", 19999)
	ws, err := c.Watch(context.Background(), "M7lc1UVf-VE")
	if err != nil {
		t.Fatalf("Watch fallback: %v", err)
	}
	if playerHits != 1 || watchHits != 1 || ws.Detail.Title != "Fallback" || ws.DetailPending {
		t.Fatalf("unexpected fallback result: playerHits=%d watchHits=%d title=%q pending=%v", playerHits, watchHits, ws.Detail.Title, ws.DetailPending)
	}
	// Stale sts was cleared, so a second Watch goes directly to /watch without retrying /player.
	if _, err := c.Watch(context.Background(), "M7lc1UVf-VE"); err != nil {
		t.Fatalf("second Watch: %v", err)
	}
	if playerHits != 1 || watchHits != 2 {
		t.Fatalf("expected stale sts cleared: playerHits=%d watchHits=%d", playerHits, watchHits)
	}
}

func TestWatchSendsFailedTVPlayerOnce(t *testing.T) {
	const loginRequired = `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you’re not a bot"}}`
	for _, watchStatus := range []int{http.StatusOK, http.StatusInternalServerError} {
		var tvHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/youtubei/v1/player":
				if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
					tvHits.Add(1)
				}
				_, _ = w.Write([]byte(loginRequired))
			case "/watch":
				w.WriteHeader(watchStatus)
				_, _ = w.Write([]byte(`<script>var ytInitialPlayerResponse = ` + loginRequired + `;</script>`))
			default:
				http.NotFound(w, r)
			}
		}))
		c := New(Config{ProfileDir: t.TempDir(), HTTPClient: srv.Client(), BaseURL: srv.URL})
		c.mu.Lock()
		c.session.OAuth = &oauthToken{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour)}
		c.mu.Unlock()
		c.SetSigning(srv.URL+"/s/player/abc/base.js", 20779)
		_, _ = c.Watch(context.Background(), "M7lc1UVf-VE")
		srv.Close()
		if n := tvHits.Load(); n != 1 {
			t.Fatalf("/watch HTTP %d: TV /player sent %d times, want 1", watchStatus, n)
		}
	}
}
