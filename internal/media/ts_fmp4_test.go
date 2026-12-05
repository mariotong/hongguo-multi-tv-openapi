package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildSyntheticHEVCSPS constructs a minimal valid HEVC SPS NALU (Main profile,
// 4:2:0, 8-bit, 1280x720) with an emulation prevention byte to exercise RBSP
// unescaping and Exp-Golomb parsing.
func buildSyntheticHEVCSPS() []byte {
	var bits []byte
	writeBits := func(val uint64, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>i)&1))
		}
	}
	writeUE := func(v uint64) {
		code := v + 1
		n := 0
		for tmp := code; tmp > 1; tmp >>= 1 {
			n++
		}
		for range n {
			bits = append(bits, 0)
		}
		writeBits(code, n+1)
	}

	writeBits(0, 4) // sps_video_parameter_set_id
	writeBits(0, 3) // sps_max_sub_layers_minus1
	writeBits(1, 1) // sps_temporal_id_nesting_flag

	// profile_tier_level
	writeBits(0, 2)           // general_profile_space
	writeBits(0, 1)           // general_tier_flag
	writeBits(1, 5)           // general_profile_idc = Main (1)
	writeBits(0x60000000, 32) // general_profile_compatibility_flags
	writeBits(0xB00000000000, 48)
	writeBits(93, 8) // general_level_idc = 3.1 (93)

	writeUE(0)    // sps_seq_parameter_set_id
	writeUE(1)    // chroma_format_idc = 1 (4:2:0)
	writeUE(1280) // pic_width_in_luma_samples
	writeUE(736)  // pic_height_in_luma_samples (cropped to 720)
	writeBits(1, 1)
	writeUE(0) // conf_win_left_offset
	writeUE(0) // conf_win_right_offset
	writeUE(0) // conf_win_top_offset
	writeUE(8) // conf_win_bottom_offset (8 * 2 = 16 -> 736-16 = 720)
	writeUE(0) // bit_depth_luma_minus8
	writeUE(0) // bit_depth_chroma_minus8
	writeBits(1, 1)

	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	rbsp := make([]byte, len(bits)/8)
	for i, b := range bits {
		rbsp[i/8] |= b << (7 - (i % 8))
	}
	// Insert emulation prevention byte 0x03 after 0x00 0x00.
	escaped := make([]byte, 0, len(rbsp)+4)
	zeros := 0
	for _, b := range rbsp {
		if zeros == 2 && b <= 3 {
			escaped = append(escaped, 0x03)
			zeros = 0
		}
		escaped = append(escaped, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	// 2-byte HEVC NAL header for SPS (type 33): (33 << 1) = 0x42, 0x01
	return append([]byte{0x42, 0x01}, escaped...)
}

func buildMinimalTSPacket(pid uint16, pusi bool, payload []byte) []byte {
	pkt := make([]byte, tsPacketSize)
	pkt[0] = 0x47
	pkt[1] = byte(pid>>8) & 0x1F
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid)
	if len(payload) >= 184 {
		pkt[3] = 0x10 // payload only
		copy(pkt[4:], payload[:184])
	} else {
		// Adaptation field padding so payload sits cleanly at the end.
		afBytes := 184 - len(payload)
		pkt[3] = 0x30 // adaptation + payload
		pkt[4] = byte(afBytes - 1)
		if afBytes > 1 {
			pkt[5] = 0x00
			for i := 6; i < 4+afBytes; i++ {
				pkt[i] = 0xFF
			}
		}
		copy(pkt[4+afBytes:], payload)
	}
	return pkt
}

func encodeTS33Bit(prefix byte, ts int64) [5]byte {
	var b [5]byte
	b[0] = prefix | byte((ts>>29)&0x0E) | 0x01
	b[1] = byte(ts >> 22)
	b[2] = byte((ts>>14)&0xFE) | 0x01
	b[3] = byte(ts >> 7)
	b[4] = byte((ts<<1)&0xFE) | 0x01
	return b
}

func buildSyntheticPES(streamID byte, pts, dts int64, payload []byte) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x00, 0x00, 0x01, streamID})
	out.Write([]byte{0x00, 0x00}) // PES_packet_length = 0 (unbounded)
	out.WriteByte(0x80)
	if pts != dts {
		out.WriteByte(0xC0) // PTS + DTS
		out.WriteByte(10)
		p := encodeTS33Bit(0x30, pts)
		d := encodeTS33Bit(0x10, dts)
		out.Write(p[:])
		out.Write(d[:])
	} else {
		out.WriteByte(0x80) // PTS only
		out.WriteByte(5)
		p := encodeTS33Bit(0x20, pts)
		out.Write(p[:])
	}
	out.Write(payload)
	return out.Bytes()
}

func buildSyntheticADTSFrame(rawPayload []byte) []byte {
	frameLen := 7 + len(rawPayload)
	hdr := [7]byte{
		0xFF, 0xF1, // syncword + MPEG-4 + Layer 0 + no CRC
		(1 << 6) | (3 << 2) | 0,              // AAC-LC (profile=1), 48kHz (freqIdx=3), chan high bit=0
		(2 << 6) | byte((frameLen>>11)&0x03), // stereo (chan=2) + frameLen[12:11]
		byte((frameLen >> 3) & 0xFF),
		byte(((frameLen & 0x07) << 5) | 0x1F),
		0xFC,
	}
	return append(hdr[:], rawPayload...)
}

func buildSyntheticTS(videoStreamType byte) []byte {
	var ts bytes.Buffer

	// PAT: program 1 -> PMT PID 0x1000
	pat := []byte{
		0x00,       // pointer_field
		0x00,       // table_id = PAT
		0xB0, 0x0D, // section_length = 13
		0x00, 0x01, // transport_stream_id
		0xC1, 0x00, 0x00,
		0x00, 0x01, // program 1
		0xF0, 0x00, // PMT PID 0x1000
		0, 0, 0, 0, // dummy CRC
	}
	ts.Write(buildMinimalTSPacket(tsPIDPAT, true, pat))

	// PMT: video PID 0x0100, AAC audio PID 0x0101
	pmt := []byte{
		0x00,       // pointer_field
		0x02,       // table_id = PMT
		0xB0, 0x17, // section_length = 23
		0x00, 0x01, // program_number
		0xC1, 0x00, 0x00,
		0xE1, 0x00, // PCR PID 0x0100
		0xF0, 0x00, // program_info_length = 0
		videoStreamType, 0xE1, 0x00, 0xF0, 0x00, // video PID 0x0100
		tsStreamAAC, 0xE1, 0x01, 0xF0, 0x00, // audio PID 0x0101
		0, 0, 0, 0, // dummy CRC
	}
	ts.Write(buildMinimalTSPacket(tsPIDPMT, true, pmt))

	writePESPackets := func(pid uint16, pes []byte) {
		first := true
		for len(pes) > 0 {
			n := len(pes)
			if n > 184 {
				n = 184
			}
			ts.Write(buildMinimalTSPacket(pid, first, pes[:n]))
			pes = pes[n:]
			first = false
		}
	}

	// Video frame 0: IDR with VPS + SPS + PPS + IDR slice, DTS=90000, PTS=93600 (B-frame reorder offset)
	vps := []byte{0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF}
	sps := buildSyntheticHEVCSPS()
	pps := []byte{0x44, 0x01, 0xC1, 0x73, 0xD1, 0x89}
	idr := []byte{0x26, 0x01, 0xAF, 0x01, 0x02, 0x03, 0x04} // NAL type 19 (IDR_W_RADL)
	var au0 bytes.Buffer
	for _, nalu := range [][]byte{vps, sps, pps, idr} {
		au0.Write(annexBStartCode)
		au0.Write(nalu)
	}
	writePESPackets(tsPIDVideo, buildSyntheticPES(0xE0, 93600, 90000, au0.Bytes()))

	// Video frame 1: non-IDR TRAIL_R (type 1), DTS=93600, PTS=97200
	trail := []byte{0x02, 0x01, 0xDE, 0xAD, 0xBE, 0xEF}
	var au1 bytes.Buffer
	au1.Write(annexBStartCode)
	au1.Write(trail)
	writePESPackets(tsPIDVideo, buildSyntheticPES(0xE0, 97200, 93600, au1.Bytes()))

	// Audio PES: 2 ADTS frames
	var audioPay bytes.Buffer
	audioPay.Write(buildSyntheticADTSFrame([]byte{0x21, 0x10, 0x04, 0x60}))
	audioPay.Write(buildSyntheticADTSFrame([]byte{0x21, 0x10, 0x04, 0x61}))
	writePESPackets(tsPIDAudio, buildSyntheticPES(0xC0, 90000, 90000, audioPay.Bytes()))

	return ts.Bytes()
}

func TestParseHEVCSPSAndBuildHVCC(t *testing.T) {
	t.Parallel()
	sps := buildSyntheticHEVCSPS()
	info, err := parseHEVCSPS(sps)
	if err != nil {
		t.Fatalf("parseHEVCSPS: %v", err)
	}
	if info.profileIDC != 1 || info.levelIDC != 93 || info.chromaFormatIDC != 1 {
		t.Fatalf("unexpected profile/level/chroma: %+v", info)
	}
	if info.width != 1280 || info.height != 720 {
		t.Fatalf("expected 1280x720, got %dx%d", info.width, info.height)
	}
	if info.bitDepthLumaMinus8 != 0 || info.bitDepthChromaM8 != 0 {
		t.Fatalf("unexpected bit depth: %+v", info)
	}
}

func TestProbeAndRemuxSyntheticHEVCTS(t *testing.T) {
	t.Parallel()
	// H.264 TS must NOT trigger HEVC remux.
	h264TS := buildSyntheticTS(tsStreamAVC)
	plan, hasHEVC, err := probeTSHasHEVC(h264TS)
	if err != nil || hasHEVC || plan != nil {
		t.Fatalf("expected H.264 TS to return hasHEVC=false, got plan=%v hasHEVC=%v err=%v", plan, hasHEVC, err)
	}

	// HEVC TS must be detected and remuxed cleanly.
	hevcTS := buildSyntheticTS(tsStreamHEVC)
	plan, hasHEVC, err = probeTSHasHEVC(hevcTS)
	if err != nil || !hasHEVC || plan == nil {
		t.Fatalf("probeTSHasHEVC failed: plan=%v hasHEVC=%v err=%v", plan, hasHEVC, err)
	}
	if plan.width != 1280 || plan.height != 720 || !plan.hasAudio || plan.sampleRate != 48000 || plan.channels != 2 {
		t.Fatalf("unexpected plan metadata: %+v", plan)
	}

	// Verify init.mp4 top-level boxes (ftyp + moov).
	initBoxes, err := parseBoxes(plan.initMP4, 0)
	if err != nil {
		t.Fatalf("parse init.mp4 boxes: %v", err)
	}
	if len(initBoxes) != 2 || initBoxes[0].typ != fourCC("ftyp") || initBoxes[1].typ != fourCC("moov") {
		t.Fatalf("unexpected init.mp4 boxes: %+v", initBoxes)
	}
	if !bytes.Contains(plan.initMP4, []byte("hvc1")) || !bytes.Contains(plan.initMP4, []byte("hvcC")) {
		t.Fatal("init.mp4 missing hvc1/hvcC")
	}
	if !bytes.Contains(plan.initMP4, []byte("mp4a")) || !bytes.Contains(plan.initMP4, []byte("esds")) {
		t.Fatal("init.mp4 missing mp4a/esds")
	}

	// Remux segment to moof+mdat.
	frag, err := remuxTSToFMP4(hevcTS, 1, plan)
	if err != nil {
		t.Fatalf("remuxTSToFMP4: %v", err)
	}
	fragBoxes, err := parseBoxes(frag, 0)
	if err != nil {
		t.Fatalf("parse fragment boxes: %v", err)
	}
	if len(fragBoxes) != 2 || fragBoxes[0].typ != fourCC("moof") || fragBoxes[1].typ != fourCC("mdat") {
		t.Fatalf("unexpected fragment boxes: %+v", fragBoxes)
	}
	// Verify mdat payload contains both HVCC length-prefixed video NALUs and both raw AAC frames.
	mdatPayload := frag[fragBoxes[1].payloadOffset():]
	if len(mdatPayload) != (4+7)+(4+6)+4+4 {
		t.Fatalf("unexpected mdat payload size: got %d, want %d", len(mdatPayload), (4+7)+(4+6)+4+4)
	}
	if gotLen := binary.BigEndian.Uint32(mdatPayload[0:4]); gotLen != 7 {
		t.Fatalf("first HVCC NALU length = %d, want 7", gotLen)
	}
}

// generateFFmpegHEVCHLS uses ffmpeg to generate a real multi-segment HEVC+AAC
// MPEG-TS HLS stream in dir. Returns the path to index.m3u8.
func generateFFmpegHEVCHLS(t *testing.T, dir string) string {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	m3u8Path := filepath.Join(dir, "index.m3u8")
	segPattern := filepath.Join(dir, "seg_%03d.ts")
	cmd := exec.Command(ffmpegPath,
		"-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error:keyint=25:min-keyint=25:bframes=2",
		"-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k", "-ac", "2", "-ar", "48000",
		"-f", "hls",
		"-hls_time", "2",
		"-hls_list_size", "0",
		"-hls_segment_filename", segPattern,
		m3u8Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg failed: %v\n%s", err, string(out))
	}
	return m3u8Path
}

func TestRemuxFFmpegHEVCToFMP4AndFFprobe(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	dir := t.TempDir()
	generateFFmpegHEVCHLS(t, dir)

	seg0, err := os.ReadFile(filepath.Join(dir, "seg_000.ts"))
	if err != nil {
		t.Fatal(err)
	}
	probeSlice := seg0
	if len(probeSlice) > tsProbeMaxBytes {
		probeSlice = probeSlice[:tsProbeMaxBytes]
	}
	plan, hasHEVC, err := probeTSHasHEVC(probeSlice)
	if err != nil || !hasHEVC || plan == nil {
		t.Fatalf("probeTSHasHEVC failed: plan=%v hasHEVC=%v err=%v", plan, hasHEVC, err)
	}
	if plan.width != 320 || plan.height != 180 {
		t.Fatalf("expected 320x180, got %dx%d", plan.width, plan.height)
	}
	if !plan.hasAudio || plan.sampleRate != 48000 || plan.channels != 2 {
		t.Fatalf("unexpected audio config: %+v", plan)
	}

	var combined bytes.Buffer
	combined.Write(plan.initMP4)
	matches, _ := filepath.Glob(filepath.Join(dir, "seg_*.ts"))
	if len(matches) == 0 {
		t.Fatal("no TS segments generated")
	}
	for i, segPath := range matches {
		tsBytes, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatal(err)
		}
		frag, err := remuxTSToFMP4(tsBytes, uint32(i+1), plan)
		if err != nil {
			t.Fatalf("remux segment %d: %v", i, err)
		}
		combined.Write(frag)
	}

	outMP4 := filepath.Join(dir, "remuxed.mp4")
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
	var gotHEVC, gotAAC bool
	for _, s := range parsed.Streams {
		if s.CodecType == "video" && s.CodecName == "hevc" && s.Width == 320 && s.Height == 180 {
			gotHEVC = true
		}
		if s.CodecType == "audio" && s.CodecName == "aac" && s.SampleRate == "48000" {
			gotAAC = true
		}
	}
	if !gotHEVC || !gotAAC {
		t.Fatalf("ffprobe did not find expected hevc+aac streams: %+v", parsed.Streams)
	}
}

func TestProxyRemuxHEVCHLSAndAVFoundationWaitReady(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("AVFoundation test only runs on darwin")
	}
	dir := t.TempDir()
	generateFFmpegHEVCHLS(t, dir)

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	// 1. Verify proxy rewrites playlist to fMP4 with #EXT-X-VERSION:7, #EXT-X-MAP, and seg.m4s.
	pu, release, err := localProxy.registerOptions(context.Background(), srv.URL+"/index.m3u8", StreamOptions{}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	defer release()

	resp, err := http.Get(pu)
	if err != nil {
		t.Fatalf("GET proxy playlist: %v", err)
	}
	plBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	pl := string(plBody)
	if !strings.Contains(pl, "#EXT-X-VERSION:7") {
		t.Fatalf("rewritten playlist missing #EXT-X-VERSION:7:\n%s", pl)
	}
	if !strings.Contains(pl, "#EXT-X-MAP:URI=") || !strings.Contains(pl, "/init.mp4") {
		t.Fatalf("rewritten playlist missing #EXT-X-MAP init.mp4:\n%s", pl)
	}
	if !strings.Contains(pl, "/seg.m4s?u=") {
		t.Fatalf("rewritten playlist missing seg.m4s segments:\n%s", pl)
	}

	// 2. Open directly via OpenNativeWithOptions + WaitReady() to prove AVFoundation
	// hardware-decodes the remuxed HEVC+AAC fMP4 HLS stream.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	live, err := OpenNativeWithOptions(ctx, srv.URL+"/index.m3u8", StreamOptions{}, true)
	if err != nil {
		t.Fatalf("OpenNativeWithOptions: %v", err)
	}
	defer live.Close()

	w, h, err := live.WaitReady()
	if err != nil {
		t.Fatalf("AVFoundation WaitReady failed: %v", err)
	}
	if w != 320 || h != 180 {
		t.Fatalf("AVFoundation reported %dx%d, want 320x180", w, h)
	}
	t.Logf("AVFoundation decoded remuxed HEVC-in-TS HLS natively: %dx%d", w, h)
}

// The colour description in an HEVC SPS's VUI reaches init.mp4 as colr.
func TestTSHEVCColourFromVUIReachesInit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
		colr []byte // nil: none
	}{
		{"HDR10", []string{"-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"},
			[]byte("nclx\x00\x09\x00\x10\x00\x09\x00")},
		{"full-range BT.709, scaling lists on", []string{"-pix_fmt", "yuv420p",
			"-x265-params", "log-level=error:colorprim=bt709:transfer=bt709:colormatrix=bt709:range=full:scaling-list=default"}, []byte("nclx\x00\x01\x00\x01\x00\x01\x80")},
		{"undescribed", []string{"-pix_fmt", "yuv420p"}, nil},
	} {
		out := filepath.Join(dir, "v.ts")
		args := append([]string{"-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=1", "-c:v", "libx265", "-preset", "ultrafast"}, tc.args...)
		if len(tc.args) < 3 {
			args = append(args, "-x265-params", "log-level=error")
		}
		if b, err := exec.Command(ffmpegPath, append(args, "-f", "mpegts", out)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg: %v\n%s", tc.name, err, b)
		}
		data, _ := os.ReadFile(out)
		plan, hasHEVC, err := probeTSHasHEVC(data[:min(len(data), tsProbeMaxBytes)])
		if err != nil || !hasHEVC {
			t.Fatalf("%s: probe: hevc=%v err=%v", tc.name, hasHEVC, err)
		}
		i := bytes.Index(plan.initMP4, []byte("colr"))
		if tc.colr == nil {
			if i >= 0 {
				t.Fatalf("%s: unexpected colr", tc.name)
			}
			continue
		}
		if i < 0 || !bytes.Equal(plan.initMP4[i+4:i+4+len(tc.colr)], tc.colr) {
			t.Fatalf("%s: colr = %q, want %q", tc.name, plan.initMP4[max(i, 0):max(i, 0)+15], tc.colr)
		}
	}
}

// HEVC that declares Level 6.2 (#52) declares 5.1 in the init Media
// Foundation reads, when its picture is no larger than 1080p; a larger one
// keeps what it declares.
func TestTSHEVCLevelDeclaredForPicture(t *testing.T) {
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		size string
		want byte
	}{
		{"1920x1080", 153},
		{"1080x1920", 153},
		{"2560x1440", 186},
	} {
		out := filepath.Join(dir, "v.ts")
		args := []string{"-y", "-f", "lavfi", "-i", "testsrc2=size=" + tc.size + ":rate=25:duration=0.2", "-c:v", "libx265", "-preset", "ultrafast",
			"-x265-params", "log-level=error:level-idc=6.2", "-f", "mpegts", out}
		if b, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg: %v\n%s", tc.size, err, b)
		}
		data, _ := os.ReadFile(out)
		plan, hasHEVC, err := probeTSHasHEVC(data[:min(len(data), tsProbeMaxBytes)])
		if err != nil || !hasHEVC {
			t.Fatalf("%s: probe: hevc=%v err=%v", tc.size, hasHEVC, err)
		}
		i := bytes.Index(plan.initMP4, []byte("hvcC"))
		if i < 4 {
			t.Fatalf("%s: no hvcC in init", tc.size)
		}
		cfg := plan.initMP4[i+4 : i-4+int(binary.BigEndian.Uint32(plan.initMP4[i-4:]))]
		levels := []byte{cfg[12]}
		for p, n := 23, int(cfg[22]); n > 0; n-- {
			typ, size := cfg[p]&0x3f, int(binary.BigEndian.Uint16(cfg[p+3:]))
			nal := cfg[p+5 : p+5+size]
			switch typ {
			case 32:
				levels = append(levels, removeEmulationPrevention(nal[2:])[4+11])
			case 33:
				info, err := parseHEVCSPS(nal)
				if err != nil {
					t.Fatal(err)
				}
				levels = append(levels, info.levelIDC)
			}
			p += 5 + size
		}
		if !bytes.Equal(levels, []byte{tc.want, tc.want, tc.want}) {
			t.Fatalf("%s: hvcC, VPS, SPS levels = %v, want %d", tc.size, levels, tc.want)
		}
	}
}
