package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEBMLPrimitives(t *testing.T) {
	t.Parallel()
	// Element IDs (1..4 bytes)
	idCases := []struct {
		raw  []byte
		want uint32
		n    int
	}{
		{[]byte{0xA3}, 0xA3, 1},
		{[]byte{0x53, 0xAB}, 0x53AB, 2},
		{[]byte{0x2A, 0xD7, 0xB1}, 0x2AD7B1, 3},
		{[]byte{0x1A, 0x45, 0xDF, 0xA3}, 0x1A45DFA3, 4},
		{[]byte{0x18, 0x53, 0x80, 0x67}, 0x18538067, 4},
	}
	for _, tc := range idCases {
		got, n, ok := readEBMLID(tc.raw)
		if !ok || got != tc.want || n != tc.n {
			t.Fatalf("readEBMLID(%x) = (0x%X, %d, %v), want (0x%X, %d, true)", tc.raw, got, n, ok, tc.want, tc.n)
		}
	}

	// VINT sizes including unknown-size markers
	vintCases := []struct {
		raw     []byte
		want    uint64
		n       int
		unknown bool
	}{
		{[]byte{0x85}, 5, 1, false},
		{[]byte{0xFF}, 0x7F, 1, true},
		{[]byte{0x40, 0x80}, 128, 2, false},
		{[]byte{0x7F, 0xFF}, 0x3FFF, 2, true},
		{[]byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, (1 << 56) - 1, 8, true},
	}
	for _, tc := range vintCases {
		got, n, unk, ok := readEBMLVINT(tc.raw)
		if !ok || got != tc.want || n != tc.n || unk != tc.unknown {
			t.Fatalf("readEBMLVINT(%x) = (%d, %d, unk=%v, ok=%v), want (%d, %d, unk=%v, true)",
				tc.raw, got, n, unk, ok, tc.want, tc.n, tc.unknown)
		}
	}

	// Signed VINT (1-byte bias = 63)
	sv, n, ok := readEBMLSignedVINT([]byte{0x80 | 63})
	if !ok || n != 1 || sv != 0 {
		t.Fatalf("signed VINT 0: got (%d, %d, %v)", sv, n, ok)
	}
	sv, n, ok = readEBMLSignedVINT([]byte{0x80 | 53})
	if !ok || n != 1 || sv != -10 {
		t.Fatalf("signed VINT -10: got (%d, %d, %v)", sv, n, ok)
	}
	sv, n, ok = readEBMLSignedVINT([]byte{0x80 | 73})
	if !ok || n != 1 || sv != 10 {
		t.Fatalf("signed VINT +10: got (%d, %d, %v)", sv, n, ok)
	}
}

func TestSplitMKVLacedFrames(t *testing.T) {
	t.Parallel()
	// 0: No lacing
	frames := splitMKVLacedFrames([]byte{1, 2, 3, 4}, 0)
	if len(frames) != 1 || !bytes.Equal(frames[0], []byte{1, 2, 3, 4}) {
		t.Fatalf("no lacing: got %v", frames)
	}

	// 1: Xiph lacing (3 frames: 260 bytes [0xFF, 0x05], 2 bytes [0x02], 3 bytes remainder)
	var xiph bytes.Buffer
	xiph.WriteByte(2) // numFrames - 1 = 2 -> 3 frames
	xiph.Write([]byte{0xFF, 0x05, 0x02})
	f0 := bytes.Repeat([]byte{'A'}, 260)
	f1 := []byte{'B', 'B'}
	f2 := []byte{'C', 'C', 'C'}
	xiph.Write(f0)
	xiph.Write(f1)
	xiph.Write(f2)
	frames = splitMKVLacedFrames(xiph.Bytes(), 1)
	if len(frames) != 3 || !bytes.Equal(frames[0], f0) || !bytes.Equal(frames[1], f1) || !bytes.Equal(frames[2], f2) {
		t.Fatalf("xiph lacing mismatch: lens=%d,%d,%d", len(frames[0]), len(frames[1]), len(frames[2]))
	}

	// 2: Fixed-size lacing (3 frames of 4 bytes each)
	fixed := append([]byte{2}, []byte("AAAABBBBCCCC")...)
	frames = splitMKVLacedFrames(fixed, 2)
	if len(frames) != 3 || string(frames[0]) != "AAAA" || string(frames[1]) != "BBBB" || string(frames[2]) != "CCCC" {
		t.Fatalf("fixed lacing mismatch: %v", frames)
	}

	// 3: EBML lacing (3 frames: 5, 3 [delta -2], 4 [remainder])
	var ebml bytes.Buffer
	ebml.WriteByte(2)         // 3 frames
	ebml.WriteByte(0x80 | 5)  // first size = 5
	ebml.WriteByte(0x80 | 61) // signed delta = 61 - 63 = -2 -> size = 3
	ebml.WriteString("12345abcWXYZ")
	frames = splitMKVLacedFrames(ebml.Bytes(), 3)
	if len(frames) != 3 || string(frames[0]) != "12345" || string(frames[1]) != "abc" || string(frames[2]) != "WXYZ" {
		t.Fatalf("ebml lacing mismatch: %q %q %q", frames[0], frames[1], frames[2])
	}
}

func encodeTestEBML(id uint32, payload []byte) []byte {
	var idBytes []byte
	switch {
	case id <= 0xFF:
		idBytes = []byte{byte(id)}
	case id <= 0xFFFF:
		idBytes = []byte{byte(id >> 8), byte(id)}
	case id <= 0xFFFFFF:
		idBytes = []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	default:
		idBytes = []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	}
	sz := len(payload)
	var szBytes []byte
	switch {
	case sz < 0x7F:
		szBytes = []byte{0x80 | byte(sz)}
	case sz < 0x3FFF:
		szBytes = []byte{0x40 | byte(sz>>8), byte(sz)}
	default:
		szBytes = []byte{0x20 | byte(sz>>16), byte(sz >> 8), byte(sz)}
	}
	out := make([]byte, 0, len(idBytes)+len(szBytes)+len(payload))
	out = append(out, idBytes...)
	out = append(out, szBytes...)
	out = append(out, payload...)
	return out
}

func TestParseMKVMetadataAndTrackSelection(t *testing.T) {
	t.Parallel()
	// Build SeekHead pointing to Cues at relative offset 100000.
	seekEntry := append(
		encodeTestEBML(ebmlIDSeekID, []byte{0x1C, 0x53, 0xBB, 0x6B}),
		encodeTestEBML(ebmlIDSeekPos, []byte{0x01, 0x86, 0xA0})..., // 100000
	)
	seekHead := encodeTestEBML(ebmlIDSeek, seekEntry)
	positions := make(map[uint32]int64)
	var extra []int64
	parseMKVSeekHead(seekHead, 48, positions, &extra)
	if positions[ebmlIDCues] != 100048 {
		t.Fatalf("Cues offset = %d, want 100048", positions[ebmlIDCues])
	}

	// Build Info with TimestampScale=1000000 and Duration=12500.0 (12.5s).
	var durBytes [4]byte
	binary.BigEndian.PutUint32(durBytes[:], 0x46435000) // float32(12500.0)
	infoPayload := append(
		encodeTestEBML(ebmlIDTimestampScale, []byte{0x0F, 0x42, 0x40}),
		encodeTestEBML(ebmlIDDuration, durBytes[:])...,
	)
	tsScale, dur := parseMKVInfo(infoPayload)
	if tsScale != 1_000_000 || dur != 12500.0 {
		t.Fatalf("parseMKVInfo = (%d, %v), want (1000000, 12500)", tsScale, dur)
	}

	// Build Tracks: MJPEG cover (ignored) + HEVC primary + DTS audio (ignored) + AAC audio + UTF-8 subtitle (ignored).
	coverTrack := encodeTestEBML(ebmlIDTrackEntry, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{1}),
		encodeTestEBML(ebmlIDTrackType, []byte{1}),
		encodeTestEBML(ebmlIDCodecID, []byte("V_MJPEG")),
	}, nil))

	colourBox := encodeTestEBML(ebmlIDColour, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDColourPrimaries, []byte{9}),    // BT.2020
		encodeTestEBML(ebmlIDTransferChar, []byte{16}),      // PQ
		encodeTestEBML(ebmlIDMatrixCoefficients, []byte{9}), // BT.2020nc
	}, nil))
	videoBox := encodeTestEBML(ebmlIDVideo, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDPixelWidth, []byte{0x0F, 0x00}),  // 3840
		encodeTestEBML(ebmlIDPixelHeight, []byte{0x08, 0x70}), // 2160
		colourBox,
	}, nil))
	hevcTrack := encodeTestEBML(ebmlIDTrackEntry, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{2}),
		encodeTestEBML(ebmlIDTrackType, []byte{1}),
		encodeTestEBML(ebmlIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		encodeTestEBML(ebmlIDCodecPrivate, make([]byte, 24)),
		videoBox,
	}, nil))

	dtsTrack := encodeTestEBML(ebmlIDTrackEntry, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{3}),
		encodeTestEBML(ebmlIDTrackType, []byte{2}),
		encodeTestEBML(ebmlIDCodecID, []byte("A_DTS")),
	}, nil))

	var srBytes [4]byte
	binary.BigEndian.PutUint32(srBytes[:], 0x473B8000) // float32(48000.0)
	audioBox := encodeTestEBML(ebmlIDAudio, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDSamplingFreq, srBytes[:]),
		encodeTestEBML(ebmlIDChannels, []byte{2}),
	}, nil))
	aacTrack := encodeTestEBML(ebmlIDTrackEntry, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{4}),
		encodeTestEBML(ebmlIDTrackType, []byte{2}),
		encodeTestEBML(ebmlIDCodecID, []byte("A_AAC")),
		encodeTestEBML(ebmlIDCodecPrivate, []byte{0x11, 0x90}),
		audioBox,
	}, nil))

	subTrack := encodeTestEBML(ebmlIDTrackEntry, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{5}),
		encodeTestEBML(ebmlIDTrackType, []byte{17}),
		encodeTestEBML(ebmlIDCodecID, []byte("S_TEXT/UTF8")),
	}, nil))

	tracksPayload := bytes.Join([][]byte{coverTrack, hevcTrack, dtsTrack, aacTrack, subTrack}, nil)
	tracks := parseMKVTracks(tracksPayload)
	v, a, err := selectMKVTracks(tracks)
	if err != nil {
		t.Fatalf("selectMKVTracks: %v", err)
	}
	if v.number != 2 || v.mp4Codec != "hvc1" || v.width != 3840 || v.height != 2160 || v.colour == nil || v.colour.transfer != 16 {
		t.Fatalf("unexpected selected video track: %+v", v)
	}
	if a == nil || a.number != 4 || a.mp4Codec != "mp4a" || a.sampleRate != 48000 || a.channels != 2 {
		t.Fatalf("unexpected selected audio track: %+v", a)
	}

	initMP4, err := buildMKVInitMP4(v, a)
	if err != nil {
		t.Fatalf("buildMKVInitMP4: %v", err)
	}
	if !bytes.Contains(initMP4, []byte("hvc1")) || !bytes.Contains(initMP4, []byte("hvcC")) || !bytes.Contains(initMP4, []byte("colr")) {
		t.Fatal("init.mp4 missing hvc1/hvcC/colr")
	}
	if !bytes.Contains(initMP4, []byte("mp4a")) || !bytes.Contains(initMP4, []byte("esds")) {
		t.Fatal("init.mp4 missing mp4a/esds")
	}
}

func generateFFmpegMKV(t *testing.T, dir, name, videoCodec, audioCodec string) string {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	outPath := filepath.Join(dir, name)
	args := []string{
		"-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
	}
	switch videoCodec {
	case "hevc":
		args = append(args,
			"-c:v", "libx265", "-preset", "ultrafast",
			"-x265-params", "log-level=error:keyint=50:min-keyint=50:bframes=2",
		)
	case "h264":
		args = append(args,
			"-c:v", "libx264", "-preset", "ultrafast",
			"-g", "50", "-keyint_min", "50", "-bf", "2",
		)
	default:
		t.Fatalf("unsupported codec %s", videoCodec)
	}
	args = append(args, "-pix_fmt", "yuv420p")
	switch audioCodec {
	case "aac":
		args = append(args, "-c:a", "aac", "-b:a", "64k", "-ac", "2")
	case "eac3":
		args = append(args, "-c:a", "eac3", "-b:a", "384k", "-ac", "6")
	default:
		t.Fatalf("unsupported audio codec %s", audioCodec)
	}
	args = append(args, "-ar", "48000", "-f", "matroska", outPath)
	cmd := exec.Command(ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %s mkv failed: %v\n%s", videoCodec, err, string(out))
	}
	return outPath
}

func serveMKVFile(t *testing.T, mkvPath string) *httptest.Server {
	t.Helper()
	data, err := os.ReadFile(mkvPath)
	if err != nil {
		t.Fatal(err)
	}
	modTime := time.Now().UTC().Truncate(time.Second)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, r, "", modTime, bytes.NewReader(data))
	}))
}

func getText(t *testing.T, u string) string {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d: %s", u, resp.StatusCode, b)
	}
	return string(b)
}

// fetchMKVPlaylists follows the master playlist at masterURL to its one
// variant, and returns the master and the variant's init and segment URLs.
func fetchMKVPlaylists(t *testing.T, masterURL string) (master, initURL string, segURLs []string) {
	t.Helper()
	master = getText(t, masterURL)
	lines := strings.Split(strings.TrimSpace(master), "\n")
	if !strings.Contains(master, "#EXT-X-STREAM-INF:") || !strings.Contains(master, `CODECS="`) {
		t.Fatalf("MKV master playlist has no variant with CODECS:\n%s", master)
	}
	base, _ := url.Parse(masterURL)
	mediaURL := base.ResolveReference(&url.URL{Path: strings.TrimSpace(lines[len(lines)-1])})
	pl := getText(t, mediaURL.String())
	if !strings.Contains(pl, "#EXT-X-VERSION:7") || !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:VOD") || !strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatalf("unexpected virtual MKV playlist:\n%s", pl)
	}
	for _, line := range strings.Split(pl, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=") {
			initURL = mediaURL.ResolveReference(&url.URL{Path: strings.Trim(strings.TrimPrefix(line, "#EXT-X-MAP:URI="), `"`)}).String()
		} else if line != "" && !strings.HasPrefix(line, "#") {
			segURLs = append(segURLs, mediaURL.ResolveReference(&url.URL{Path: line}).String())
		}
	}
	if initURL == "" || len(segURLs) == 0 {
		t.Fatalf("failed to extract initURL=%q segURLs=%v from playlist:\n%s", initURL, segURLs, pl)
	}
	return master, initURL, segURLs
}

func verifyRemuxedMKVWithFFprobe(t *testing.T, dir, proxyM3U8, wantCodec, wantAudio string) {
	t.Helper()
	_, initURL, segURLs := fetchMKVPlaylists(t, proxyM3U8)

	var combined bytes.Buffer
	fetchInto := func(u string) {
		r, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(r.Body)
			t.Fatalf("GET %s: HTTP %d: %s", u, r.StatusCode, string(body))
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read %s: %v", u, err)
		}
		combined.Write(b)
	}
	fetchInto(initURL)
	for _, su := range segURLs {
		fetchInto(su)
	}

	outMP4 := filepath.Join(dir, "remuxed_"+wantCodec+".mp4")
	if err := os.WriteFile(outMP4, combined.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}

	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Log("ffprobe not found, skipping ffprobe validation")
		return
	}
	out, err := exec.Command(ffprobePath,
		"-v", "error",
		"-print_format", "json",
		"-show_streams",
		outMP4,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed: %v\n%s", err, string(out))
	}
	var parsed struct {
		Streams []struct {
			CodecType  string `json:"codec_type"`
			CodecName  string `json:"codec_name"`
			Width      int    `json:"width"`
			Height     int    `json:"height"`
			SampleRate string `json:"sample_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("ffprobe json: %v\n%s", err, string(out))
	}
	var gotVideo, gotAudio bool
	for _, s := range parsed.Streams {
		if s.CodecType == "video" && s.CodecName == wantCodec && s.Width == 320 && s.Height == 180 {
			gotVideo = true
		}
		if s.CodecType == "audio" && s.CodecName == wantAudio && s.SampleRate == "48000" {
			gotAudio = true
		}
	}
	if !gotVideo || !gotAudio {
		t.Fatalf("ffprobe did not find expected %s+%s streams: %+v", wantCodec, wantAudio, parsed.Streams)
	}
}

func TestMKVRemuxHEVCAndH264WithAVFoundationAndSeek(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	dir := t.TempDir()

	cases := []struct {
		name      string
		codec     string
		audio     string
		urlPath   string
		useClient bool
	}{
		// Mirror Baidu/Quark netdisk URL (no .mkv extension, custom Client set by TVBox).
		{name: "hevc_bframes_netdisk", codec: "hevc", audio: "aac", urlPath: "/chunk?id=4k_hevc", useClient: true},
		// Direct .mkv URL without custom Client (exercises live_darwin.go .mkv routing).
		{name: "h264_bframes_direct", codec: "h264", audio: "aac", urlPath: "/movie.mkv", useClient: false},
		// 5.1 E-AC-3, its dec3 read from the first frame.
		{name: "hevc_eac3_51", codec: "hevc", audio: "eac3", urlPath: "/movie.mkv", useClient: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mkvPath := generateFFmpegMKV(t, dir, tc.name+".mkv", tc.codec, tc.audio)
			srv := serveMKVFile(t, mkvPath)
			defer srv.Close()

			streamURL := srv.URL + tc.urlPath
			opts := StreamOptions{}
			if tc.useClient {
				opts.Client = srv.Client()
			}

			// 1. Verify proxy detection, virtual HLSv7 playlist, and ffprobe validation of remuxed fMP4.
			pu, release, err := localProxy.registerOptions(context.Background(), streamURL, opts, true)
			if err != nil {
				t.Fatalf("registerOptions: %v", err)
			}
			defer release()
			if !strings.HasSuffix(pu, ".m3u8") {
				t.Fatalf("expected MKV proxy URL to end with .m3u8, got %s", pu)
			}
			verifyRemuxedMKVWithFFprobe(t, dir, pu, tc.codec, tc.audio)

			// 2. On macOS, prove AVFoundation natively decodes the remuxed MKV and supports Seek.
			if runtime.GOOS != "darwin" {
				t.Skip("AVFoundation test only runs on darwin")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			live, err := OpenNativeWithOptions(ctx, streamURL, opts, true)
			if err != nil {
				t.Fatalf("OpenNativeWithOptions: %v", err)
			}
			defer live.Close()

			w, h, err := live.WaitReady()
			if err != nil {
				t.Fatalf("AVFoundation WaitReady failed for %s MKV: %v", tc.codec, err)
			}
			if w != 320 || h != 180 {
				t.Fatalf("AVFoundation reported %dx%d, want 320x180", w, h)
			}
			if dur := live.Duration(); dur < 7*time.Second {
				t.Fatalf("AVFoundation Duration = %v, want >= 7s", dur)
			}

			// Exercise seeking to 4s (into a later Cluster/segment).
			live.Seek(4 * time.Second)
			seekDeadline := time.Now().Add(10 * time.Second)
			for live.Seeking() && time.Now().Before(seekDeadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if live.Seeking() {
				t.Fatalf("AVFoundation Seek timed out for %s MKV", tc.codec)
			}
			pos := live.Position()
			if pos < 3*time.Second || pos > 6*time.Second {
				t.Fatalf("AVFoundation Position after Seek(4s) = %v, want ~4s", pos)
			}
			t.Logf("AVFoundation natively decoded %s MKV (%dx%d, dur=%v) and seeked to %v", tc.codec, w, h, live.Duration(), pos)
		})
	}
}

func TestMKVRemoteRangeCuesAndSegments(t *testing.T) {
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "large.mkv")
	// Generate a >300 KiB HEVC+AAC MKV so Cues at EOF and later Clusters lie
	// strictly beyond vodHeadCacheSize (256 KiB), exercising HTTP Range fetching.
	cmd := exec.Command(ffmpegPath,
		"-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=error:keyint=50:min-keyint=50:bframes=2:bitrate=400",
		"-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "96k", "-ac", "2", "-ar", "48000",
		"-f", "matroska",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg large mkv failed: %v\n%s", err, string(out))
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= vodHeadCacheSize {
		t.Fatalf("expected MKV > %d bytes to test remote Cues/Range, got %d bytes", vodHeadCacheSize, len(data))
	}

	var rangeReqs atomic.Int64
	modTime := time.Now().UTC().Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" && !strings.HasPrefix(rng, "bytes=0-") {
			rangeReqs.Add(1)
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, r, "", modTime, bytes.NewReader(data))
	}))
	defer srv.Close()

	pu, release, err := localProxy.registerOptions(context.Background(), srv.URL+"/chunk?file=large", StreamOptions{Client: srv.Client()}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	defer release()
	if rangeReqs.Load() == 0 {
		t.Fatal("expected HTTP Range request to fetch remote Cues beyond head buffer")
	}

	// Fetch playlist and last segment (beyond head) to verify Range cluster remuxing.
	_, _, segURLs := fetchMKVPlaylists(t, pu)
	if len(segURLs) < 2 {
		t.Fatalf("expected >= 2 HLS segments for 10s MKV, got %d", len(segURLs))
	}

	beforeSeg := rangeReqs.Load()
	segBytes := getText(t, segURLs[len(segURLs)-1])
	if len(segBytes) == 0 {
		t.Fatal("last segment is empty")
	}
	if rangeReqs.Load() <= beforeSeg {
		t.Fatal("expected HTTP Range request for tail MKV segment")
	}

	// Seeking back to it replays the segment from the cache, not the netdisk.
	beforeAgain := rangeReqs.Load()
	if again := getText(t, segURLs[len(segURLs)-1]); again != segBytes {
		t.Fatal("cached segment differs from the first remux")
	}
	if n := rangeReqs.Load() - beforeAgain; n != 0 {
		t.Fatalf("replaying a recent segment made %d upstream Range requests, want 0", n)
	}
	t.Logf("MKV size=%d bytes, segments=%d, remote Range requests=%d", len(data), len(segURLs), rangeReqs.Load())
}

// boxPayload is the payload of the first typ box in b.
func boxPayload(t *testing.T, b []byte, typ string) []byte {
	t.Helper()
	i := bytes.Index(b, []byte(typ))
	if i < 4 {
		t.Fatalf("no %s box", typ)
	}
	return b[i+4 : i-4+int(binary.BigEndian.Uint32(b[i-4:]))]
}

func testMKVTrack(number, trackType byte, codecID string, codecPrivate []byte, more ...[]byte) []byte {
	kids := [][]byte{
		encodeTestEBML(ebmlIDTrackNumber, []byte{number}),
		encodeTestEBML(ebmlIDTrackType, []byte{trackType}),
		encodeTestEBML(ebmlIDCodecID, []byte(codecID)),
	}
	if codecPrivate != nil {
		kids = append(kids, encodeTestEBML(ebmlIDCodecPrivate, codecPrivate))
	}
	return encodeTestEBML(ebmlIDTrackEntry, bytes.Join(append(kids, more...), nil))
}

func testMKVVideo(more ...[]byte) []byte {
	return encodeTestEBML(ebmlIDVideo, bytes.Join(append([][]byte{
		encodeTestEBML(ebmlIDPixelWidth, []byte{0x0F, 0x00}),
		encodeTestEBML(ebmlIDPixelHeight, []byte{0x08, 0x70}),
	}, more...), nil))
}

// testHVCC is an hvcC of Main 10, level 5.1, as its codec string tells.
func testHVCC() []byte {
	c := make([]byte, 23)
	c[0], c[1], c[6], c[12] = 1, 0x02, 0x90, 153
	binary.BigEndian.PutUint32(c[2:], 0x20000000)
	return c
}

func TestMKVHDRAndDolbyVisionMetadata(t *testing.T) {
	t.Parallel()
	f32 := func(v float64) []byte { return binary.BigEndian.AppendUint32(nil, math.Float32bits(float32(v))) }
	var md [][]byte
	for i, v := range []float64{0.708, 0.292, 0.170, 0.797, 0.131, 0.046, 0.3127, 0.3290, 1000, 0.005} {
		md = append(md, encodeTestEBML(ebmlIDPrimaryRChromaX+uint32(i), f32(v)))
	}
	// Only the transfer is given: primaries and matrix are unspecified.
	colour := encodeTestEBML(ebmlIDColour, bytes.Join([][]byte{
		encodeTestEBML(ebmlIDTransferChar, []byte{16}),
		encodeTestEBML(ebmlIDMaxCLL, []byte{0x03, 0xE8}),
		encodeTestEBML(ebmlIDMaxFALL, []byte{0x01, 0x90}),
		encodeTestEBML(ebmlIDMasteringMetadata, bytes.Join(md, nil)),
	}, nil))

	cases := []struct {
		name            string
		box             string
		profile, compat byte
		entry, codecs   string
		supplemental    string
		keepsDV         bool
	}{
		{"profile 5", "dvcC", 5, 0, "dvh1", `CODECS="dvh1.05.06"`, "", true},
		{"profile 8.1", "dvvC", 8, 1, "hvc1", `CODECS="hvc1.2.4.L153.90"`, `SUPPLEMENTAL-CODECS="dvh1.08.06/db1p"`, true},
		{"profile 7 plays its HDR10 base layer", "dvcC", 7, 6, "hvc1", `CODECS="hvc1.2.4.L153.90"`, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := make([]byte, 24)
			rec[0], rec[2], rec[3], rec[4] = 1, tc.profile<<1, 6<<3|0x05, tc.compat<<4
			mapping := encodeTestEBML(ebmlIDBlockAdditionMapping, bytes.Join([][]byte{
				encodeTestEBML(ebmlIDBlockAddIDType, []byte(tc.box)),
				encodeTestEBML(ebmlIDBlockAddIDExtraData, rec),
			}, nil))
			v, _, err := selectMKVTracks(parseMKVTracks(testMKVTrack(1, 1, "V_MPEGH/ISO/HEVC", testHVCC(), testMKVVideo(colour), mapping)))
			if err != nil {
				t.Fatal(err)
			}
			init, err := buildMKVInitMP4(v, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(init, []byte(tc.entry)) || (tc.entry == "dvh1") == bytes.Contains(init, []byte("hvc1")) {
				t.Fatalf("sample entry is not %s", tc.entry)
			}
			if got := bytes.Contains(init, []byte(tc.box)); got != tc.keepsDV {
				t.Fatalf("%s box present = %v, want %v", tc.box, got, tc.keepsDV)
			}
			if tc.keepsDV && !bytes.Equal(boxPayload(t, init, tc.box), rec) {
				t.Fatalf("%s box = %x, want %x", tc.box, boxPayload(t, init, tc.box), rec)
			}
			if got, want := boxPayload(t, init, "colr"), []byte("nclx\x00\x02\x00\x10\x00\x02\x00"); !bytes.Equal(got, want) {
				t.Fatalf("colr = %x, want %x", got, want)
			}
			var mdcv struct {
				G, B, R, WP [2]uint16
				Max, Min    uint32
			}
			if err := binary.Read(bytes.NewReader(boxPayload(t, init, "mdcv")), binary.BigEndian, &mdcv); err != nil {
				t.Fatal(err)
			}
			if mdcv.G != [2]uint16{8500, 39850} || mdcv.B != [2]uint16{6550, 2300} || mdcv.R != [2]uint16{35400, 14600} ||
				mdcv.WP != [2]uint16{15635, 16450} || mdcv.Max != 10_000_000 || mdcv.Min != 50 {
				t.Fatalf("mdcv = %+v", mdcv)
			}
			if got := boxPayload(t, init, "clli"); !bytes.Equal(got, []byte{0x03, 0xE8, 0x01, 0x90}) {
				t.Fatalf("clli = %x, want MaxCLL 1000, MaxFALL 400", got)
			}

			master := (&mkvPlan{video: v, segments: []mkvSegment{{end: 2 << 20, duration: 4}}}).masterPlaylist()
			if !strings.Contains(master, tc.codecs) || !strings.Contains(master, "VIDEO-RANGE=PQ") || !strings.Contains(master, "RESOLUTION=3840x2160") {
				t.Fatalf("master playlist:\n%s", master)
			}
			if tc.supplemental != "" != strings.Contains(master, "SUPPLEMENTAL-CODECS") || !strings.Contains(master, tc.supplemental) {
				t.Fatalf("master playlist, want %q:\n%s", tc.supplemental, master)
			}
		})
	}
}

func TestMKVNeedsExternalPlayerButPassesThroughToOne(t *testing.T) {
	t.Parallel()
	hevc := testMKVTrack(1, 1, "V_MPEGH/ISO/HEVC", testHVCC(), testMKVVideo())
	trueHD := testMKVTrack(2, 2, "A_TRUEHD", nil)
	for _, tc := range []struct {
		name   string
		tracks []byte
		why    string
	}{
		{"TrueHD only", append(append([]byte(nil), hevc...), trueHD...), "A_TRUEHD"},
		{"10-bit H.264", append(testMKVTrack(1, 1, "V_MPEG4/ISO/AVC", []byte{1, 110, 0, 30, 0xFF, 0xE1, 0}, testMKVVideo()),
			testMKVTrack(2, 2, "A_AAC", []byte{0x11, 0x90})...), "10-bit"},
	} {
		_, _, err := selectMKVTracks(parseMKVTracks(tc.tracks))
		if !errors.Is(err, ErrNeedsExternalPlayer) || !strings.Contains(err.Error(), tc.why) {
			t.Fatalf("%s: err = %v, want ErrNeedsExternalPlayer naming %s", tc.name, err, tc.why)
		}
	}

	file := append(encodeTestEBML(ebmlIDHeader, encodeTestEBML(0x4282, []byte("matroska"))),
		encodeTestEBML(ebmlIDSegment, encodeTestEBML(ebmlIDTracks, append(append([]byte(nil), hevc...), trueHD...)))...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer srv.Close()

	// The built-in player is told why it cannot play the file...
	if _, rel, err := localProxy.register(context.Background(), srv.URL+"/movie.mkv", nil, true); !errors.Is(err, ErrNeedsExternalPlayer) {
		if rel != nil {
			rel()
		}
		t.Fatalf("register: err = %v, want ErrNeedsExternalPlayer", err)
	}
	// ...and an external player gets the file as it is.
	pu, release, err := ExposeProxy(context.Background(), srv.URL+"/movie.mkv", StreamOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := getText(t, pu); got != string(file) {
		t.Fatalf("external player got %d bytes, not the file's %d", len(got), len(file))
	}
}

func TestMKVSelectKeepsDolbyAudioOverLaterAAC(t *testing.T) {
	t.Parallel()
	_, a, err := selectMKVTracks(parseMKVTracks(bytes.Join([][]byte{
		testMKVTrack(1, 1, "V_MPEGH/ISO/HEVC", testHVCC(), testMKVVideo()),
		testMKVTrack(2, 2, "A_EAC3", nil),
		testMKVTrack(3, 2, "A_AAC", []byte{0x11, 0x90}),
	}, nil)))
	if err != nil || a == nil || a.mp4Codec != "ec-3" {
		t.Fatalf("selected audio %+v, err %v; want the first track, E-AC-3", a, err)
	}
}

// The dac3/dec3 built from a stream's first frame match what FFmpeg's MP4
// muxer writes for the same stream.
func TestMKVDolbyAudioConfigMatchesFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	dir := t.TempDir()
	for _, tc := range []struct{ codec, box, channels string }{
		{"ac3", "dac3", "2"},
		{"eac3", "dec3", "6"},
	} {
		raw, mp4 := filepath.Join(dir, "a."+tc.codec), filepath.Join(dir, tc.codec+".mp4")
		for _, args := range [][]string{
			{"-y", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1", "-ac", tc.channels, "-c:a", tc.codec, "-f", tc.codec, raw},
			{"-y", "-i", raw, "-c", "copy", mp4},
		} {
			if out, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
			}
		}
		stream, _ := os.ReadFile(raw)
		muxed, _ := os.ReadFile(mp4)
		frame := stream
		if h, ok := parseAC3Syncframe(stream); ok && h.eac3 {
			frame = stream[:h.size]
		}
		a := &mkvTrack{}
		configureDolbyAudio(a, frame)
		want := append([]byte(tc.box), boxPayload(t, muxed, tc.box)...)
		if got := a.audioConfig; len(got) < 4 || !bytes.Equal(got[4:], want) {
			t.Fatalf("%s: %s = %x, FFmpeg wrote %x", tc.codec, tc.box, got, want)
		}
		if a.sampleRate != 48000 || a.frameSamples != 1536 {
			t.Fatalf("%s: sample rate %d, %d samples a frame", tc.codec, a.sampleRate, a.frameSamples)
		}
	}
}

// Each segment's video ends where the next one's starts, open GOPs included:
// their leading B-frames come before the keyframe a cue names.
func TestMKVSegmentsTimelineIsContinuous(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	mkv := filepath.Join(t.TempDir(), "open-gop.mkv")
	if out, err := exec.Command(ffmpegPath, "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=14",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=error:keyint=27:min-keyint=27:bframes=3:b-adapt=0:open-gop=1:scenecut=0",
		"-pix_fmt", "yuv420p", "-an", "-f", "matroska", mkv,
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	srv := serveMKVFile(t, mkv)
	defer srv.Close()
	pu, release, err := localProxy.register(context.Background(), srv.URL+"/open-gop.mkv", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, _, segURLs := fetchMKVPlaylists(t, pu)
	if len(segURLs) < 2 {
		t.Fatalf("want >= 2 segments, got %d", len(segURLs))
	}
	var prevEnd uint64
	for i, u := range segURLs {
		frag := []byte(getText(t, u))
		start := binary.BigEndian.Uint64(boxPayload(t, frag, "tfdt")[4:])
		trun := boxPayload(t, frag, "trun")
		end := start
		for j := range binary.BigEndian.Uint32(trun[4:]) {
			end += uint64(binary.BigEndian.Uint32(trun[12+16*j:]))
		}
		if i > 0 && start != prevEnd {
			t.Fatalf("segment %d starts at %d, segment %d ended at %d", i, start, i-1, prevEnd)
		}
		prevEnd = end
	}
}
