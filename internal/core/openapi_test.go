package core

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestOpenAPISpecDualPrefixMediaProxyAndKeyMasking(t *testing.T) {
	cdn := fakeCDN(t)
	fake := &fakeHGOpenAPI{cdn: cdn.URL}
	swap(t, &newHGOpenAPIService, func(string, string) (hgOpenAPIService, error) { return fake, nil })

	c := startCore(t, Config{
		ExposeMediaOnAPI: true,
		StaticToken:      "multi-static-key",
		HongguoAPIBase:   "https://hongguo.example.com",
		HongguoAPIKey:    "hgk_upstream_secret",
		AuthCheck: func(tok string) bool {
			return tok == "extra-valid-key"
		},
	})

	// 1. /health is unauthenticated.
	resp, err := http.Get(c.Info().APIBaseURL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || health["status"] != "ok" || health["hongguoApiKeyConfigured"] != true {
		t.Fatalf("health = %d %+v", resp.StatusCode, health)
	}

	// 2. /openapi.json requires auth, succeeds with either StaticToken or AuthCheck key.
	resp, err = http.Get(c.Info().APIBaseURL + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth /openapi.json, got %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, c.Info().APIBaseURL+"/openapi.json", nil)
	req.Header.Set("Authorization", "Bearer extra-valid-key")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&spec)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || spec["openapi"] != "3.1.1" {
		t.Fatalf("openapi.json = %d %+v", resp.StatusCode, spec)
	}
	paths, _ := spec["paths"].(map[string]any)
	for _, p := range []string{"/v1/modes", "/v1/modes/{mode}/feed", "/v1/play", "/v1/media/{path}", "/v1/search"} {
		if _, ok := paths[p]; !ok {
			t.Fatalf("openapi.json missing path %s", p)
		}
	}

	// 3. /v1/settings must NEVER return plaintext hongguoApiKey.
	var st Settings
	if code := call(t, c, "GET", "/v1/settings", nil, &st); code != http.StatusOK {
		t.Fatalf("GET /v1/settings = %d", code)
	}
	if !st.HongguoAPIKeyConfigured || st.HongguoAPIKey != "" || st.HongguoAPIBase != "https://hongguo.example.com" {
		t.Fatalf("settings = %+v", st)
	}

	// 4. POST /v1/play exposes same-origin /v1/media/s/... URL that streams with Bearer auth and Range.
	var session PlaySession
	if code := call(t, c, "POST", "/v1/play", PlayRequest{Source: ModeHongguo, ID: "700001", EpisodeIndex: 0}, &session); code != http.StatusOK {
		t.Fatalf("POST /v1/play = %d", code)
	}
	if !strings.HasPrefix(session.StreamURL, c.Info().APIBaseURL+"/v1/media/s/") {
		t.Fatalf("expected same-origin /v1/media/s/ url, got %q", session.StreamURL)
	}
	mreq, _ := http.NewRequest(http.MethodGet, session.StreamURL, nil)
	mreq.Header.Set("Authorization", "Bearer multi-static-key")
	mreq.Header.Set("Range", "bytes=0-9")
	mresp, err := http.DefaultClient.Do(mreq)
	if err != nil {
		t.Fatal(err)
	}
	chunk, _ := io.ReadAll(mresp.Body)
	mresp.Body.Close()
	if mresp.StatusCode != http.StatusPartialContent || string(chunk) != "FAKE-VIDEO" {
		t.Fatalf("media proxy range = %d %q", mresp.StatusCode, string(chunk))
	}

	// 5. Unauthenticated /health hides remoteWebUrl, authenticated /v1/health exposes it,
	//    and /remote enforces the 128-bit remoteKey.
	if health["remoteWebUrl"] != "" {
		t.Fatalf("unauthenticated /health must not leak remoteWebUrl, got %v", health["remoteWebUrl"])
	}
	var authHealth map[string]any
	if code := call(t, c, "GET", "/v1/health", nil, &authHealth); code != http.StatusOK {
		t.Fatalf("GET /v1/health = %d", code)
	}
	remoteURL, _ := authHealth["remoteWebUrl"].(string)
	if !strings.HasPrefix(remoteURL, c.Info().APIBaseURL+"/remote?k=") {
		t.Fatalf("expected /remote?k=... in authenticated /v1/health, got %q", remoteURL)
	}
	badRemote, err := http.Get(c.Info().APIBaseURL + "/remote?k=wrong")
	if err != nil {
		t.Fatal(err)
	}
	badRemote.Body.Close()
	if badRemote.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong remote key, got %d", badRemote.StatusCode)
	}
	okRemote, err := http.Get(remoteURL)
	if err != nil {
		t.Fatal(err)
	}
	htmlBody, _ := io.ReadAll(okRemote.Body)
	okRemote.Body.Close()
	if okRemote.StatusCode != http.StatusOK || !strings.Contains(string(htmlBody), "basePath") {
		t.Fatalf("GET remoteURL = %d", okRemote.StatusCode)
	}
}

func TestRewritePlaylistURLs(t *testing.T) {
	in := "#EXTM3U\n#EXT-X-MAP:URI=\"http://127.0.0.1:44444/s/abc/init.mp4\"\n#EXTINF:4.0,\nhttp://127.0.0.1:44444/s/abc/seg.ts?u=1&s=2\n"
	out := rewritePlaylistURLs(in, "http://127.0.0.1:44444/s/", "https://multi.example.com/v1/media/s/", "tok123")
	if strings.Contains(out, "127.0.0.1:44444") {
		t.Fatalf("loopback address leaked: %s", out)
	}
	if !strings.Contains(out, `URI="https://multi.example.com/v1/media/s/abc/init.mp4?token=tok123"`) {
		t.Fatalf("init uri not rewritten properly: %s", out)
	}
	if !strings.Contains(out, "https://multi.example.com/v1/media/s/abc/seg.ts?u=1&s=2&token=tok123") {
		t.Fatalf("segment uri not rewritten properly: %s", out)
	}
}

func TestStatelessClientAuthAndDisabledModes(t *testing.T) {
	c := startCore(t, Config{
		ExposeMediaOnAPI:    true,
		StaticToken:         "multi-static-key",
		DisabledModes:       []Mode{ModeYouTube, ModeTikTok},
		StatelessClientAuth: true,
	})

	// 1. /v1/modes excludes youtube and tiktok.
	var modesResp struct {
		Modes []ModeInfo `json:"modes"`
	}
	if code := call(t, c, "GET", "/v1/modes", nil, &modesResp); code != http.StatusOK {
		t.Fatalf("GET /v1/modes = %d", code)
	}
	for _, m := range modesResp.Modes {
		if m.ID == ModeYouTube || m.ID == ModeTikTok {
			t.Fatalf("disabled mode %s leaked in /v1/modes", m.ID)
		}
		if m.ID == ModeDouyin && m.SignedIn {
			t.Fatalf("stateless douyin should be signedOut without client auth")
		}
	}

	// 2. Direct call to disabled mode returns 501.
	if code := call(t, c, "GET", "/v1/modes/youtube/channels", nil, nil); code != http.StatusNotImplemented {
		t.Fatalf("expected 501 for disabled youtube, got %d", code)
	}

	// 3. Client B (no X-Client-Auth) sees douyin signedOut.
	reqB, _ := http.NewRequest(http.MethodGet, c.Info().APIBaseURL+"/v1/auth/status", nil)
	reqB.Header.Set("Authorization", "Bearer multi-static-key")
	reqB.Header.Set("X-Client-Id", "client-b")
	respB, err := http.DefaultClient.Do(reqB)
	if err != nil {
		t.Fatal(err)
	}
	var authB struct {
		Modes map[Mode]AuthState `json:"modes"`
	}
	_ = json.NewDecoder(respB.Body).Decode(&authB)
	respB.Body.Close()
	if authB.Modes[ModeDouyin].SignedIn {
		t.Fatalf("client B must NOT see douyin signedIn")
	}

	// 4. Client A passing X-Client-Auth sees douyin signedIn, while Client B stays signedOut!
	cookieJSON := `[{"name":"sessionid","value":"client-a-sess","domain":".douyin.com","path":"/"}]`
	credB64 := base64.StdEncoding.EncodeToString([]byte(cookieJSON))
	authMapBytes, _ := json.Marshal(map[string]string{"douyin": credB64})
	reqA, _ := http.NewRequest(http.MethodGet, c.Info().APIBaseURL+"/v1/auth/status", nil)
	reqA.Header.Set("Authorization", "Bearer multi-static-key")
	reqA.Header.Set("X-Client-Id", "client-a")
	reqA.Header.Set("X-Client-Auth", base64.StdEncoding.EncodeToString(authMapBytes))
	respA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatal(err)
	}
	var authA struct {
		Modes map[Mode]AuthState `json:"modes"`
	}
	_ = json.NewDecoder(respA.Body).Decode(&authA)
	respA.Body.Close()
	if !authA.Modes[ModeDouyin].SignedIn {
		t.Fatalf("client A with X-Client-Auth should see douyin signedIn, got %+v", authA.Modes[ModeDouyin])
	}

	// 5. Re-verify Client B still has zero leakage from Client A.
	reqB2, _ := http.NewRequest(http.MethodGet, c.Info().APIBaseURL+"/v1/auth/status", nil)
	reqB2.Header.Set("Authorization", "Bearer multi-static-key")
	reqB2.Header.Set("X-Client-Id", "client-b")
	respB2, err := http.DefaultClient.Do(reqB2)
	if err != nil {
		t.Fatal(err)
	}
	var authB2 struct {
		Modes map[Mode]AuthState `json:"modes"`
	}
	_ = json.NewDecoder(respB2.Body).Decode(&authB2)
	respB2.Body.Close()
	if authB2.Modes[ModeDouyin].SignedIn {
		t.Fatalf("client B leaked client A's login!")
	}
}
