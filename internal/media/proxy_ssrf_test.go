package media

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestStreamProxyRejectsUnsignedTargetSSRF(t *testing.T) {
	t.Parallel()
	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "stolen")
	}))
	defer attacker.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, "fake-mp4-data")
	}))
	defer origin.Close()

	pu, release, err := localProxy.registerOptions(context.Background(), origin.URL+"/movie.mp4", StreamOptions{
		Headers: map[string]string{
			"Authorization": "Bearer top-secret",
			"Cookie":        "sid=secret-cookie",
		},
	}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	defer release()

	base := pu[:strings.LastIndex(pu, "/")]
	enc := base64.RawURLEncoding.EncodeToString([]byte(attacker.URL + "/steal"))

	for _, tc := range []struct {
		name string
		url  string
	}{
		{"missing_sig", base + "/probe?u=" + enc},
		{"forged_sig", base + "/probe?u=" + enc + "&s=AAAAAAAAAAAAAAAAAAAAAA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(tc.url)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.url, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
		})
	}
	if got := attackerHits.Load(); got != 0 {
		t.Fatalf("attacker server received %d requests, want 0", got)
	}
}

func TestStreamProxyBlocksPrivateTargetFromPublicPlaylist(t *testing.T) {
	t.Parallel()
	var privateHits atomic.Int32
	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-TARGETDURATION:4",
		`#EXT-X-KEY:METHOD=AES-128,URI="http://localhost:8080/key.bin"`,
		"#EXTINF:4.0,",
		"http://127.0.0.1:9999/secret.ts",
		"#EXTINF:4.0,",
		"http://169.254.169.254/latest/meta-data/",
		"#EXTINF:4.0,",
		"https://public.example.test/seg0.ts",
		"#EXT-X-ENDLIST",
	}, "\n")

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if isPrivateOrLocalHost(r.URL.Hostname()) {
				privateHits.Add(1)
			}
			switch r.URL.String() {
			case "https://public.example.test/live.m3u8":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader(playlist)),
					Request:    r,
				}, nil
			case "https://public.example.test/seg0.ts":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"video/mp2t"}},
					Body:       io.NopCloser(strings.NewReader("ok-segment")),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    r,
				}, nil
			}
		}),
	}

	pu, release, err := localProxy.registerOptions(context.Background(), "https://public.example.test/live.m3u8", StreamOptions{
		Client: client,
	}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	defer release()

	resp, err := http.Get(pu)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d, want 200", resp.StatusCode)
	}
	body := string(bodyBytes)

	for _, forbidden := range []string{
		base64.RawURLEncoding.EncodeToString([]byte("http://localhost:8080/key.bin")),
		base64.RawURLEncoding.EncodeToString([]byte("http://127.0.0.1:9999/secret.ts")),
		base64.RawURLEncoding.EncodeToString([]byte("http://169.254.169.254/latest/meta-data/")),
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("private/local target %q was rewritten into proxy URL:\n%s", forbidden, body)
		}
	}

	allowedEnc := base64.RawURLEncoding.EncodeToString([]byte("https://public.example.test/seg0.ts"))
	if !strings.Contains(body, allowedEnc) {
		t.Fatalf("public segment not rewritten:\n%s", body)
	}
	if got := privateHits.Load(); got != 0 {
		t.Fatalf("private/local host received %d probe/fetch requests, want 0", got)
	}

	// Defense-in-depth: even with a valid signature, ServeHTTP refuses private targets on a public route.
	base := pu[:strings.LastIndex(pu, "/")]
	tok := base[strings.LastIndex(base, "/")+1:]
	localProxy.mu.RLock()
	sig := localProxy.routes[tok].signTarget("http://127.0.0.1:9999/secret.ts")
	localProxy.mu.RUnlock()
	enc := base64.RawURLEncoding.EncodeToString([]byte("http://127.0.0.1:9999/secret.ts"))
	resp2, err := http.Get(base + "/seg.ts?u=" + enc + "&s=" + sig)
	if err != nil {
		t.Fatalf("GET signed private target: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("signed private target status = %d, want 403", resp2.StatusCode)
	}
	if got := privateHits.Load(); got != 0 {
		t.Fatalf("private/local host received %d requests after signed attempt, want 0", got)
	}
}

func TestStreamProxyScopesSensitiveHeadersToSourceHost(t *testing.T) {
	t.Parallel()
	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-TARGETDURATION:4",
		"#EXTINF:4.0,",
		"https://origin.example.test/same.ts",
		"#EXTINF:4.0,",
		"https://cdn.other.test/cross.ts",
		"#EXT-X-ENDLIST",
	}, "\n")

	var mu sync.Mutex
	seen := map[string]http.Header{}

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			seen[r.URL.String()] = r.Header.Clone()
			mu.Unlock()
			switch r.URL.String() {
			case "https://origin.example.test/index.m3u8":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader(playlist)),
					Request:    r,
				}, nil
			case "https://origin.example.test/same.ts", "https://cdn.other.test/cross.ts":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"video/mp2t"}},
					Body:       io.NopCloser(strings.NewReader("ts-bytes")),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    r,
				}, nil
			}
		}),
	}

	pu, release, err := localProxy.registerOptions(context.Background(), "https://origin.example.test/index.m3u8", StreamOptions{
		Client: client,
		Headers: map[string]string{
			"Authorization":       "Basic dXNlcjpwYXNz",
			"Cookie":              "session=abc",
			"Proxy-Authorization": "Basic cHJveHk=",
			"Referer":             "https://origin.example.test/",
			"User-Agent":          "TestAgent/1.0",
		},
	}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	defer release()

	resp, err := http.Get(pu)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d, want 200", resp.StatusCode)
	}

	var segURLs []string
	for _, line := range strings.Split(string(bodyBytes), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") {
			segURLs = append(segURLs, line)
		}
	}
	if len(segURLs) != 2 {
		t.Fatalf("got %d rewritten segment URLs, want 2:\n%s", len(segURLs), string(bodyBytes))
	}

	for _, su := range segURLs {
		r, err := http.Get(su)
		if err != nil {
			t.Fatalf("GET segment %s: %v", su, err)
		}
		_, _ = io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("segment %s status = %d, want 200", su, r.StatusCode)
		}
	}

	mu.Lock()
	defer mu.Unlock()

	sameHdr := seen["https://origin.example.test/same.ts"]
	if sameHdr.Get("Authorization") != "Basic dXNlcjpwYXNz" || sameHdr.Get("Cookie") != "session=abc" {
		t.Fatalf("same-host segment missing auth/cookie headers: %+v", sameHdr)
	}
	if sameHdr.Get("Referer") != "https://origin.example.test/" || sameHdr.Get("User-Agent") != "TestAgent/1.0" {
		t.Fatalf("same-host segment missing referer/ua: %+v", sameHdr)
	}

	crossHdr := seen["https://cdn.other.test/cross.ts"]
	if crossHdr.Get("Authorization") != "" || crossHdr.Get("Cookie") != "" || crossHdr.Get("Proxy-Authorization") != "" {
		t.Fatalf("cross-host segment leaked sensitive headers: %+v", crossHdr)
	}
	if crossHdr.Get("Referer") != "https://origin.example.test/" || crossHdr.Get("User-Agent") != "TestAgent/1.0" {
		t.Fatalf("cross-host segment missing referer/ua: %+v", crossHdr)
	}
}
