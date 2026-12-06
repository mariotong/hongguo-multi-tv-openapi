package media

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamProxyHeadersRangeAndCancel(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("0123456789abcdef", 64)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.douyin.com/" {
			http.Error(w, "missing referer", http.StatusForbidden)
			return
		}
		hits.Add(1)
		http.ServeContent(w, r, "clip.mp4", time.Now(), strings.NewReader(payload))
	}))
	defer srv.Close()

	if _, _, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", map[string]string{"Referer": "bad\r\nX: 1"}, true); err == nil {
		t.Fatal("accepted CRLF header injection")
	}

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", map[string]string{"Referer": "https://www.douyin.com/"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(pu, "/stream.mp4") {
		release()
		t.Fatalf("expected .mp4 suffix in proxy URL, got %s", pu)
	}

	req, _ := http.NewRequest(http.MethodGet, pu, nil)
	req.Header.Set("Range", "bytes=16-31")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		release()
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(got) != payload[16:32] {
		release()
		t.Fatalf("range response: status=%d got=%q", resp.StatusCode, string(got))
	}

	// After release, the token must immediately return 404.
	release()
	resp2, err := http.Get(pu)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after release, got %d", resp2.StatusCode)
	}
}

// A stream whose server goes quiet without closing (as Media Foundation
// then waits for good, measured on Windows 11, 2026-11-28) ends, so the
// player asks again from where it got to and gets the rest.
func TestStreamProxyEndsAStalledStreamSoThePlayerAsksAgain(t *testing.T) {
	old := upstreamIdle
	upstreamIdle = 200 * time.Millisecond
	t.Cleanup(func() { upstreamIdle = old })

	payload := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
	const stallAt = 600 << 10
	var stalled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end := 0, len(payload)-1
		if rg, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
			a, b, _ := strings.Cut(rg, "-")
			start, _ = strconv.Atoi(a)
			if b != "" {
				end, _ = strconv.Atoi(b)
			}
			end = min(end, len(payload)-1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
		}
		if start < stallAt && end >= stallAt && stalled.CompareAndSwap(false, true) {
			w.Write(payload[start:stallAt])
			w.(http.Flusher).Flush()
			<-r.Context().Done() // quiet, the connection open
			return
		}
		w.Write(payload[start : end+1])
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/ep.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	client := &http.Client{Timeout: 5 * time.Second}
	var got []byte
	for asks := 0; len(got) < len(payload); asks++ {
		if asks == 3 {
			t.Fatalf("got %d of %d bytes in 3 asks", len(got), len(payload))
		}
		req, _ := http.NewRequest(http.MethodGet, pu, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", len(got)))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if os.IsTimeout(err) {
			t.Fatalf("the proxy held a stalled stream open (%d bytes in)", len(got)+len(b))
		}
		got = append(got, b...)
	}
	if !stalled.Load() || !bytes.Equal(got, payload) {
		t.Fatalf("stalled=%v, bytes equal=%v", stalled.Load(), bytes.Equal(got, payload))
	}
}

func TestStreamProxyHLSRewriteAndHTTPProxy(t *testing.T) {
	var segReqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://live.douyin.com/" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/live/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.key\"\n#EXTINF:2.0,\nseg0.ts\n")
		case "/live/key.key":
			io.WriteString(w, "0123456789abcdef")
		case "/live/seg0.ts":
			segReqs.Add(1)
			io.WriteString(w, "TSDATA")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/live/master.m3u8", map[string]string{"Referer": "https://live.douyin.com/"}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	resp, err := http.Get(pu)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(body)
	if !strings.Contains(text, "/seg.ts?u=") || !strings.Contains(text, "/seg.key?u=") {
		t.Fatalf("playlist was not rewritten: %s", text)
	}
	// Fetch the rewritten segment URL and verify Referer is injected.
	var segURL string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "http://127.0.0.1:") {
			segURL = strings.TrimSpace(line)
		}
	}
	if segURL == "" {
		t.Fatalf("missing rewritten segment URL in %s", text)
	}
	sresp, err := http.Get(segURL)
	if err != nil {
		t.Fatal(err)
	}
	sdata, _ := io.ReadAll(sresp.Body)
	sresp.Body.Close()
	if string(sdata) != "TSDATA" || segReqs.Load() != 1 {
		t.Fatalf("segment fetch: data=%q reqs=%d", string(sdata), segReqs.Load())
	}

	// Verify HTTP_PROXY routing through environment variables.
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, "MP4")
	}))
	defer proxySrv.Close()
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	ppu, prelease, err := localProxy.register(context.Background(), "http://mydouyin.test/video.mp4", nil, true)
	if err != nil {
		t.Fatalf("proxied register: %v", err)
	}
	prelease()
	_ = ppu
	if proxyHits.Load() < 1 {
		t.Fatal("proxy server was not used")
	}
}

// Some CMS sources (爱奇艺资源, 2026-12-01) serve HLS segments as .jpeg: a
// 75-byte JFIF image, then the MPEG-TS. Media Foundation takes that for a
// picture and plays nothing; the player must get the bare TS. It asks for
// each segment with "Range: bytes=0-", to which the CDN answers 206, and
// the Cloudflare in front at times gzips it unasked.
func TestStreamProxyStripsFakeImageHeaderFromHLSSegments(t *testing.T) {
	t.Parallel()
	jfif := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x01\x00\x48\x00\x48\x00\x00\xff\xdb\x00\x43\x00\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\xff\xc4\x00\x15\x00\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x03\xff\xda\x00\x08\x01\x01\x00\x00\x3f\x00\x3f\xff\xd9")
	ts := bytes.Repeat(append([]byte{0x47, 0x40, 0x11, 0x10}, bytes.Repeat([]byte{0xff}, tsPacketSize-4)...), 4)
	disguised := append(append([]byte{}, jfif...), ts...)
	var gzipped bytes.Buffer
	zw := gzip.NewWriter(&gzipped)
	zw.Write(disguised)
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n/v/variant.php\n")
		case "/v/variant.php": // a playlist the rewrite also names seg.ts
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.8,\n/v/indexC916.jpeg\n#EXTINF:4.8,\n/v/indexGz.jpeg\n")
		case "/v/indexC916.jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(disguised))
		case "/v/indexGz.jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Encoding", "gzip")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(gzipped.Bytes()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/v/master.m3u8", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	addresses := func(u string) []string {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		playlist, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var out []string
		for _, line := range strings.Split(string(playlist), "\n") {
			if strings.HasPrefix(line, "http://") {
				out = append(out, line)
			}
		}
		if len(out) == 0 {
			t.Fatalf("no rewritten address in %q", playlist)
		}
		return out
	}
	for i, segURL := range addresses(addresses(pu)[0]) {
		req, _ := http.NewRequest(http.MethodGet, segURL, nil)
		req.Header.Set("Range", "bytes=0-")
		sresp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(sresp.Body)
		sresp.Body.Close()
		if !bytes.Equal(got, ts) {
			t.Fatalf("segment %d: %d bytes starting % x, want the %d TS bytes", i, len(got), got[:min(8, len(got))], len(ts))
		}
		if ct, cl := sresp.Header.Get("Content-Type"), sresp.Header.Get("Content-Length"); ct != "video/mp2t" || cl != strconv.Itoa(len(ts)) {
			t.Fatalf("segment %d: Content-Type %q, Content-Length %q", i, ct, cl)
		}
		if cr := sresp.Header.Get("Content-Range"); sresp.StatusCode != http.StatusPartialContent || cr != fmt.Sprintf("bytes 0-%d/%d", len(ts)-1, len(ts)) {
			t.Fatalf("segment %d: status %d, Content-Range %q", i, sresp.StatusCode, cr)
		}
	}
}

func TestStreamProxyReleaseAbortsBlockedUpstream(t *testing.T) {
	t.Parallel()
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer blocked.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, rel, err := localProxy.register(ctx, blocked.URL+"/hang.mp4", nil, true)
		if rel != nil {
			rel()
		}
		done <- err
	}()
	time.Sleep(80 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error on cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled register hung")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancel took too long: %v", time.Since(start))
	}
}

func TestStreamProxyCachesVODHeadAndStreamsTail(t *testing.T) {
	t.Parallel()
	// Payload larger than vodHeadCacheSize so head is served from RAM and tail streams from upstream.
	payload := make([]byte, vodHeadCacheSize+32768)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.ServeContent(w, r, "clip.mp4", time.Unix(1700000000, 0), strings.NewReader(string(payload)))
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if hits.Load() != 1 {
		t.Fatalf("preflight hits = %d, want 1", hits.Load())
	}

	// HEAD and initial Range inside cached head must hit RAM without upstream requests.
	hresp, err := http.Head(pu)
	if err != nil {
		t.Fatal(err)
	}
	hresp.Body.Close()
	if hresp.StatusCode != http.StatusOK || hresp.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD: status=%d len=%d want=%d", hresp.StatusCode, hresp.ContentLength, len(payload))
	}
	req, _ := http.NewRequest(http.MethodGet, pu, nil)
	req.Header.Set("Range", "bytes=0-4095")
	rresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	headChunk, _ := io.ReadAll(rresp.Body)
	rresp.Body.Close()
	if rresp.StatusCode != http.StatusPartialContent || string(headChunk) != string(payload[:4096]) {
		t.Fatalf("head range mismatch: status=%d len=%d", rresp.StatusCode, len(headChunk))
	}
	if hits.Load() != 1 {
		t.Fatalf("HEAD + cached head range made upstream requests: hits=%d, want 1", hits.Load())
	}

	// Full GETs spanning cached head + uncached tail must stitch seamlessly:
	// the first continues the preflight's connection, a later one (a seek
	// back to the start) asks the upstream for the tail.
	for i, wantHits := range []int32{1, 2} {
		fresp, err := http.Get(pu)
		if err != nil {
			t.Fatal(err)
		}
		full, _ := io.ReadAll(fresp.Body)
		fresp.Body.Close()
		if fresp.StatusCode != http.StatusOK || len(full) != len(payload) || string(full) != string(payload) {
			t.Fatalf("full stitched GET %d mismatch: status=%d len=%d want=%d", i, fresp.StatusCode, len(full), len(payload))
		}
		if hits.Load() != wantHits {
			t.Fatalf("after full GET %d: hits=%d, want %d", i, hits.Load(), wantHits)
		}
	}
}

// Playing from the start doesn't wait on the upstream a second time once
// the cached head runs out (#28): the bytes past it are already coming.
func TestStreamProxyPlayFromStartDoesNotStallAfterHead(t *testing.T) {
	t.Parallel()
	const ttfb = 400 * time.Millisecond
	payload := bytes.Repeat([]byte("0123456789abcdef"), (2<<20)/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(ttfb)
		http.ServeContent(w, r, "clip.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	resp, err := http.Get(pu)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, vodHeadCacheSize)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited >= ttfb/2 {
		t.Fatalf("the bytes past the cached head took %v, the upstream's first-byte time is %v", waited, ttfb)
	}
	if !bytes.Equal(rest, payload[vodHeadCacheSize:]) {
		t.Fatalf("the bytes past the cached head differ: got %d bytes, want %d", len(rest), len(payload)-vodHeadCacheSize)
	}
}

// A preloaded video's held connection may be gone by its turn: the read
// still gets the whole video, from a request of its own.
func TestStreamProxyHeadRestDroppedUpstreamResumes(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("fedcba9876543210"), (1<<20)/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-" {
			http.ServeContent(w, r, "clip.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(payload[:vodHeadCacheSize+64<<10])
		w.(http.Flusher).Flush()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	resp, err := http.Get(pu)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("read %d bytes, want the whole %d", len(got), len(payload))
	}
}

// MYDOUYIN_NO_HEAD_CACHE=1 has every read go to the upstream, for an A/B
// of the head cache on a user's machine (#40).
func TestStreamProxyNoHeadCacheReadsTheUpstream(t *testing.T) {
	t.Setenv("MYDOUYIN_NO_HEAD_CACHE", "1")
	payload := bytes.Repeat([]byte("0123456789abcdef"), (1<<20)/16)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.ServeContent(w, r, "clip.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()
	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	req, _ := http.NewRequest(http.MethodGet, pu, nil)
	req.Header.Set("Range", "bytes=0-4095")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, payload[:4096]) {
		t.Fatalf("read %d bytes of the head, want 4096", len(got))
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2: the preflight and the read", hits.Load())
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func captureVideoDiag(t *testing.T) *lockedBuffer {
	t.Helper()
	var buf lockedBuffer
	videoDiag.mu.Lock()
	oldLog := videoDiag.log
	videoDiag.log = log.New(&buf, "", 0)
	videoDiag.mu.Unlock()
	wasOn := videoDiag.on.Swap(true)
	t.Cleanup(func() {
		videoDiag.on.Store(wasOn)
		videoDiag.mu.Lock()
		videoDiag.log = oldLog
		videoDiag.mu.Unlock()
	})
	return &buf
}

// MYDOUYIN_VIDEO_DIAG=1 logs each read of a VOD with where the bytes past
// the head came from: the preflight's body the first time, a request of
// its own after.
func TestStreamProxyVideoDiagLogsReads(t *testing.T) {
	buf := captureVideoDiag(t)
	payload := bytes.Repeat([]byte("0123456789abcdef"), (1<<20)/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "clip.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()
	pu, release, err := localProxy.register(context.Background(), srv.URL+"/clip.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for range 2 {
		resp, err := http.Get(pu)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	tail := strconv.Itoa(len(payload) - vodHeadCacheSize)
	want := []string{
		"headRest=used",
		"bytesFromHeadRest=" + tail + " bytesFromFallback=0",
		"headRest=none",
		"bytesFromHeadRest=0 bytesFromFallback=" + tail,
	}
	deadline := time.Now().Add(2 * time.Second) // a handler logs as it returns
	for _, w := range want {
		for !strings.Contains(buf.String(), w) {
			if time.Now().After(deadline) {
				t.Fatalf("the diagnostics lack %q:\n%s", w, buf.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A stream with its own Client (TikTok's, through TikTok's proxy) is fetched
// through it alone; one without goes as before, never through it.
func TestStreamProxyRouteClient(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("x", vodHeadCacheSize+4096) // past the head cache: the tail goes upstream
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "clip.mp4", time.Now(), strings.NewReader(payload))
	}))
	defer srv.Close()
	var own atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		own.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})}
	read := func(opts StreamOptions) {
		t.Helper()
		pu, release, err := localProxy.registerOptions(context.Background(), srv.URL+"/clip.mp4", opts, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		resp, err := http.Get(pu)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if n, _ := io.Copy(io.Discard, resp.Body); n != int64(len(payload)) {
			t.Fatalf("read %d bytes through the loopback, want %d", n, len(payload))
		}
	}
	read(StreamOptions{})
	if own.Load() != 0 {
		t.Fatalf("a stream without a Client went through another stream's: %d requests", own.Load())
	}
	read(StreamOptions{Client: client})
	if own.Load() != 1 { // the preflight, whose connection the read continues
		t.Fatalf("a stream with a Client made %d requests through it, want 1", own.Load())
	}
}

func TestStreamProxySingleLineURLPlaylist(t *testing.T) {
	t.Parallel()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxy/token":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegURL")
			io.WriteString(w, srv.URL+"/real/index.m3u8")
		case "/real/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/proxy/token", nil, true)
	if err != nil {
		t.Fatalf("register single-line URL playlist: %v", err)
	}
	defer release()
	resp, err := http.Get(pu)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(body), "#EXTM3U") || !strings.Contains(string(body), "/seg.ts?u=") {
		t.Fatalf("rewritten playlist = %q", string(body))
	}
}

func TestStreamProxyRejectsNonMediaTextHead(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ctrl.mp4":
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, `@Headers={"Cookie":"a=b"}###TS:0@Headers={"Referer":"http://pan.quark.cn/"}`)
		case "/err.mp4":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, "<!DOCTYPE html><html><body>403 Forbidden</body></html>")
		case "/fake-ct.mp4":
			// Real binary MP4 mislabeled as text/plain must still pass through.
			w.Header().Set("Content-Type", "text/plain")
			mp4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'i', 's', 'o', '2'}
			http.ServeContent(w, r, "fake-ct.mp4", time.Unix(0, 0), bytes.NewReader(mp4))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if _, rel, err := localProxy.register(context.Background(), srv.URL+"/ctrl.mp4", nil, true); err == nil {
		rel()
		t.Fatal("expected @Headers= text/plain payload to be rejected")
	}
	if _, rel, err := localProxy.register(context.Background(), srv.URL+"/err.mp4", nil, true); err == nil {
		rel()
		t.Fatal("expected HTML error page to be rejected")
	}
	pu, rel, err := localProxy.register(context.Background(), srv.URL+"/fake-ct.mp4", nil, true)
	if err != nil {
		t.Fatalf("binary MP4 mislabeled as text/plain should still pass: %v", err)
	}
	rel()
	_ = pu
}

// testStsd is an stsd box whose sample entries are of types, 0x56 bytes each.
func testStsd(types ...string) []byte {
	b := binary.BigEndian.AppendUint32([]byte("stsd\x00\x00\x00\x00"), uint32(len(types)))
	for _, typ := range types {
		entry := make([]byte, 0x56)
		binary.BigEndian.PutUint32(entry, 0x56)
		copy(entry[4:], typ)
		b = append(b, entry...)
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b)+4)), b...)
}

func TestHEV1PatchRenamesEveryStsdEntry(t *testing.T) {
	t.Parallel()
	join := func(stsd []byte) []byte {
		return bytes.Join([][]byte{[]byte("ftyp....moov....trak"), stsd, []byte("mdat: hev1 dvhe stay as they are")}, nil)
	}
	src := join(testStsd("avc1", "hev1", "dvhe"))
	want := join(testStsd("avc1", "hvc1", "dvh1"))

	inPlace := bytes.Clone(src)
	patchHEV1InPlace(inPlace)
	if !bytes.Equal(inPlace, want) {
		t.Fatalf("in place:\n got %q\nwant %q", inPlace, want)
	}
	for _, chunk := range []int{1, 7, 33, len(src)} {
		var out bytes.Buffer
		pw := &hev1PatchWriter{dst: &out}
		for rest := src; len(rest) > 0; {
			n := min(chunk, len(rest))
			if _, err := pw.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := pw.Flush(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("%d-byte writes:\n got %q\nwant %q", chunk, out.Bytes(), want)
		}
	}
}

// A moov at the end of the file has its stsd past the cached head: the built-in
// player gets it renamed, an external player gets the file as it is.
func TestStreamProxyRenamesHEV1PastTheHeadButNotForExternalPlayers(t *testing.T) {
	defer func(old bool) { rewriteHEV1 = old }(rewriteHEV1)
	rewriteHEV1 = true

	at := vodHeadCacheSize - 20 // the stsd straddles the head and the tail
	file := bytes.Repeat([]byte{'x'}, vodHeadCacheSize+4096)
	want := bytes.Clone(file)
	copy(file[at:], testStsd("hev1", "dvhe"))
	copy(want[at:], testStsd("hvc1", "dvh1"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer srv.Close()

	pu, release, err := localProxy.register(context.Background(), srv.URL+"/moov-at-end.mp4", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := getText(t, pu); got != string(want) {
		t.Fatalf("built-in player: stsd at %d not renamed (%q)", at, got[at:at+120])
	}

	ext, extRelease, err := ExposeProxy(context.Background(), srv.URL+"/moov-at-end.mp4", StreamOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer extRelease()
	if got := getText(t, ext); got != string(file) {
		t.Fatal("external player did not get the file's own bytes")
	}
}

func TestExposeProxySkipPreflight(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	payload := "FAST-START-MP4-PAYLOAD"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "ep1.mp4", time.Now(), strings.NewReader(payload))
	}))
	defer srv.Close()

	u, release, err := ExposeProxy(context.Background(), srv.URL+"/ep1.mp4", StreamOptions{SkipPreflight: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits during ExposeProxy with SkipPreflight, got %d", hits.Load())
	}
	if got := getText(t, u); got != payload {
		t.Fatalf("got %q, want %q", got, payload)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit after client read, got %d", hits.Load())
	}
}
