package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildSABRMediaParts(headerID byte, videoID string, itag int, isInit bool, segNum int, startMs, durMs int64, payload []byte) []umpPart {
	var mh pbWriter
	mh.varint(1, uint64(headerID))
	mh.str(2, videoID)
	mh.varint(3, uint64(itag))
	if isInit {
		mh.varint(8, 1)
	}
	if segNum > 0 {
		mh.varint(9, uint64(segNum))
	}
	mh.varint(11, uint64(startMs))
	mh.varint(12, uint64(durMs))

	mediaPayload := append([]byte{headerID}, payload...)
	return []umpPart{
		{typ: umpPartMediaHeader, data: mh.buf},
		{typ: umpPartMedia, data: mediaPayload},
		{typ: umpPartMediaEnd, data: []byte{headerID}},
	}
}

func buildSABRFormatInitMetaPart(videoID string, itag, endSeg int, totalMs int64, mime string) umpPart {
	var m pbWriter
	m.str(1, videoID)
	m.msg(2, func(f *pbWriter) { f.varint(1, uint64(itag)) })
	m.varint(3, uint64(totalMs))
	m.varint(4, uint64(endSeg))
	m.str(5, mime)
	m.varint(9, uint64(totalMs))
	m.varint(10, 1000)
	return umpPart{typ: umpPartFormatInitMetadata, data: m.buf}
}

func TestSABRWireAndUMPRoundTrip(t *testing.T) {
	t.Parallel()
	// Test all 5 UMP varint width classes.
	values := []uint64{0, 1, 127, 128, 16383, 16384, 2097151, 2097152, 268435455, 268435456, 1_000_000_000}
	for _, want := range values {
		enc := appendUMPVarint(nil, want)
		got, n := readUMPVarint(enc)
		if n != len(enc) || got != want {
			t.Fatalf("UMP varint round-trip mismatch for %d: got=%d n=%d len=%d", want, got, n, len(enc))
		}
	}

	req := encodeSABRRequest(sabrRequestParams{
		playerTimeMs:       300000,
		elapsedWallMs:      1200,
		bandwidthBps:       6_000_000,
		enabledTrackTypes:  sabrTrackVideoAndAudio,
		video:              SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Bitrate: 2_000_000, Codecs: "avc1.4D401F"},
		audio:              &SABRTrack{Itag: 140, Bitrate: 128_000, AudioChannels: 2, Codecs: "mp4a.40.2"},
		videoInitialized:   true,
		audioInitialized:   true,
		ustreamerConfig:    []byte("cfg-bytes"),
		clientNameID:       1,
		clientVersion:      "2.20261125.00.00",
		poToken:            []byte("po-token-bytes"),
		playbackCookie:     []byte("cookie-1"),
		sabrContexts:       map[int][]byte{2: []byte("ctx-val")},
		activeContextTypes: map[int]bool{2: true},
	})
	fields, err := parsePBFields(req)
	if err != nil {
		t.Fatalf("parsePBFields(req): %v", err)
	}
	found := map[int]bool{}
	for _, f := range fields {
		found[f.field] = true
	}
	for _, wantField := range []int{1, 2, 5, 16, 17, 19} {
		if !found[wantField] {
			t.Fatalf("missing field %d in encoded VideoPlaybackAbrRequest", wantField)
		}
	}
}

func makeSynthSABRMedia() (vInit, aInit []byte, vSegs, aSegs [][]byte) {
	// 3 segments of 1.0s each for both video (16kHz) and audio (48kHz).
	vRawInit := makeSynthVideoInit(16000, 0)
	aRawInit := makeSynthAudioInit(48000, 0)
	var vRefs, aRefs []struct {
		size uint32
		dur  uint32
	}
	for i := range 3 {
		vSeg := makeSynthFragment(1, uint64(i*16000), []synthSample{
			{dur: 8000, cto: 0, data: makeAVCCSample([]byte{0x65, 0x88, byte(i + 1), 0x02, 0x03})},
			{dur: 8000, cto: -4000, data: makeAVCCSample([]byte{0x41, 0x9A, byte(i + 1), 0x05, 0x06})},
		})
		vSegs = append(vSegs, vSeg)
		vRefs = append(vRefs, struct {
			size uint32
			dur  uint32
		}{size: uint32(len(vSeg)), dur: 16000})

		// 48000 ticks = ~47 AAC frames of 1024 ticks (~1.002s); keep 4 samples per segment for fast test.
		aSeg := makeSynthFragment(2, uint64(i*48000), []synthSample{
			{dur: 12000, data: []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i + 1)}},
			{dur: 12000, data: []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i + 2)}},
			{dur: 12000, data: []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i + 3)}},
			{dur: 12000, data: []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i + 4)}},
		})
		aSegs = append(aSegs, aSeg)
		aRefs = append(aRefs, struct {
			size uint32
			dur  uint32
		}{size: uint32(len(aSeg)), dur: 48000})
	}
	vSIDX := makeSynthSIDX(0, 16000, 0, 0, vRefs)
	aSIDX := makeSynthSIDX(0, 48000, 0, 0, aRefs)
	return append(vRawInit, vSIDX...), append(aRawInit, aSIDX...), vSegs, aSegs
}

func extractPlayerTimeMs(body []byte) int64 {
	fields, _ := parsePBFields(body)
	for _, f := range fields {
		if f.field == 1 {
			sub, _ := parsePBFields(f.bytes)
			for _, sf := range sub {
				if sf.field == 28 {
					return int64(sf.varint)
				}
			}
		}
	}
	return 0
}

func extractPoTokenFromReq(body []byte) []byte {
	fields, _ := parsePBFields(body)
	for _, f := range fields {
		if f.field == 19 {
			sub, _ := parsePBFields(f.bytes)
			for _, sf := range sub {
				if sf.field == 2 {
					return sf.bytes
				}
			}
		}
	}
	return nil
}

func TestSABRProxyFMP4AndSeek(t *testing.T) {
	t.Parallel()
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	var edgeCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/initial" {
			var red pbWriter
			red.str(1, srv.URL+"/edge")
			w.Header().Set("Content-Type", "application/vnd.yt-ump")
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartSabrRedirect, data: red.buf}}))
			return
		}
		edgeCalls.Add(1)
		pt := extractPlayerTimeMs(body)

		var parts []umpPart
		var sps pbWriter
		sps.varint(1, sabrProtectionOK)
		parts = append(parts, umpPart{typ: umpPartStreamProtectionStatus, data: sps.buf})

		var nrp pbWriter
		nrp.bytes(7, []byte("ck-next"))
		parts = append(parts, umpPart{typ: umpPartNextRequestPolicy, data: nrp.buf})

		if pt == 0 {
			parts = append(parts, buildSABRFormatInitMetaPart("vid1", 136, 3, 3000, `video/mp4; codecs="avc1.4D401F"`))
			parts = append(parts, buildSABRFormatInitMetaPart("vid1", 140, 3, 3000, `audio/mp4; codecs="mp4a.40.2"`))
			parts = append(parts, buildSABRMediaParts(1, "vid1", 136, true, 0, 0, 0, vInit)...)
			parts = append(parts, buildSABRMediaParts(2, "vid1", 140, true, 0, 0, 0, aInit)...)
			parts = append(parts, buildSABRMediaParts(3, "vid1", 136, false, 1, 0, 1000, vSegs[0])...)
			parts = append(parts, buildSABRMediaParts(4, "vid1", 140, false, 1, 0, 1000, aSegs[0])...)
		} else {
			// Seek to segment 3 (2000ms) -> return both video+audio seg 3.
			segIdx := min(2, max(0, int(pt/1000)))
			parts = append(parts, buildSABRMediaParts(5, "vid1", 136, false, segIdx+1, int64(segIdx*1000), 1000, vSegs[segIdx])...)
			parts = append(parts, buildSABRMediaParts(6, "vid1", 140, false, segIdx+1, int64(segIdx*1000), 1000, aSegs[segIdx])...)
		}

		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid1",
		StreamingURL:    srv.URL + "/initial",
		UstreamerConfig: []byte("ustreamer-cfg"),
		PoToken:         []byte("valid-pot"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Bitrate: 1_500_000, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, Bitrate: 128_000, AudioChannels: 2, Codecs: "mp4a.40.2"},
		Duration:        3 * time.Second,
		ForceMuxedFMP4:  true,
	}

	proxyURL, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{
		SABR:   src,
		Client: srv.Client(),
	}, true)
	if err != nil {
		t.Fatalf("registerOptions SABR: %v", err)
	}
	defer release()

	base := strings.TrimSuffix(proxyURL, "stream.m3u8")
	get := func(leaf string) []byte {
		t.Helper()
		resp, err := http.Get(base + leaf)
		if err != nil {
			t.Fatalf("GET %s: %v", leaf, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d (%s)", leaf, resp.StatusCode, string(b))
		}
		return b
	}

	playlist := string(get("stream.m3u8"))
	if !strings.Contains(playlist, "#EXT-X-VERSION:7") || !strings.Contains(playlist, `#EXT-X-MAP:URI="init.mp4"`) || !strings.Contains(playlist, "seg_2.m4s") || strings.Contains(playlist, "seg_3.m4s") {
		t.Fatalf("unexpected muxed fMP4 playlist:\n%s", playlist)
	}
	if got := get("init.mp4"); bytes.Count(got, []byte("trak")) != 2 {
		t.Fatalf("muxed init does not contain both tracks")
	}
	validSegment := func(got []byte) bool {
		return len(got) >= 8 && string(got[4:8]) == "moof" && bytes.Count(got, []byte("traf")) == 2
	}
	if got := get("seg_0.m4s"); !validSegment(got) {
		t.Fatal("seg_0 is not a muxed fMP4 segment")
	}
	initialCalls := edgeCalls.Load()
	if initialCalls < 1 || initialCalls > 2 {
		t.Fatalf("bootstrap + opening segment used %d edge requests", initialCalls)
	}

	// Random seek to seg 3: one SABR request supplies both tracks for the mux.
	if got := get("seg_2.m4s"); !validSegment(got) {
		t.Fatal("seg_2 is not a muxed fMP4 segment after seek")
	}
	if calls := edgeCalls.Load(); calls != initialCalls+1 {
		t.Fatalf("expected seek to seg 3 to add one edge request after %d opening requests, got %d", initialCalls, calls)
	}
}

// The player starts on the first segments of the opening answer while the
// rest of it is still on its way.
func TestSABRPlaysBeforeTheOpeningAnswerEnds(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves H.264/HEVC SABR through its MPEG-TS bridge; this test targets split fMP4")
	}
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	rest := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		var head []umpPart
		head = append(head, buildSABRFormatInitMetaPart("vid1", 136, 3, 3000, `video/mp4; codecs="avc1.4D401F"`))
		head = append(head, buildSABRFormatInitMetaPart("vid1", 140, 3, 3000, `audio/mp4; codecs="mp4a.40.2"`))
		head = append(head, buildSABRMediaParts(1, "vid1", 136, true, 0, 0, 0, vInit)...)
		head = append(head, buildSABRMediaParts(2, "vid1", 140, true, 0, 0, 0, aInit)...)
		head = append(head, buildSABRMediaParts(3, "vid1", 136, false, 1, 0, 1000, vSegs[0])...)
		head = append(head, buildSABRMediaParts(4, "vid1", 140, false, 1, 0, 1000, aSegs[0])...)
		w.Write(writeUMPParts(head))
		w.(http.Flusher).Flush()
		select {
		case <-rest:
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Second):
		}
		var tail []umpPart
		for i := 1; i < 3; i++ {
			tail = append(tail, buildSABRMediaParts(byte(5+2*i), "vid1", 136, false, i+1, int64(i*1000), 1000, vSegs[i])...)
			tail = append(tail, buildSABRMediaParts(byte(6+2*i), "vid1", 140, false, i+1, int64(i*1000), 1000, aSegs[i])...)
		}
		w.Write(writeUMPParts(tail))
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid1",
		StreamingURL:    srv.URL + "/edge",
		UstreamerConfig: []byte("ustreamer-cfg"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Bitrate: 1_500_000, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, Bitrate: 128_000, AudioChannels: 2, Codecs: "mp4a.40.2"},
		Duration:        3 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	proxyURL, release, err := localProxy.registerOptions(ctx, "", StreamOptions{SABR: src, Client: srv.Client()}, true)
	if err != nil {
		t.Fatalf("registerOptions with the answer half sent: %v", err)
	}
	defer release()
	base := strings.TrimSuffix(proxyURL, "stream.m3u8")
	get := func(leaf string) []byte {
		t.Helper()
		resp, err := http.Get(base + leaf)
		if err != nil {
			t.Fatalf("GET %s: %v", leaf, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d (%s)", leaf, resp.StatusCode, b)
		}
		return b
	}
	if got := get("video_seg_1.m4s"); !bytes.Equal(got, vSegs[0]) {
		t.Fatal("video_seg_1 mismatch")
	}
	if got := get("audio_seg_1.m4s"); !bytes.Equal(got, aSegs[0]) {
		t.Fatal("audio_seg_1 mismatch")
	}

	close(rest)
	if got := get("video_seg_3.m4s"); !bytes.Equal(got, vSegs[2]) {
		t.Fatal("video_seg_3 mismatch")
	}
	if got := get("audio_seg_2.m4s"); !bytes.Equal(got, aSegs[1]) {
		t.Fatal("audio_seg_2 mismatch")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the rest of the opening answer took %d requests in all, want 1", n)
	}
}

func TestSABRSeekBatchSurvivesCallerCancellation(t *testing.T) {
	t.Parallel()
	batchStarted, sendAudio, batchStopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			http.Error(w, "duplicate batch", http.StatusBadRequest)
			return
		}
		defer close(batchStopped)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		close(batchStarted)
		select {
		case <-sendAudio:
		case <-r.Context().Done():
			return
		}
		w.Write(writeUMPParts(buildSABRMediaParts(1, "vid", 140, false, 1, 0, 1000, []byte("audio"))))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	life, closePlan := context.WithTimeout(t.Context(), 3*time.Second)
	defer closePlan()
	makeTrack := func(itag int) *sabrTrackState {
		track := newSABRTrackState(SABRTrack{Itag: itag})
		track.numSegs = 1
		track.cumDurSec = []float64{0, 1}
		return track
	}
	p := &sabrPlan{life: life, client: upstream.Client(), sabrURL: upstream.URL,
		video: makeTrack(136), audio: makeTrack(140), progress: make(chan struct{})}
	videoCtx, cancelVideo := context.WithCancel(life)
	defer cancelVideo()
	video := make(chan error, 1)
	go func() {
		_, err := p.getSegment(videoCtx, p.video, 1)
		video <- err
	}()
	select {
	case <-batchStarted:
	case <-life.Done():
		t.Fatal("SABR seek did not start")
	}
	cancelVideo()
	if err := <-video; !errors.Is(err, context.Canceled) {
		t.Fatalf("video cancellation: %v", err)
	}
	close(sendAudio)
	if data, err := p.getSegment(life, p.audio, 1); err != nil || string(data) != "audio" || calls.Load() != 1 {
		t.Fatalf("sibling audio=%q err=%v batches=%d", data, err, calls.Load())
	}
	closePlan()
	select {
	case <-batchStopped:
	case <-time.After(time.Second):
		t.Fatal("closing the plan did not cancel the upstream batch")
	}
}

func BenchmarkSABRBatchFirstSegment(b *testing.B) {
	var requests, sentBytes atomic.Int64
	payload := bytes.Repeat([]byte{0x53}, 4096)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		requests.Add(1)
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		for i := 1; i <= 5; i++ {
			if i > 1 {
				time.Sleep(3 * time.Millisecond)
			}
			parts := buildSABRMediaParts(byte(i), "vid", 136, false, i, int64(i-1)*1000, 1000, payload)
			n, err := w.Write(writeUMPParts(parts))
			sentBytes.Add(int64(n))
			if err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	b.ReportAllocs()
	var firstTime time.Duration
	for range b.N {
		b.StopTimer()
		track := newSABRTrackState(SABRTrack{Itag: 136})
		track.numSegs = 5
		track.cumDurSec = []float64{0, 1, 2, 3, 4, 5}
		plan := &sabrPlan{life: b.Context(), client: server.Client(), video: track, sabrURL: server.URL, progress: make(chan struct{})}
		b.StartTimer()
		start := time.Now()
		data, err := plan.getSegment(b.Context(), track, 1)
		firstTime += time.Since(start)
		if err != nil || !bytes.Equal(data, payload) {
			b.Fatalf("segment 1: len=%d err=%v", len(data), err)
		}
		data, err = plan.getSegment(b.Context(), track, 5)
		if err != nil || !bytes.Equal(data, payload) {
			b.Fatalf("segment 5: len=%d err=%v", len(data), err)
		}
		plan.fetchMu.Lock()
		plan.fetchMu.Unlock()
	}
	b.StopTimer()
	b.ReportMetric(float64(requests.Load())/float64(b.N), "HTTP/op")
	b.ReportMetric(float64(sentBytes.Load())/float64(b.N), "UMP-B/op")
	b.ReportMetric(float64(firstTime.Microseconds())/float64(b.N), "us/first-segment")
}

func TestSABRProxyMPEGTS(t *testing.T) {
	t.Parallel()
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var parts []umpPart
		parts = append(parts, buildSABRMediaParts(1, "vid-ts", 136, true, 0, 0, 0, vInit)...)
		parts = append(parts, buildSABRMediaParts(2, "vid-ts", 140, true, 0, 0, 0, aInit)...)
		for i := range 3 {
			parts = append(parts, buildSABRMediaParts(byte(10+i), "vid-ts", 136, false, i+1, int64(i*1000), 1000, vSegs[i])...)
			parts = append(parts, buildSABRMediaParts(byte(20+i), "vid-ts", 140, false, i+1, int64(i*1000), 1000, aSegs[i])...)
		}
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid-ts",
		StreamingURL:    srv.URL,
		UstreamerConfig: []byte("cfg"),
		PoToken:         []byte("pot"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		ForceMPEGTS:     true,
	}

	proxyURL, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{
		SABR:   src,
		Client: srv.Client(),
	}, true)
	if err != nil {
		t.Fatalf("registerOptions SABR TS: %v", err)
	}
	defer release()

	base := strings.TrimSuffix(proxyURL, "stream.m3u8")
	resp, err := http.Get(proxyURL)
	if err != nil {
		t.Fatalf("GET stream.m3u8: %v", err)
	}
	m3u8, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(m3u8), "seg_0.ts") || !strings.Contains(string(m3u8), "seg_2.ts") {
		t.Fatalf("unexpected TS playlist:\n%s", string(m3u8))
	}

	for i := range 3 {
		r2, err := http.Get(fmt.Sprintf("%sseg_%d.ts", base, i))
		if err != nil {
			t.Fatalf("GET seg_%d.ts: %v", i, err)
		}
		ts, _ := io.ReadAll(r2.Body)
		r2.Body.Close()
		if r2.StatusCode != http.StatusOK || len(ts) == 0 || len(ts)%188 != 0 || ts[0] != 0x47 {
			t.Fatalf("seg_%d.ts invalid MPEG-TS: status=%d len=%d", i, r2.StatusCode, len(ts))
		}
	}
}

func TestSABRProtectionRefreshPoToken(t *testing.T) {
	t.Parallel()
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	var minted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pot := string(extractPoTokenFromReq(body))
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		if pot != "fresh-pot" {
			var sps pbWriter
			sps.varint(1, sabrProtectionRejected)
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartStreamProtectionStatus, data: sps.buf}}))
			return
		}
		var parts []umpPart
		var sps pbWriter
		sps.varint(1, sabrProtectionOK)
		parts = append(parts, umpPart{typ: umpPartStreamProtectionStatus, data: sps.buf})
		parts = append(parts, buildSABRMediaParts(1, "vid-po", 136, true, 0, 0, 0, vInit)...)
		parts = append(parts, buildSABRMediaParts(2, "vid-po", 140, true, 0, 0, 0, aInit)...)
		parts = append(parts, buildSABRMediaParts(3, "vid-po", 136, false, 1, 0, 1000, vSegs[0])...)
		parts = append(parts, buildSABRMediaParts(4, "vid-po", 140, false, 1, 0, 1000, aSegs[0])...)
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid-po",
		StreamingURL:    srv.URL,
		UstreamerConfig: []byte("cfg"),
		PoToken:         []byte("stale-pot"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		OnMintPo: func(ctx context.Context) ([]byte, error) {
			minted.Add(1)
			return []byte("fresh-pot"), nil
		},
	}

	_, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{
		SABR:   src,
		Client: srv.Client(),
	}, true)
	if err != nil {
		t.Fatalf("expected OnMintPo recovery, got err: %v", err)
	}
	defer release()
	if minted.Load() != 1 {
		t.Fatalf("expected OnMintPo called once, got %d", minted.Load())
	}
}

func extractActiveContextsFromReq(body []byte) (active map[int][]byte, unsent []int) {
	active = map[int][]byte{}
	fields, _ := parsePBFields(body)
	for _, f := range fields {
		if f.field != 19 {
			continue
		}
		sub, _ := parsePBFields(f.bytes)
		for _, sf := range sub {
			switch sf.field {
			case 5:
				cf, _ := parsePBFields(sf.bytes)
				var typ int
				var val []byte
				for _, c := range cf {
					if c.field == 1 {
						typ = int(c.varint)
					} else if c.field == 2 {
						val = c.bytes
					}
				}
				if typ != 0 {
					active[typ] = val
				}
			case 6:
				unsent = appendPBVarintInts(unsent, sf)
			}
		}
	}
	return active, unsent
}

func TestSABRMultiHopRedirectsPackedPolicyAndBackoff(t *testing.T) {
	t.Parallel()
	// Simulates a realistic 5-hop YouTube SABR bootstrap (> old sabrMaxRedirects=3):
	// hop 0: redirect edge1 -> edge2
	// hop 1: redirect edge2 -> edge3 (with a new n= solved via OnSolveN)
	// hop 2: SABR_CONTEXT_UPDATE(type=2, sendByDefault=false) + packed SABR_CONTEXT_SENDING_POLICY(start=[2]) + backoff
	// hop 3: SSAI ad segment (other videoID) + backoff
	// hop 4: verifies active context type=2 and solved n=, returns init + media segments.
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	var hops atomic.Int32
	var solvedCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		step := hops.Add(1)
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		switch step {
		case 1:
			var red pbWriter
			red.str(1, srv.URL+"/edge2?n=initSolved")
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartSabrRedirect, data: red.buf}}))
		case 2:
			var red pbWriter
			red.str(1, srv.URL+"/edge3?n=rawChallengeN")
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartSabrRedirect, data: red.buf}}))
		case 3:
			if gotN := r.URL.Query().Get("n"); gotN != "solvedChallengeN" {
				http.Error(w, "unsolved n="+gotN, http.StatusForbidden)
				return
			}
			// Send context update (sendByDefault=false) + PACKED start_policy=[2] + 5ms backoff.
			var cu pbWriter
			cu.varint(1, 2)
			cu.bytes(3, []byte("ctx-secret"))
			cu.varint(4, 0)
			cu.varint(5, sabrWriteOverwrite)

			var pol pbWriter
			var packed []byte
			packed = appendPBVarint(packed, 2)
			pol.bytes(1, packed) // packed repeated int32 wire type 2

			var nrp pbWriter
			nrp.varint(4, 5) // 5ms backoff
			nrp.bytes(7, []byte("cookie-2"))

			_, _ = w.Write(writeUMPParts([]umpPart{
				{typ: umpPartSabrContextUpdate, data: cu.buf},
				{typ: umpPartSabrContextSendingPol, data: pol.buf},
				{typ: umpPartNextRequestPolicy, data: nrp.buf},
			}))
		case 4:
			active, _ := extractActiveContextsFromReq(body)
			if string(active[2]) != "ctx-secret" {
				http.Error(w, "missing active sabr context 2", http.StatusBadRequest)
				return
			}
			// Return an SSAI ad segment with a different videoID so target segments == 0.
			adParts := buildSABRMediaParts(1, "ad-vid-999", 136, false, 1, 0, 1000, []byte("ad-bytes"))
			_, _ = w.Write(writeUMPParts(adParts))
		default:
			var parts []umpPart
			parts = append(parts, buildSABRMediaParts(1, "vid-multi", 136, true, 0, 0, 0, vInit)...)
			parts = append(parts, buildSABRMediaParts(2, "vid-multi", 140, true, 0, 0, 0, aInit)...)
			parts = append(parts, buildSABRMediaParts(3, "vid-multi", 136, false, 1, 0, 1000, vSegs[0])...)
			parts = append(parts, buildSABRMediaParts(4, "vid-multi", 140, false, 1, 0, 1000, aSegs[0])...)
			_, _ = w.Write(writeUMPParts(parts))
		}
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid-multi",
		StreamingURL:    srv.URL + "/edge1?n=initSolved",
		UstreamerConfig: []byte("cfg"),
		PoToken:         []byte("pot"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		OnSolveN: func(ctx context.Context, origN string) (string, error) {
			solvedCalls.Add(1)
			if origN == "rawChallengeN" {
				return "solvedChallengeN", nil
			}
			return origN, nil
		},
	}

	_, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{
		SABR:   src,
		Client: srv.Client(),
	}, true)
	if err != nil {
		t.Fatalf("multi-hop SABR should succeed, got err: %v", err)
	}
	defer release()
	if solvedCalls.Load() != 1 {
		t.Fatalf("expected OnSolveN called once for changed n, got %d", solvedCalls.Load())
	}
	if hops.Load() != 5 {
		t.Fatalf("expected 5 SABR hops, got %d", hops.Load())
	}
}

func TestSABRRedirectLoopRecoversViaReload(t *testing.T) {
	t.Parallel()
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	var reloads atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		switch r.URL.Path {
		case "/loopA":
			var red pbWriter
			red.str(1, srv.URL+"/loopB")
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartSabrRedirect, data: red.buf}}))
		case "/loopB":
			var red pbWriter
			red.str(1, srv.URL+"/loopA")
			_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartSabrRedirect, data: red.buf}}))
		case "/fresh":
			var parts []umpPart
			parts = append(parts, buildSABRMediaParts(1, "vid-loop", 136, true, 0, 0, 0, vInit)...)
			parts = append(parts, buildSABRMediaParts(2, "vid-loop", 140, true, 0, 0, 0, aInit)...)
			parts = append(parts, buildSABRMediaParts(3, "vid-loop", 136, false, 1, 0, 1000, vSegs[0])...)
			parts = append(parts, buildSABRMediaParts(4, "vid-loop", 140, false, 1, 0, 1000, aSegs[0])...)
			_, _ = w.Write(writeUMPParts(parts))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &SABRSource{
		VideoID:         "vid-loop",
		StreamingURL:    srv.URL + "/loopA",
		UstreamerConfig: []byte("cfg"),
		PoToken:         []byte("pot"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720, Codecs: "avc1.4D401F"},
		Audio:           &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		OnReload: func(ctx context.Context, _ string) (SABRReloadResult, error) {
			reloads.Add(1)
			return SABRReloadResult{StreamingURL: srv.URL + "/fresh"}, nil
		},
	}

	_, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{
		SABR:   src,
		Client: srv.Client(),
	}, true)
	if err != nil {
		t.Fatalf("expected redirect loop recovery via OnReload, got err: %v", err)
	}
	defer release()
	if reloads.Load() != 1 {
		t.Fatalf("expected 1 reload, got %d", reloads.Load())
	}
}

func TestSABRNextFallbackURL(t *testing.T) {
	t.Parallel()
	in := "https://rr5---sn-ogul7nez.googlevideo.com/videoplayback?fvip=3&mn=sn-ogul7nez%2Csn-oj3pm5-53&rn=1"
	got, ok := sabrNextFallbackURL(in)
	if !ok {
		t.Fatal("expected fallback URL")
	}
	if !strings.HasPrefix(got, "https://rr3---sn-oj3pm5-53.googlevideo.com/videoplayback?") || !strings.Contains(got, "fallback_count=1") {
		t.Fatalf("unexpected fallback URL: %s", got)
	}
	if _, ok2 := sabrNextFallbackURL(got); ok2 {
		t.Fatal("expected no further fallback after exhausting mn list")
	}
}

func TestSABRLiveSegmentsMakeAnOpenPlaylist(t *testing.T) {
	t.Parallel()
	box := func(typ string, payload int) []byte {
		b := make([]byte, 8+payload)
		b[3] = byte(8 + payload)
		copy(b[4:8], typ)
		return b
	}
	seg := slices.Concat(box("ftyp", 4), box("moov", 8), box("emsg", 2), box("moof", 6), box("mdat", 10))
	init, media := splitLiveSegment(seg)
	if string(init[4:8]) != "ftyp" || len(init) != 12+16 {
		t.Fatalf("init = %d bytes starting %q, want ftyp+moov", len(init), init[4:8])
	}
	if string(media[4:8]) != "moof" || len(media) != 14+18 {
		t.Fatalf("media = %d bytes starting %q, want moof+mdat", len(media), media[4:8])
	}

	ts := newSABRTrackState(SABRTrack{Itag: 137})
	for i, n := range []int{100, 101, 102} {
		ts.putSegAt(n, media, int64(1_000_000+i*5000), 0) // live headers carry no duration
	}
	pl := buildSABRLivePlaylist(ts, "video_init.mp4", "video_seg_")
	for _, want := range []string{"#EXT-X-MEDIA-SEQUENCE:100", "#EXTINF:5.000,\nvideo_seg_102.m4s", "#EXT-X-TARGETDURATION:5"} {
		if !strings.Contains(pl, want) {
			t.Fatalf("playlist lacks %q:\n%s", want, pl)
		}
	}
	if strings.Contains(pl, "ENDLIST") || strings.Contains(pl, "VOD") {
		t.Fatalf("live playlist must stay open:\n%s", pl)
	}
}

func newSABRFullLivePlan() (*sabrPlan, []byte) {
	track := newSABRTrackState(SABRTrack{Itag: 137})
	track.live = true
	segment := bytes.Repeat([]byte{0x5a}, 4<<20)
	for n := 1; n <= 8; n++ {
		track.putSegAt(n, segment, int64(n-1)*5000, 5000)
	}
	return &sabrPlan{
		src:       SABRSource{Live: true, VideoID: "vid-live"},
		video:     track,
		progress:  make(chan struct{}),
		startedAt: time.Now(),
	}, segment
}

func TestSABRLiveFullPlaylistAdvances(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	plan, segment := newSABRFullLivePlan()
	getPlaylist := func() string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/video.m3u8", nil)
		w := httptest.NewRecorder()
		plan.serve(r.Context(), w, r, "video.m3u8")
		if w.Code != http.StatusOK {
			t.Fatalf("playlist status = %d, want 200", w.Code)
		}
		return w.Body.String()
	}
	initial := getPlaylist()
	if strings.Count(initial, "#EXTINF:") != 8 || !strings.Contains(initial, "video_seg_8.m4s\n") {
		t.Fatalf("initial playlist does not end with the eighth segment:\n%s", initial)
	}

	requests := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("rn") != "0" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			select {
			case requests <- body:
			case <-r.Context().Done():
			}
			return
		}
		var parts []umpPart
		for n := 9; n <= 12; n++ {
			parts = append(parts, buildSABRMediaParts(byte(n), plan.src.VideoID, plan.video.track.Itag,
				false, n, int64(n-1)*5000, 5000, segment)...)
		}
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer upstream.Close()
	plan.client, plan.sabrURL = upstream.Client(), upstream.URL
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		plan.followLive(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var request []byte
	select {
	case request = <-requests:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the next upstream SABR request")
	}
	fields, err := parsePBFields(request)
	if err != nil {
		t.Fatal(err)
	}
	var start, end uint64
	for _, f := range fields {
		if f.field != 3 {
			continue
		}
		buffered, err := parsePBFields(f.bytes)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range buffered {
			switch field.field {
			case 4:
				start = field.varint
			case 5:
				end = field.varint
			}
		}
	}
	if start != 5 || end != 12 {
		t.Errorf("next upstream buffered range = %d..%d, want 5..12", start, end)
	}
	playlist := getPlaylist()
	if !strings.Contains(playlist, "#EXT-X-MEDIA-SEQUENCE:5\n") || strings.Count(playlist, "#EXTINF:") != 8 ||
		!strings.HasSuffix(playlist, "video_seg_12.m4s\n") {
		t.Errorf("reloaded playlist does not list segments 5..12:\n%s", playlist)
	}
}

func TestSABRLivePublishedSegmentSurvivesHEAD(t *testing.T) {
	t.Parallel()
	plan, segment := newSABRFullLivePlan()
	request := func(method, leaf string) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, method, "/"+leaf, nil)
		w := httptest.NewRecorder()
		plan.serve(ctx, w, r, leaf)
		return w
	}
	const leaf = "video_seg_2.m4s"
	published := request(http.MethodGet, "video.m3u8")
	if published.Code != http.StatusOK || !strings.Contains(published.Body.String(), "\n"+leaf+"\n") {
		t.Fatalf("playlist status = %d, want 200 with %s:\n%s", published.Code, leaf, published.Body)
	}
	head := request(http.MethodHead, leaf)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != fmt.Sprint(len(segment)) {
		t.Fatalf("HEAD status = %d, Content-Length = %q, body bytes = %d", head.Code, head.Header().Get("Content-Length"), head.Body.Len())
	}
	plan.video.putSegAt(9, segment, 40000, 5000)
	get := request(http.MethodGet, leaf)
	if get.Code != http.StatusOK || !bytes.Equal(get.Body.Bytes(), segment) {
		t.Fatalf("GET after HEAD and segment 9 arrival = HTTP %d with %d bytes, want HTTP 200 with the full %d-byte segment", get.Code, get.Body.Len(), len(segment))
	}
}

func TestSABRAdSlotsAreDeclined(t *testing.T) {
	t.Parallel()
	double := func(w *pbWriter, field int, v float64) {
		w.tag(field, pbWireI64)
		w.buf = binary.LittleEndian.AppendUint64(w.buf, math.Float64bits(v))
	}
	var list pbWriter
	list.msg(1, func(info *pbWriter) {
		info.msg(1, func(c *pbWriter) {
			c.varint(1, 1) // ad
			c.varint(2, 1) // START
			double(c, 3, 60)
			double(c, 4, 2)
			c.str(6, "cue-1")
		})
		info.msg(4, func(tr *pbWriter) {
			tr.varint(1, 8_844_400_000)
			tr.varint(3, 1000)
		})
	})
	ads := decodeSABRCuepointList(list.buf)
	if len(ads) != 1 || ads[0].id != "cue-1" || ads[0].stop || ads[0].startMs != 8_844_398_000 || ads[0].durMs != 60_000 {
		t.Fatalf("ads = %+v", ads)
	}

	req := encodeSABRRequest(sabrRequestParams{video: SABRTrack{Itag: 137}, adSkips: ads})
	fields, err := parsePBFields(req)
	if err != nil {
		t.Fatal(err)
	}
	var declined []pbField
	for _, f := range fields {
		if f.field == 24 {
			declined, _ = parsePBFields(f.bytes)
		}
	}
	got := map[int]string{}
	for _, f := range declined {
		if f.wire == pbWireLen {
			got[f.field] = string(f.bytes)
		} else {
			got[f.field] = fmt.Sprint(f.varint)
		}
	}
	if got[7] != "cue-1" || got[8] != "11" || got[11] != "60000" {
		t.Fatalf("ssap_playback_info = %v, want cue-1 declined (state 11) for 60000ms", got)
	}
}

func TestSABROnBackoffNotifiesLongWait(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		var nrp pbWriter
		nrp.varint(4, 12000) // 12s pre-roll backoff
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts([]umpPart{{typ: umpPartNextRequestPolicy, data: nrp.buf}}))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var gotWait time.Duration
	src := &SABRSource{
		VideoID:         "vid1",
		StreamingURL:    srv.URL + "/videoplayback",
		UstreamerConfig: []byte("cfg"),
		Video:           SABRTrack{Itag: 136, Width: 1280, Height: 720},
		OnBackoff: func(wait time.Duration) {
			gotWait = wait
			cancel() // abort wait immediately once callback fires
		},
	}
	_, err := newSABRPlan(ctx, ctx, srv.Client(), src, nil)
	if err == nil {
		t.Fatal("expected cancellation error after OnBackoff")
	}
	if gotWait != 12*time.Second {
		t.Fatalf("OnBackoff wait = %v, want 12s", gotWait)
	}
}

func TestSABRSegCacheRespectsByteBudget(t *testing.T) {
	t.Parallel()
	const (
		segCount = 48
		segSize  = 5 << 20 // 5 MiB per segment (240 MiB uncapped)
		minKeep  = 2
	)
	ts := newSABRTrackState(SABRTrack{Itag: 313, Width: 3840, Height: 2160})
	sharedPayload := make([]byte, segSize)
	for i := 1; i <= segCount; i++ {
		// Reuse one backing array; this test measures cache entry byte accounting,
		// not independently allocated heap size.
		ts.putSeg(i, sharedPayload)
	}

	var sum int
	for _, b := range ts.segCache {
		sum += len(b)
	}
	t.Logf("retained %d segments with %d entry-payload bytes (%.2f MiB)",
		len(ts.segCache), ts.segBytes, float64(ts.segBytes)/(1<<20))

	if ts.segBytes != sum {
		t.Fatalf("segBytes = %d, sum(segCache) = %d", ts.segBytes, sum)
	}
	if ts.segBytes > sabrSegCacheBytes {
		t.Fatalf("segBytes = %d exceeds sabrSegCacheBytes = %d", ts.segBytes, sabrSegCacheBytes)
	}
	if len(ts.segCache) != len(ts.segOrder) {
		t.Fatalf("len(segCache) = %d != len(segOrder) = %d", len(ts.segCache), len(ts.segOrder))
	}
	if len(ts.segCache) < minKeep {
		t.Fatalf("len(segCache) = %d < minKeep %d", len(ts.segCache), minKeep)
	}
	for seg := segCount - minKeep + 1; seg <= segCount; seg++ {
		if _, ok := ts.getSeg(seg); !ok {
			t.Fatalf("expected recent segment %d to remain cached", seg)
		}
	}

	// Overwrite the oldest cached segment (segOrder[0]) with a larger 10 MiB payload;
	// remaining older segments must evict so segBytes stays within sabrSegCacheBytes.
	oldest := ts.segOrder[0]
	ts.putSeg(oldest, make([]byte, 10<<20))
	if ts.segBytes > sabrSegCacheBytes {
		t.Fatalf("after overwriting oldest segment with 10 MiB: segBytes = %d > %d", ts.segBytes, sabrSegCacheBytes)
	}
	if _, ok := ts.getSeg(oldest); !ok {
		t.Fatalf("overwritten segment %d was unexpectedly evicted", oldest)
	}
	sum = 0
	for _, b := range ts.segCache {
		sum += len(b)
	}
	if ts.segBytes != sum {
		t.Fatalf("after 10 MiB overwrite: segBytes = %d, sum(segCache) = %d", ts.segBytes, sum)
	}
	if len(ts.segCache) != len(ts.segOrder) {
		t.Fatalf("after 10 MiB overwrite: len(segCache) = %d != len(segOrder) = %d", len(ts.segCache), len(ts.segOrder))
	}

	// Overwrite with a smaller payload and verify segBytes accounting.
	ts.putSeg(segCount, make([]byte, 1<<20))
	sum = 0
	for _, b := range ts.segCache {
		sum += len(b)
	}
	if ts.segBytes != sum {
		t.Fatalf("after overwrite: segBytes = %d, sum(segCache) = %d", ts.segBytes, sum)
	}
	if len(ts.segCache) != len(ts.segOrder) {
		t.Fatalf("after overwrite: len(segCache) = %d != len(segOrder) = %d", len(ts.segCache), len(ts.segOrder))
	}

	// A published live window retains its first segment while the player starts
	// another segment and a new arrival forces byte-budget eviction.
	live := newSABRTrackState(SABRTrack{Itag: 313, Width: 3840, Height: 2160})
	live.live = true
	livePayload := make([]byte, 4<<20)
	for i := 1; i <= sabrLiveWindow; i++ {
		live.putSegAt(i, livePayload, int64(i*5000), 5000)
	}
	playlist := buildSABRLivePlaylist(live, "video_init.mp4", "video_seg_")
	run := live.liveRun(sabrLiveWindow)
	if len(run) != sabrLiveWindow {
		t.Fatalf("live playlist window len = %d, want %d", len(run), sabrLiveWindow)
	}
	firstOfPublished := run[0]
	if !strings.Contains(playlist, fmt.Sprintf("video_seg_%d.m4s", firstOfPublished)) {
		t.Fatalf("published playlist does not contain first segment %d: %s", firstOfPublished, playlist)
	}
	plan := &sabrPlan{src: SABRSource{Live: true}, video: live}
	leaf := fmt.Sprintf("video_seg_%d.m4s", run[1])
	r := httptest.NewRequest(http.MethodGet, "/"+leaf, nil)
	w := httptest.NewRecorder()
	plan.serve(r.Context(), w, r, leaf)
	if w.Code != http.StatusOK || w.Body.Len() != len(livePayload) {
		t.Fatalf("GET second published segment %d = HTTP %d with %d bytes", run[1], w.Code, w.Body.Len())
	}

	live.putSegAt(sabrLiveWindow+1, livePayload, int64((sabrLiveWindow+1)*5000), 5000)
	if live.segBytes > sabrSegCacheBytes {
		t.Fatalf("live segBytes = %d exceeds sabrSegCacheBytes = %d", live.segBytes, sabrSegCacheBytes)
	}
	if _, ok := live.getSeg(run[1]); ok {
		t.Fatalf("already-read segment %d should be evicted under byte pressure", run[1])
	}
	if _, ok := live.getSeg(firstOfPublished); !ok {
		t.Fatalf("first segment %d from the older published playlist was evicted", firstOfPublished)
	}
	sum = 0
	for _, b := range live.segCache {
		sum += len(b)
	}
	if live.segBytes != sum {
		t.Fatalf("live segBytes = %d, sum(segCache) = %d", live.segBytes, sum)
	}
	if len(live.segCache) != len(live.segOrder) {
		t.Fatalf("live len(segCache) = %d != len(segOrder) = %d", len(live.segCache), len(live.segOrder))
	}

}
