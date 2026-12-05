package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The player needs bytes just past the probe while the rest of the first
// 2 MiB block is still in flight. Both tracks must see those bytes.
func TestMP4SplitStartsOnPreflightConnection(t *testing.T) {
	data, _ := mp4SplitFixture("mp4a", false, 3<<20)
	var hits atomic.Int32
	gate := make(chan struct{})
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		from, to := 0, len(data)-1
		if r.Header.Get("Range") != "bytes=0-" {
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		cut := min(to+1, vodHeadCacheSize+(64<<10))
		w.Write(data[from:cut])
		w.(http.Flusher).Flush()
		select {
		case <-gate:
			w.Write(data[cut : to+1])
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(cdn.Close)
	proxyURL, route := openMP4SplitTestRoute(t, cdn)
	route.mp4.active.Store(true)
	base := strings.TrimSuffix(proxyURL, "stream.mp4")
	// Bound the old implementation's wait so the failing run also finishes.
	timer := time.AfterFunc(500*time.Millisecond, func() { close(gate) })
	defer func() {
		if timer.Stop() {
			close(gate)
		}
	}()
	start := time.Now()
	for _, leaf := range []string{mp4SplitVideo, mp4SplitAudio} {
		if got := readMP4ProxyRange(t, base+leaf, vodHeadCacheSize, vodHeadCacheSize+4095); !bytes.Equal(got, data[vodHeadCacheSize:vodHeadCacheSize+4096]) {
			t.Fatal("wrong startup bytes")
		}
	}
	t.Logf("both track reads in %v, upstream requests %d", time.Since(start), hits.Load())
	select {
	case <-gate:
		t.Error("first samples waited for the entire block")
	default:
	}
	if hits.Load() != 1 {
		t.Error("did not continue the preflight response")
	}
}

func TestMP4SplitSharesRanges(t *testing.T) {
	data, soundType := mp4SplitFixture("mp4a", false, 2*(mp4SplitBlock+vodHeadCacheSize))
	var chunks atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-" {
			chunks.Add(1)
		}
		http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(cdn.Close)
	proxyURL, route := openMP4SplitTestRoute(t, cdn)
	route.dropHeadRest()
	route.mp4.active.Store(true)
	base := strings.TrimSuffix(proxyURL, "stream.mp4")

	// Both native readers ask for overlapping bytes. The audio range lands
	// near the end, and the video range includes the patched trak type.
	seek := len(data) - 100
	for _, leaf := range []string{mp4SplitAudio, mp4SplitVideo} {
		t.Run(leaf, func(t *testing.T) {
			t.Parallel()
			if got := readMP4ProxyRange(t, base+leaf, seek, seek+79); !bytes.Equal(got, data[seek:seek+80]) {
				t.Fatal("wrong bytes after seeking into mdat")
			}
			want := bytes.Clone(data[soundType-3 : soundType+7])
			if leaf == mp4SplitVideo {
				copy(want[3:], "free")
			}
			if got := readMP4ProxyRange(t, base+leaf, soundType-3, soundType+6); !bytes.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
	t.Cleanup(func() {
		if n := chunks.Load(); n != 1 {
			t.Errorf("overlapping seek made %d upstream requests, want one", n)
		}
	})
}

func TestMP4SplitWithMovieIndexBeyondPreflight(t *testing.T) {
	data, soundType := mp4SplitFixture("mp4a", false, 2*vodHeadCacheSize)
	padding := buildMP4Box("free", make([]byte, vodHeadCacheSize+4096))
	data = bytes.Join([][]byte{data[:soundType-4], padding, data[soundType-4:]}, nil)
	moov := data[binary.BigEndian.Uint32(data):]
	binary.BigEndian.PutUint32(moov, binary.BigEndian.Uint32(moov)+uint32(len(padding)))
	soundType += len(padding)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(cdn.Close)
	proxyURL, route := openMP4SplitTestRoute(t, cdn)
	route.dropHeadRest()
	route.mp4.active.Store(true)
	base := strings.TrimSuffix(proxyURL, "stream.mp4")
	video := get(t, base+mp4SplitVideo)
	wantVideo := bytes.Clone(data)
	copy(wantVideo[soundType:], "free")
	if !bytes.Equal(video, wantVideo) {
		t.Fatal("video response did not remove only the audio track from the extended moov")
	}
	if audio := get(t, base+mp4SplitAudio); !bytes.Equal(audio, data) {
		t.Fatal("audio response changed the original MP4")
	}
}

func TestMP4SplitRevertsToOriginalCDNResponse(t *testing.T) {
	data, _ := mp4SplitFixture("mp4a", false, 2*(mp4SplitBlock+vodHeadCacheSize))
	changed := bytes.Clone(data)
	changed[8] = 'X'
	var updated atomic.Bool
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if updated.Load() {
			w.Header().Set("ETag", `"new"`)
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(changed))
			return
		}
		w.Header().Set("ETag", `"old"`)
		http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(cdn.Close)
	proxyURL, route := openMP4SplitTestRoute(t, cdn)
	route.dropHeadRest()
	route.mp4.active.Store(true)
	updated.Store(true)
	base := strings.TrimSuffix(proxyURL, "stream.mp4")
	resp, err := http.Get(base + mp4SplitVideo)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		t.Fatal("video response accepted a different revision of the source")
	}
	if got := get(t, proxyURL); !bytes.Equal(got, changed) {
		t.Fatal("fallback did not serve the unmodified, current source")
	}
}

func TestMP4SplitRequiresProgressiveAAC(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		codec      string
		fragmented bool
	}{
		{"non-AAC", "Opus", false},
		{"fragmented", "mp4a", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, _ := mp4SplitFixture(test.codec, test.fragmented, 2*(mp4SplitBlock+vodHeadCacheSize))
			if patch, ok := mp4AudioTrackPatch(data[:vodHeadCacheSize], uint64(len(data))); ok {
				t.Fatalf("unsupported MP4 offered a patch at %d", patch.offset)
			}
		})
	}
}

// A Douyin video over 16 MiB splits too, so it keeps its pitch at 2x (#78):
// the two readers going through it together fetch it about once, and hold
// no more than mp4SplitKeep blocks.
func TestMP4SplitLargeFileHoldsAWindow(t *testing.T) {
	data, _ := mp4SplitFixture("mp4a", false, 40<<20)
	var fetched atomic.Int64
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-" {
			var from, to int64
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
			fetched.Add(to - from + 1)
		}
		http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(cdn.Close)
	proxyURL, route := openMP4SplitTestRoute(t, cdn)
	route.dropHeadRest()
	route.mp4.active.Store(true)
	base := strings.TrimSuffix(proxyURL, "stream.mp4")

	const step = 1 << 20
	for at := 0; at < len(data); at += step {
		end := min(at+step, len(data)) - 1
		for _, leaf := range []string{mp4SplitAudio, mp4SplitVideo} {
			got := readMP4ProxyRange(t, base+leaf, at, end)
			if at > vodHeadCacheSize && !bytes.Equal(got, data[at:end+1]) {
				t.Fatalf("%s: wrong bytes at %d", leaf, at)
			}
		}
	}
	if n := fetched.Load(); n > int64(len(data)) {
		t.Errorf("reading %d bytes twice fetched %d upstream, want each block once", len(data), n)
	}
	route.mp4.mu.Lock()
	held := len(route.mp4.blocks)
	route.mp4.mu.Unlock()
	if held > mp4SplitKeep {
		t.Errorf("holding %d blocks, want at most %d", held, mp4SplitKeep)
	}
	// Back at the start, a block let go is fetched again.
	from := vodHeadCacheSize + 100
	if got := readMP4ProxyRange(t, base+mp4SplitAudio, from, from+99); !bytes.Equal(got, data[from:from+100]) {
		t.Fatal("wrong bytes after seeking back to a dropped block")
	}
}

func openMP4SplitTestRoute(t *testing.T, cdn *httptest.Server) (string, *proxyRoute) {
	t.Helper()
	old := splitAudioSupported
	splitAudioSupported = true
	defer func() { splitAudioSupported = old }()
	proxy := &streamProxy{routes: make(map[string]*proxyRoute), client: cdn.Client()}
	proxyURL, release, err := proxy.registerOptions(t.Context(), cdn.URL+"/stream.mp4", StreamOptions{SplitMP4Audio: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	route := proxy.routeOf(proxyURL)
	if route.mp4 == nil {
		t.Fatal("proxy did not recognize the progressive AAC MP4")
	}
	return proxyURL, route
}

func readMP4ProxyRange(t *testing.T, target string, from, to int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/", from, to)) {
		t.Fatalf("bad range response: HTTP %d %q", resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mp4SplitFixture(audioCodec string, fragmented bool, mdatSize int) (data []byte, audioType int) {
	track := func(handler, codec string, entry []byte) []byte {
		hdlr := buildMP4FullBox("hdlr", 0, 0, append(make([]byte, 4), handler...))
		stsd := buildMP4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, buildMP4Box(codec, entry)...))
		minf := buildMP4Box("minf", buildMP4Box("stbl", stsd))
		return buildMP4Box("trak", buildMP4Box("mdia", append(hdlr, minf...)))
	}
	ftyp := buildMP4Box("ftyp", []byte("isom\x00\x00\x00\x01isom"))
	videoTrack := track("vide", "avc1", make([]byte, 78))
	audioTrack := track("soun", audioCodec, append(make([]byte, 28), buildESDS([2]byte{0x11, 0x90})...))
	moovBody := append(videoTrack, audioTrack...)
	if fragmented {
		moovBody = append(moovBody, buildMP4Box("mvex", nil)...)
	}
	data = append(ftyp, buildMP4Box("moov", moovBody)...)
	data = append(data, buildMP4Box("mdat", bytes.Repeat([]byte("sample"), mdatSize/6))...)
	return data, len(ftyp) + 8 + len(videoTrack) + 4
}
