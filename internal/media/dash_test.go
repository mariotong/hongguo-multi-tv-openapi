package media

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- Synthetic ISO-BMFF builders for deterministic DASH unit tests ---

func dashBox(typ string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ[:4])
	copy(out[8:], body)
	return out
}

func dashFullBox(typ string, ver byte, flags uint32, body []byte) []byte {
	hdr := []byte{ver, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return dashBox(typ, append(hdr, body...))
}

// makeSynthInit builds ftyp+moov for one fragmented track whose stsd holds
// the single sample entry given.
func makeSynthInit(trackID, defaultDur, timescale uint32, mediaTimeOffset int32, entry []byte) []byte {
	ftyp := dashBox("ftyp", []byte("iso5\x00\x00\x00\x01iso5dash"))

	// mvhd v0 (timescale=1000)
	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)
	mvhd := dashFullBox("mvhd", 0, 0, mvhdBody)

	trexBody := make([]byte, 20)
	binary.BigEndian.PutUint32(trexBody[0:4], trackID)
	binary.BigEndian.PutUint32(trexBody[4:8], 1)
	binary.BigEndian.PutUint32(trexBody[8:12], defaultDur)
	mvex := dashBox("mvex", dashFullBox("trex", 0, 0, trexBody))

	tkhdBody := make([]byte, 80)
	binary.BigEndian.PutUint32(tkhdBody[8:12], trackID)
	tkhd := dashFullBox("tkhd", 0, 3, tkhdBody)

	// edts/elst v0
	elstBody := make([]byte, 16)
	binary.BigEndian.PutUint32(elstBody[0:4], 1)
	binary.BigEndian.PutUint32(elstBody[4:8], 4000)
	binary.BigEndian.PutUint32(elstBody[8:12], uint32(mediaTimeOffset))
	binary.BigEndian.PutUint16(elstBody[12:14], 1)
	edts := dashBox("edts", dashFullBox("elst", 0, 0, elstBody))

	// mdhd v0
	mdhdBody := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhdBody[8:12], timescale)
	mdhd := dashFullBox("mdhd", 0, 0, mdhdBody)

	stsdBody := append([]byte{0, 0, 0, 1}, entry...)
	stbl := dashBox("stbl", dashFullBox("stsd", 0, 0, stsdBody))
	minf := dashBox("minf", stbl)
	mdia := dashBox("mdia", append(mdhd, minf...))
	trak := dashBox("trak", append(append(tkhd, edts...), mdia...))
	moov := dashBox("moov", append(append(mvhd, mvex...), trak...))
	return append(ftyp, moov...)
}

func makeSynthVideoInit(timescale uint32, mediaTimeOffset int32) []byte {
	// avcC (4-byte NAL len, 1 SPS, 1 PPS)
	sps := []byte{0x67, 0x64, 0x00, 0x1F, 0xAC}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB}
	var avcC bytes.Buffer
	avcC.Write([]byte{0x01, 0x64, 0x00, 0x1F, 0xFF, 0xE1})
	_ = binary.Write(&avcC, binary.BigEndian, uint16(len(sps)))
	avcC.Write(sps)
	avcC.WriteByte(0x01)
	_ = binary.Write(&avcC, binary.BigEndian, uint16(len(pps)))
	avcC.Write(pps)

	avc1Body := make([]byte, 78)
	binary.BigEndian.PutUint16(avc1Body[6:8], 1)
	binary.BigEndian.PutUint16(avc1Body[24:26], 1920)
	binary.BigEndian.PutUint16(avc1Body[26:28], 1080)
	avc1 := dashBox("avc1", append(avc1Body, dashBox("avcC", avcC.Bytes())...))
	return makeSynthInit(1, 512, timescale, mediaTimeOffset, avc1)
}

func makeSynthAudioInit(timescale uint32, mediaTimeOffset int32) []byte {
	return makeSynthInit(2, 1024, timescale, mediaTimeOffset, synthMP4AEntry("mp4a", timescale, nil))
}

// synthMP4AEntry builds an AAC-LC 48 kHz stereo sample entry of type typ
// ("mp4a", or "enca" when encrypted) whose children are esds then tail.
func synthMP4AEntry(typ string, timescale uint32, tail []byte) []byte {
	// esds with AudioSpecificConfig = 0x11 0x90 (AAC-LC, 48kHz freqIdx=3, stereo ch=2)
	decSpec := []byte{0x05, 0x02, 0x11, 0x90}
	decCfgBody := append(make([]byte, 13), decSpec...)
	decCfg := append([]byte{0x04, byte(len(decCfgBody))}, decCfgBody...)
	esBody := append([]byte{0x00, 0x02, 0x00}, decCfg...)
	esDescr := append([]byte{0x03, byte(len(esBody))}, esBody...)
	esds := dashFullBox("esds", 0, 0, esDescr)

	mp4aBody := make([]byte, 28)
	binary.BigEndian.PutUint16(mp4aBody[6:8], 1)
	binary.BigEndian.PutUint16(mp4aBody[16:18], 2)
	binary.BigEndian.PutUint16(mp4aBody[18:20], 16)
	binary.BigEndian.PutUint32(mp4aBody[24:28], timescale<<16)
	return dashBox(typ, append(append(mp4aBody, esds...), tail...))
}

// synthHVC1Entry builds a 1920x1080 HEVC Main L4 sample entry of type typ
// ("hvc1", or "encv" when encrypted) whose children are hvcC then tail.
func synthHVC1Entry(typ string, tail []byte) []byte {
	var hvcC bytes.Buffer
	hvcC.WriteByte(1)                                   // configurationVersion
	hvcC.WriteByte(0x01)                                // profile_space 0, tier Main, profile_idc 1
	hvcC.Write([]byte{0x60, 0, 0, 0})                   // profile compatibility flags 1 and 2
	hvcC.Write([]byte{0x90, 0, 0, 0, 0, 0})             // progressive_source + frame_only constraints
	hvcC.WriteByte(120)                                 // level_idc 4.0
	hvcC.Write([]byte{0xF0, 0, 0xFC, 0xFD, 0xF8, 0xF8}) // spatial seg, parallelism, chroma 4:2:0, 8-bit
	hvcC.Write([]byte{0, 0, 0x0F})                      // avgFrameRate, 4-byte NAL lengths
	nals := [][]byte{
		{0x40, 0x01, 0x0C, 0x01, 0xFF}, // VPS
		{0x42, 0x01, 0x01, 0x01, 0x60}, // SPS
		{0x44, 0x01, 0xC1, 0x72, 0xB4}, // PPS
	}
	hvcC.WriteByte(byte(len(nals)))
	for _, nal := range nals {
		hvcC.WriteByte(0x80 | nal[0]>>1) // array_completeness + NAL type
		_ = binary.Write(&hvcC, binary.BigEndian, uint16(1))
		_ = binary.Write(&hvcC, binary.BigEndian, uint16(len(nal)))
		hvcC.Write(nal)
	}
	body := make([]byte, 78)
	binary.BigEndian.PutUint16(body[6:8], 1)
	binary.BigEndian.PutUint16(body[24:26], 1920)
	binary.BigEndian.PutUint16(body[26:28], 1080)
	body = append(body, dashBox("hvcC", hvcC.Bytes())...)
	return dashBox(typ, append(body, tail...))
}

func makeSynthSIDX(ver byte, timescale uint32, ept uint64, firstOffset uint64, refs []struct {
	size uint32
	dur  uint32
}) []byte {
	var body bytes.Buffer
	_ = binary.Write(&body, binary.BigEndian, uint32(1)) // reference_ID
	_ = binary.Write(&body, binary.BigEndian, timescale)
	if ver == 0 {
		_ = binary.Write(&body, binary.BigEndian, uint32(ept))
		_ = binary.Write(&body, binary.BigEndian, uint32(firstOffset))
	} else {
		_ = binary.Write(&body, binary.BigEndian, ept)
		_ = binary.Write(&body, binary.BigEndian, firstOffset)
	}
	_ = binary.Write(&body, binary.BigEndian, uint16(0)) // reserved
	_ = binary.Write(&body, binary.BigEndian, uint16(len(refs)))
	for _, r := range refs {
		_ = binary.Write(&body, binary.BigEndian, r.size&0x7fffffff)
		_ = binary.Write(&body, binary.BigEndian, r.dur)
		_ = binary.Write(&body, binary.BigEndian, uint32(0x90000000)) // startsWithSAP=1, sapType=1
	}
	return dashFullBox("sidx", ver, 0, body.Bytes())
}

type synthSample struct {
	dur  uint32
	cto  int32
	data []byte
}

// makeSynthFragment builds moof+mdat; trafExtra boxes (e.g. senc) are appended
// to the traf after its trun.
func makeSynthFragment(trackID uint32, baseDecodeTime uint64, samples []synthSample, trafExtra ...[]byte) []byte {
	var mdatPayload bytes.Buffer
	for _, s := range samples {
		mdatPayload.Write(s.data)
	}

	// Build trun v1 with data_offset + sample_duration + sample_size + sample_composition_time_offset
	trunFlags := uint32(0x000001 | 0x000100 | 0x000200 | 0x000800)
	buildMoof := func(dataOffset int32) []byte {
		tfhdBody := make([]byte, 4)
		binary.BigEndian.PutUint32(tfhdBody, trackID)
		tfhd := dashFullBox("tfhd", 0, 0x020000, tfhdBody) // default-base-is-moof

		tfdtBody := make([]byte, 8)
		binary.BigEndian.PutUint64(tfdtBody, baseDecodeTime)
		tfdt := dashFullBox("tfdt", 1, 0, tfdtBody)

		var trunBody bytes.Buffer
		_ = binary.Write(&trunBody, binary.BigEndian, uint32(len(samples)))
		_ = binary.Write(&trunBody, binary.BigEndian, dataOffset)
		for _, s := range samples {
			_ = binary.Write(&trunBody, binary.BigEndian, s.dur)
			_ = binary.Write(&trunBody, binary.BigEndian, uint32(len(s.data)))
			_ = binary.Write(&trunBody, binary.BigEndian, s.cto)
		}
		trun := dashFullBox("trun", 1, trunFlags, trunBody.Bytes())
		trafBody := append(append(tfhd, tfdt...), trun...)
		for _, b := range trafExtra {
			trafBody = append(trafBody, b...)
		}
		return dashBox("moof", dashBox("traf", trafBody))
	}

	moofDummy := buildMoof(0)
	moof := buildMoof(int32(len(moofDummy) + 8)) // mdat header is 8 bytes
	mdat := dashBox("mdat", mdatPayload.Bytes())
	return append(moof, mdat...)
}

func makeAVCCSample(nal []byte) []byte {
	out := make([]byte, 4+len(nal))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(nal)))
	copy(out[4:], nal)
	return out
}

func buildSynthDASHFiles() (videoFile, audioFile []byte, vInitR, vIdxR, aInitR, aIdxR string) {
	// Video: timescale 16000, 2 segments of 1.0s each (2 frames each with negative CTO B-frame!)
	vInit := makeSynthVideoInit(16000, 0)
	vSeg0 := makeSynthFragment(1, 0, []synthSample{
		{dur: 8000, cto: 0, data: makeAVCCSample([]byte{0x65, 0x88, 0x01, 0x02, 0x03})},     // IDR
		{dur: 8000, cto: -4000, data: makeAVCCSample([]byte{0x41, 0x9A, 0x04, 0x05, 0x06})}, // B-frame with negative CTO
	})
	vSeg1 := makeSynthFragment(1, 16000, []synthSample{
		{dur: 8000, cto: 0, data: makeAVCCSample([]byte{0x65, 0x88, 0x11, 0x12, 0x13})},
		{dur: 8000, cto: 0, data: makeAVCCSample([]byte{0x41, 0x9A, 0x14, 0x15, 0x16})},
	})
	vSidx := makeSynthSIDX(0, 16000, 0, 0, []struct{ size, dur uint32 }{
		{size: uint32(len(vSeg0)), dur: 16000},
		{size: uint32(len(vSeg1)), dur: 16000},
	})
	vInitR = fmt.Sprintf("0-%d", len(vInit)-1)
	vIdxR = fmt.Sprintf("%d-%d", len(vInit), len(vInit)+len(vSidx)-1)
	videoFile = append(append(append(vInit, vSidx...), vSeg0...), vSeg1...)

	// Audio: timescale 48000, 1 single sidx segment covering 2.0s (4 frames at 0.0s, 0.5s, 1.0s, 1.5s)
	// Intentionally misaligned with video's 2x1.0s segments to test half-open boundary splitting!
	aInit := makeSynthAudioInit(48000, 0)
	aSeg0 := makeSynthFragment(2, 0, []synthSample{
		{dur: 24000, data: []byte{0xDE, 0x01, 0xAA, 0xBB}}, // t = 0.0s -> seg 0
		{dur: 24000, data: []byte{0xDE, 0x02, 0xAA, 0xBB}}, // t = 0.5s -> seg 0
		{dur: 24000, data: []byte{0xDE, 0x03, 0xAA, 0xBB}}, // t = 1.0s -> seg 1
		{dur: 24000, data: []byte{0xDE, 0x04, 0xAA, 0xBB}}, // t = 1.5s -> seg 1
	})
	aSidx := makeSynthSIDX(1, 48000, 0, 0, []struct{ size, dur uint32 }{
		{size: uint32(len(aSeg0)), dur: 96000},
	})
	aInitR = fmt.Sprintf("0-%d", len(aInit)-1)
	aIdxR = fmt.Sprintf("%d-%d", len(aInit), len(aInit)+len(aSidx)-1)
	audioFile = append(append(aInit, aSidx...), aSeg0...)
	return
}

func TestParseSIDXInitAndMPEGTSMux(t *testing.T) {
	t.Parallel()
	vFile, aFile, vInitR, vIdxR, aInitR, aIdxR := buildSynthDASHFiles()

	vi0, vi1, ok := ParseByteRange(vInitR)
	if !ok {
		t.Fatalf("ParseByteRange(%q) failed", vInitR)
	}
	vx0, vx1, _ := ParseByteRange(vIdxR)
	vMeta, err := ParseInitTrack(vFile[vi0 : vi1+1])
	if err != nil {
		t.Fatalf("ParseInitTrack(video): %v", err)
	}
	if vMeta.Codec != "avc" || vMeta.Timescale != 16000 || vMeta.NALLengthSize != 4 || len(vMeta.SPS) != 1 || len(vMeta.PPS) != 1 {
		t.Fatalf("unexpected video meta: %+v", vMeta)
	}
	vSidx, err := ParseSIDX(vFile[vx0:vx1+1], uint64(vx0))
	if err != nil {
		t.Fatalf("ParseSIDX(video v0): %v", err)
	}
	if vSidx.Timescale != 16000 || len(vSidx.Refs) != 2 {
		t.Fatalf("unexpected video sidx: %+v", vSidx)
	}

	ai0, ai1, _ := ParseByteRange(aInitR)
	ax0, ax1, _ := ParseByteRange(aIdxR)
	aMeta, err := ParseInitTrack(aFile[ai0 : ai1+1])
	if err != nil {
		t.Fatalf("ParseInitTrack(audio): %v", err)
	}
	if aMeta.Codec != "aac" || aMeta.Timescale != 48000 || aMeta.AudioObjectType != 2 || aMeta.SampleRateIndex != 3 || aMeta.ChannelConfig != 2 {
		t.Fatalf("unexpected audio meta: %+v", aMeta)
	}
	aSidx, err := ParseSIDX(aFile[ax0:ax1+1], uint64(ax0))
	if err != nil {
		t.Fatalf("ParseSIDX(audio v1): %v", err)
	}
	if aSidx.Timescale != 48000 || len(aSidx.Refs) != 1 {
		t.Fatalf("unexpected audio sidx: %+v", aSidx)
	}

	// Parse video seg 0 (contains negative CTO B-frame) and audio seg 0.
	vRef0 := vSidx.Refs[0]
	vSamples, err := ParseMoofSegment(vFile[vRef0.Offset:vRef0.Offset+vRef0.Size], vMeta)
	if err != nil || len(vSamples) != 2 {
		t.Fatalf("ParseMoofSegment(video): err=%v n=%d", err, len(vSamples))
	}
	if vSamples[1].PTS >= vSamples[1].DTS {
		t.Fatalf("expected negative CTO sample with PTS < raw DTS, got DTS=%d PTS=%d", vSamples[1].DTS, vSamples[1].PTS)
	}

	aRef0 := aSidx.Refs[0]
	aSamples, err := ParseMoofSegment(aFile[aRef0.Offset:aRef0.Offset+aRef0.Size], aMeta)
	if err != nil || len(aSamples) != 4 {
		t.Fatalf("ParseMoofSegment(audio): err=%v n=%d", err, len(aSamples))
	}

	tsBytes, err := muxDASHSegmentToTS(vMeta, vSamples, aMeta, aSamples[:2])
	if err != nil {
		t.Fatalf("muxDASHSegmentToTS: %v", err)
	}
	if len(tsBytes) == 0 || len(tsBytes)%tsPacketSize != 0 {
		t.Fatalf("TS output not multiple of 188: %d bytes", len(tsBytes))
	}
	var sawPAT, sawPMT, sawVideo, sawAudio bool
	for off := 0; off < len(tsBytes); off += tsPacketSize {
		if tsBytes[off] != 0x47 {
			t.Fatalf("missing sync byte 0x47 at packet offset %d", off)
		}
		pid := uint16(tsBytes[off+1]&0x1F)<<8 | uint16(tsBytes[off+2])
		switch pid {
		case tsPIDPAT:
			sawPAT = true
		case tsPIDPMT:
			sawPMT = true
		case tsPIDVideo:
			sawVideo = true
		case tsPIDAudio:
			sawAudio = true
		}
	}
	if !sawPAT || !sawPMT || !sawVideo || !sawAudio {
		t.Fatalf("missing TS PIDs: pat=%v pmt=%v video=%v audio=%v", sawPAT, sawPMT, sawVideo, sawAudio)
	}
	// Verify Annex-B SPS/PPS injection and ADTS syncword exist in muxed stream.
	if !bytes.Contains(tsBytes, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64}) {
		t.Fatalf("missing Annex-B SPS in video PES")
	}
	if !bytes.Contains(tsBytes, []byte{0xFF, 0xF1}) {
		t.Fatalf("missing ADTS header in audio PES")
	}
}

func TestDASHProxyHLSv7AndMPEGTSFailover(t *testing.T) {
	t.Parallel()
	vFile, aFile, vInitR, vIdxR, aInitR, aIdxR := buildSynthDASHFiles()
	var failCalls atomic.Int32

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.bilibili.com/" {
			http.Error(w, "missing referer", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/bad/video.m4s":
			failCalls.Add(1)
			http.Error(w, "edge 403", http.StatusForbidden)
		case "/ok/video.m4s":
			http.ServeContent(w, r, "video.m4s", time.Time{}, bytes.NewReader(vFile))
		case "/ok/audio.m4s":
			http.ServeContent(w, r, "audio.m4s", time.Time{}, bytes.NewReader(aFile))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()

	makeSrc := func(forceMuxed bool) *DASHSource {
		return &DASHSource{
			Video: DASHTrack{
				URLs:       []string{cdn.URL + "/bad/video.m4s", cdn.URL + "/ok/video.m4s"},
				InitRange:  vInitR,
				IndexRange: vIdxR,
				Bandwidth:  2_500_000,
				Codecs:     "avc1.64001f",
				Width:      1920,
				Height:     1080,
				FrameRate:  "30000/1001",
			},
			Audio: &DASHTrack{
				URLs:       []string{cdn.URL + "/ok/audio.m4s"},
				InitRange:  aInitR,
				IndexRange: aIdxR,
				Bandwidth:  128_000,
				Codecs:     "mp4a.40.2",
			},
			Duration:       2 * time.Second,
			ForceMuxedFMP4: forceMuxed,
		}
	}

	hdrs := map[string]string{"Referer": "https://www.bilibili.com/", "User-Agent": "TestChrome"}

	// 1. Test HLS v7 fMP4 mode (macOS path) + automatic CDN failover from /bad to /ok.
	t.Run("HLSv7_fMP4", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("split fMP4 HLS is only default on non-Windows platforms")
		}
		proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
		masterURL, release, err := proxy.registerOptions(context.Background(), "", StreamOptions{
			Headers: hdrs,
			Client:  cdn.Client(),
			DASH:    makeSrc(false),
		}, true)
		if err != nil {
			t.Fatalf("registerOptions(HLSv7): %v", err)
		}
		defer release()
		if failCalls.Load() == 0 {
			t.Fatalf("expected primary /bad URL to be attempted before failover")
		}

		getText := func(u string) string {
			resp, err := http.Get(u)
			if err != nil {
				t.Fatalf("GET %s: %v", u, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s: status %d", u, resp.StatusCode)
			}
			b, _ := io.ReadAll(resp.Body)
			return string(b)
		}

		base := strings.TrimSuffix(masterURL, "stream.m3u8")
		master := getText(masterURL)
		if !strings.Contains(master, "#EXT-X-VERSION:7") || !strings.Contains(master, `URI="audio.m3u8"`) || !strings.Contains(master, "FRAME-RATE=29.970") {
			t.Fatalf("unexpected master playlist:\n%s", master)
		}
		vm3u8 := getText(base + "video.m3u8")
		if !strings.Contains(vm3u8, `#EXT-X-MAP:URI="video.m4s"`) || strings.Count(vm3u8, "#EXT-X-BYTERANGE:") != 2 {
			t.Fatalf("unexpected video.m3u8:\n%s", vm3u8)
		}
		am3u8 := getText(base + "audio.m3u8")
		if !strings.Contains(am3u8, `#EXT-X-MAP:URI="audio.m4s"`) || strings.Count(am3u8, "#EXT-X-BYTERANGE:") != 1 {
			t.Fatalf("unexpected audio.m3u8:\n%s", am3u8)
		}

		// Verify cached init range returns exact init bytes with 206 Partial Content
		// and exact upstream Content-Range total + normalized video/iso.segment MIME type.
		req, _ := http.NewRequest(http.MethodGet, base+"video.m4s", nil)
		req.Header.Set("Range", "bytes="+vInitR)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Range video.m4s: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, vFile[:len(body)]) {
			t.Fatalf("unexpected Range response: status=%d len=%d", resp.StatusCode, len(body))
		}
		if ct := resp.Header.Get("Content-Type"); ct != "video/iso.segment" {
			t.Fatalf("expected normalized Content-Type video/iso.segment, got %q", ct)
		}
		wantCR := fmt.Sprintf("bytes %s/%d", vInitR, len(vFile))
		if cr := resp.Header.Get("Content-Range"); cr != wantCR {
			t.Fatalf("Content-Range = %q, want %q", cr, wantCR)
		}
		if !strings.Contains(master, `CHANNELS="2"`) || !strings.Contains(master, "AVERAGE-BANDWIDTH=") {
			t.Fatalf("master playlist missing CHANNELS/AVERAGE-BANDWIDTH:\n%s", master)
		}
	})

	// 2. Test muxed single-stream HLS v7 fMP4 mode (Windows default path):
	// init.mp4 + seg_0.m4s/seg_1.m4s with strict half-open audio split and elst timing.
	t.Run("MuxedFMP4_HLS", func(t *testing.T) {
		beforeFail := failCalls.Load()
		proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
		m3u8URL, release, err := proxy.registerOptions(context.Background(), "", StreamOptions{
			Headers: hdrs,
			Client:  cdn.Client(),
			DASH:    makeSrc(true),
		}, true)
		if err != nil {
			t.Fatalf("registerOptions(MuxedFMP4): %v", err)
		}
		defer release()
		if failCalls.Load() <= beforeFail {
			t.Fatalf("expected primary /bad URL to be attempted before failover")
		}

		resp, err := http.Get(m3u8URL)
		if err != nil {
			t.Fatalf("GET stream.m3u8: %v", err)
		}
		m3u8Bytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		m3u8 := string(m3u8Bytes)
		for _, want := range []string{
			"#EXT-X-VERSION:7",
			"#EXT-X-INDEPENDENT-SEGMENTS",
			`#EXT-X-MAP:URI="init.mp4"`,
			"seg_0.m4s",
			"seg_1.m4s",
		} {
			if !strings.Contains(m3u8, want) {
				t.Fatalf("muxed fMP4 playlist missing %q:\n%s", want, m3u8)
			}
		}

		base := strings.TrimSuffix(m3u8URL, "stream.m3u8")
		getBytes := func(name, wantCT string) []byte {
			r, err := http.Get(base + name)
			if err != nil {
				t.Fatalf("GET %s: %v", name, err)
			}
			defer r.Body.Close()
			if r.StatusCode != http.StatusOK || r.Header.Get("Content-Type") != wantCT {
				t.Fatalf("GET %s: status=%d ct=%q (want %q)", name, r.StatusCode, r.Header.Get("Content-Type"), wantCT)
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			return b
		}

		initMP4 := getBytes("init.mp4", "video/mp4")
		meta, err := ParseInitTrack(initMP4)
		if err != nil {
			t.Fatalf("ParseInitTrack(init.mp4): %v", err)
		}
		if meta.Codec != "avc" || meta.Timescale != 16000 || meta.TrackID != 1 {
			t.Fatalf("unexpected video track in init.mp4: %+v", meta)
		}
		tracks := parseMuxedInitTracks(t, initMP4)
		if len(tracks) != 2 || tracks[0].trackID != 1 || tracks[0].fourCC != "avc1" || tracks[0].timescale != 16000 ||
			tracks[1].trackID != 2 || tracks[1].fourCC != "mp4a" || tracks[1].timescale != 48000 {
			t.Fatalf("unexpected init.mp4 tracks: %+v", tracks)
		}

		seg0 := parseMuxedFragment(t, getBytes("seg_0.m4s", "video/iso.segment"), 16000, 48000)
		seg1 := parseMuxedFragment(t, getBytes("seg_1.m4s", "video/iso.segment"), 16000, 48000)
		if seg0.seqNum != 1 || seg1.seqNum != 2 {
			t.Fatalf("unexpected sequence numbers: seg0=%d seg1=%d", seg0.seqNum, seg1.seqNum)
		}
		if len(seg0.video) != 2 || seg0.video[0].DTS != 0 || seg0.video[0].PTS != 0 ||
			seg0.video[1].DTS != 8000 || seg0.video[1].PTS != 4000 {
			t.Fatalf("unexpected seg_0 video timing: %+v", seg0.video)
		}
		if len(seg1.video) != 2 || seg1.video[0].DTS != 16000 || seg1.video[0].PTS != 16000 {
			t.Fatalf("unexpected seg_1 video timing: %+v", seg1.video)
		}
		if len(seg0.audio) != 2 ||
			!bytes.Equal(seg0.audio[0].Data, []byte{0xDE, 0x01, 0xAA, 0xBB}) ||
			!bytes.Equal(seg0.audio[1].Data, []byte{0xDE, 0x02, 0xAA, 0xBB}) {
			t.Fatalf("seg_0.m4s audio mismatch: got %d samples", len(seg0.audio))
		}
		if len(seg1.audio) != 2 ||
			!bytes.Equal(seg1.audio[0].Data, []byte{0xDE, 0x03, 0xAA, 0xBB}) ||
			!bytes.Equal(seg1.audio[1].Data, []byte{0xDE, 0x04, 0xAA, 0xBB}) {
			t.Fatalf("seg_1.m4s audio mismatch: got %d samples", len(seg1.audio))
		}

		// Verify elst MediaTimeOffset adjustment: non-negative tfdt + exact signed trun v1 CTO
		// for B-frame video, plus leading AAC priming skip & non-negative shift.
		vMetaElst := &InitTrackMeta{Timescale: 15360, MediaTimeOffset: 1024, DefaultSampleDuration: 512, Codec: "hevc"}
		aMetaElst := &InitTrackMeta{Timescale: 48000, MediaTimeOffset: 2112, DefaultSampleDuration: 1024, Codec: "aac"}
		elstFragBytes, err := muxDASHSegmentToFMP4(1, vMetaElst, []fMP4Sample{
			{DTS: 0, PTS: 1024, Dur: 512, IsSync: true, Data: []byte{0, 0, 0, 1, 0x26}},
			{DTS: 512, PTS: 2048, Dur: 512, IsSync: false, Data: []byte{0, 0, 0, 1, 0x02}},
			{DTS: 1024, PTS: 1536, Dur: 512, IsSync: false, Data: []byte{0, 0, 0, 1, 0x02}},
		}, aMetaElst, []fMP4Sample{
			{DTS: 0, PTS: 0, Dur: 1024, IsSync: true, Data: []byte{0xAA, 0x00}},    // adj=-2112, end=-1088 -> skipped
			{DTS: 1024, PTS: 1024, Dur: 1024, IsSync: true, Data: []byte{0xAA, 1}}, // adj=-1088, end=-64 -> skipped
			{DTS: 2048, PTS: 2048, Dur: 1024, IsSync: true, Data: []byte{0xAA, 2}}, // adj=-64, end=960 -> shifted to 0
			{DTS: 3072, PTS: 3072, Dur: 1024, IsSync: true, Data: []byte{0xAA, 3}}, // adj=960 -> shifted to 1024
		})
		if err != nil {
			t.Fatalf("muxDASHSegmentToFMP4(elst): %v", err)
		}
		ef := parseMuxedFragment(t, elstFragBytes, 15360, 48000)
		if ef.vTFDT != 0 || len(ef.video) != 3 {
			t.Fatalf("elst video tfdt=%d n=%d, want 0 and 3", ef.vTFDT, len(ef.video))
		}
		wantVPTS := []int64{0, 1024, 512}
		wantVCTO := []int64{0, 512, -512}
		for i, s := range ef.video {
			if s.PTS != wantVPTS[i] || s.PTS-s.DTS != wantVCTO[i] {
				t.Fatalf("elst video[%d]: DTS=%d PTS=%d CTO=%d, want PTS=%d CTO=%d", i, s.DTS, s.PTS, s.PTS-s.DTS, wantVPTS[i], wantVCTO[i])
			}
		}
		if ef.aTFDT != 0 || len(ef.audio) != 2 ||
			!bytes.Equal(ef.audio[0].Data, []byte{0xAA, 2}) || ef.audio[0].PTS != 0 ||
			!bytes.Equal(ef.audio[1].Data, []byte{0xAA, 3}) || ef.audio[1].PTS != 1024 {
			t.Fatalf("elst audio mismatch: tfdt=%d samples=%+v", ef.aTFDT, ef.audio)
		}

		elstSeg1Bytes, err := muxDASHSegmentToFMP4(2, vMetaElst, []fMP4Sample{
			{DTS: 1536, PTS: 2560, Dur: 512, IsSync: true, Data: []byte{0, 0, 0, 1, 0x26}},
			{DTS: 2048, PTS: 3584, Dur: 512, IsSync: false, Data: []byte{0, 0, 0, 1, 0x02}},
			{DTS: 2560, PTS: 3072, Dur: 512, IsSync: false, Data: []byte{0, 0, 0, 1, 0x02}},
		}, aMetaElst, []fMP4Sample{
			{DTS: 4096, PTS: 4096, Dur: 1024, IsSync: true, Data: []byte{0xAA, 4}},
		})
		if err != nil {
			t.Fatalf("muxDASHSegmentToFMP4(elst seg1): %v", err)
		}
		ef1 := parseMuxedFragment(t, elstSeg1Bytes, 15360, 48000)
		if ef1.vTFDT != 1536 || len(ef1.video) != 3 {
			t.Fatalf("elst seg1 video tfdt=%d n=%d, want 1536 and 3", ef1.vTFDT, len(ef1.video))
		}
		wantSeg1PTS := []int64{1536, 2560, 2048}
		for i, s := range ef1.video {
			if s.PTS != wantSeg1PTS[i] || s.PTS-s.DTS != wantVCTO[i] {
				t.Fatalf("elst seg1 video[%d]: DTS=%d PTS=%d CTO=%d, want PTS=%d CTO=%d", i, s.DTS, s.PTS, s.PTS-s.DTS, wantSeg1PTS[i], wantVCTO[i])
			}
		}
		if ef1.aTFDT != 1984 || len(ef1.audio) != 1 || ef1.audio[0].PTS != 1984 {
			t.Fatalf("elst seg1 audio mismatch: tfdt=%d samples=%+v", ef1.aTFDT, ef1.audio)
		}
	})

}

func TestStreamProxyMPDBridge(t *testing.T) {
	t.Parallel()
	vFile, aFile, vInitRange, vIndexRange, aInitRange, aIndexRange := buildSynthDASHFiles()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dash/video.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			fmt.Fprintf(w, `<MPD type="static" mediaPresentationDuration="PT1S">
<Period duration="PT1S">
  <AdaptationSet>
    <ContentComponent contentType="video"/>
    <Representation id="1080_av01" bandwidth="500000" codecs="av01.0.08M.08" mimeType="video/mp4" width="1920" height="1080" frameRate="30">
      <BaseURL>%s/av01.m4s</BaseURL>
      <SegmentBase indexRange="%s"><Initialization range="%s"/></SegmentBase>
    </Representation>
    <Representation id="1080_avc" bandwidth="400000" codecs="avc1.640033" mimeType="video/mp4" width="1920" height="1080" frameRate="30.000">
      <BaseURL>%s/video.m4s</BaseURL>
      <SegmentBase indexRange="%s"><Initialization range="%s"/></SegmentBase>
    </Representation>
    <Representation id="360_avc" bandwidth="100000" codecs="avc1.64001e" mimeType="video/mp4" width="640" height="360" frameRate="30">
      <BaseURL>%s/small.m4s</BaseURL>
      <SegmentBase indexRange="%s"><Initialization range="%s"/></SegmentBase>
    </Representation>
  </AdaptationSet>
  <AdaptationSet>
    <ContentComponent contentType="audio"/>
    <Representation id="aac_hi" bandwidth="128000" codecs="mp4a.40.2" mimeType="audio/mp4">
      <BaseURL>audio.m4s</BaseURL>
      <SegmentBase indexRange="%s"><Initialization range="%s"/></SegmentBase>
    </Representation>
  </AdaptationSet>
</Period>
</MPD>`, srv.URL, vIndexRange, vInitRange, srv.URL, vIndexRange, vInitRange, srv.URL, vIndexRange, vInitRange, aIndexRange, aInitRange)
		case "/video.m4s":
			http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vFile))
		case "/dash/audio.m4s":
			http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aFile))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	proxyURL, release, err := localProxy.registerOptions(context.Background(), srv.URL+"/dash/video.mpd", StreamOptions{}, true)
	if err != nil {
		t.Fatalf("registerOptions(.mpd): %v", err)
	}
	defer release()
	if !strings.HasSuffix(proxyURL, "/stream.m3u8") {
		t.Fatalf("MPD proxy URL = %q, want /stream.m3u8", proxyURL)
	}
	resp, err := http.Get(proxyURL)
	if err != nil {
		t.Fatalf("GET %s: %v", proxyURL, err)
	}
	master, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(master), "#EXTM3U") {
		t.Fatalf("unexpected bridged playlist:\n%s", master)
	}
}

// cencDASHFile is one synthetic CENC-protected fMP4 DASH track (enc) and
// the bytes the proxy must serve for it (clear): the same layout with
// encv/enca renamed back, sinf and senc turned into zeroed free boxes, and
// every sample decrypted.
type cencDASHFile struct {
	enc, clear []byte
	sidx       *SIDX
	samples    [][]byte // clear sample payloads, in file order
}

// buildCENCDASHFile encrypts segs with AES-128-CTR (cenc, 8-byte IVs).
// clearLead > 0 leaves that many bytes of each sample clear (a subsample
// entry); 0 encrypts whole samples. pad inserts a top-level free box of that
// size between moov and sidx.
func buildCENCDASHFile(t *testing.T, key []byte, trackID, timescale uint32, entry func(typ string, tail []byte) []byte, origFmt, encFmt string, pad int, clearLead int, segs [][]synthSample) cencDASHFile {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	freeLike := func(b []byte) []byte { return dashBox("free", make([]byte, len(b)-8)) }

	sinf := makeSinfBox(origFmt, "cenc", 8, nil)
	encHead := makeSynthInit(trackID, 1024, timescale, 0, entry(encFmt, sinf))
	clearHead := makeSynthInit(trackID, 1024, timescale, 0, entry(origFmt, freeLike(sinf)))
	if pad > 0 {
		encHead = append(encHead, dashBox("free", make([]byte, pad-8))...)
		clearHead = append(clearHead, dashBox("free", make([]byte, pad-8))...)
	}

	var (
		encFrags, clearFrags []byte
		refs                 []struct{ size, dur uint32 }
		samples              [][]byte
		bdt                  uint64
	)
	for si, seg := range segs {
		var entries []sencEntry
		encSamples := make([]synthSample, len(seg))
		var dur uint32
		for j, s := range seg {
			var e sencEntry
			e.iv = [16]byte{byte(trackID), byte(si), byte(j), 0xA5, 0x5A, 0x01, 0x02, 0x03}
			if clearLead > 0 {
				e.subsamples = []cencSubsample{{clearBytes: uint32(clearLead), protectedBytes: uint32(len(s.data) - clearLead)}}
			}
			entries = append(entries, e)
			data := bytes.Clone(s.data)
			encryptSampleInPlace(block, data, e)
			encSamples[j] = synthSample{dur: s.dur, cto: s.cto, data: data}
			samples = append(samples, s.data)
			dur += s.dur
		}
		senc := makeSencBox(entries, 8, clearLead > 0)
		encFrag := makeSynthFragment(trackID, bdt, encSamples, senc)
		clearFrag := makeSynthFragment(trackID, bdt, seg, freeLike(senc))
		encFrags = append(encFrags, encFrag...)
		clearFrags = append(clearFrags, clearFrag...)
		refs = append(refs, struct{ size, dur uint32 }{uint32(len(encFrag)), dur})
		bdt += uint64(dur)
	}
	sidxBox := makeSynthSIDX(0, timescale, 0, 0, refs)
	sidx, err := ParseSIDX(sidxBox, uint64(len(encHead)))
	if err != nil {
		t.Fatal(err)
	}
	return cencDASHFile{
		enc:     append(append(encHead, sidxBox...), encFrags...),
		clear:   append(append(clearHead, sidxBox...), clearFrags...),
		sidx:    sidx,
		samples: samples,
	}
}

// buildHongguoLikeDASH builds a 红果-style pair: CENC HEVC video (subsample
// encryption, NAL length + header clear) whose sidx sits past the 32 KiB head
// probe, and CENC AAC audio (whole-sample encryption) shorter than 32 KiB.
func buildHongguoLikeDASH(t *testing.T, key []byte) (video, audio cencDASHFile) {
	t.Helper()
	pattern := func(seed byte, n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = seed + byte(i*7)
		}
		return b
	}
	hevc := func(nalType byte, seed byte) []byte {
		return makeAVCCSample(append([]byte{nalType << 1, 0x01}, pattern(seed, 300)...))
	}
	video = buildCENCDASHFile(t, key, 1, 16000, synthHVC1Entry, "hvc1", "encv", 40<<10, 6, [][]synthSample{
		{{dur: 8000, data: hevc(19, 0x10)}, {dur: 8000, data: hevc(1, 0x20)}},
		{{dur: 8000, data: hevc(19, 0x30)}, {dur: 8000, data: hevc(1, 0x40)}},
	})
	aac := func(seed byte) synthSample { return synthSample{dur: 24000, data: pattern(seed, 96)} }
	audioEntry := func(typ string, tail []byte) []byte { return synthMP4AEntry(typ, 48000, tail) }
	audio = buildCENCDASHFile(t, key, 2, 48000, audioEntry, "mp4a", "enca", 0, 0, [][]synthSample{
		{aac(0x51), aac(0x52), aac(0x53), aac(0x54)},
	})
	if len(audio.enc) >= dashHeadProbeBytes || video.sidx.Refs[0].Offset <= dashHeadProbeBytes {
		t.Fatalf("fixture sizes off: audio %d bytes, video sidx ends at %d", len(audio.enc), video.sidx.Refs[0].Offset)
	}
	return video, audio
}

func newDASHTestCDN(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "x.m4s", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(cdn.Close)
	return cdn
}

func registerTestDASH(t *testing.T, cdn *httptest.Server, src *DASHSource) string {
	t.Helper()
	proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
	u, release, err := proxy.registerOptions(context.Background(), "", StreamOptions{Client: cdn.Client(), DASH: src}, true)
	if err != nil {
		t.Fatalf("registerOptions: %v", err)
	}
	t.Cleanup(release)
	return strings.TrimSuffix(u, "stream.m3u8")
}

func httpGetRange(t *testing.T, u, rng string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	if rng != "" {
		req.Header.Set("Range", "bytes="+rng)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s (%s): %v", u, rng, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s (%s): %v", u, rng, err)
	}
	return resp.StatusCode, body
}

// hlsByteRanges returns the #EXT-X-MAP range and the media segment ranges of
// an fMP4 media playlist as [offset, length] pairs.
func hlsByteRanges(t *testing.T, m3u8 string) (initRange [2]int64, segs [][2]int64) {
	t.Helper()
	parse := func(s string) [2]int64 {
		n, off, _ := strings.Cut(strings.Trim(s, `"`), "@")
		ni, err1 := strconv.ParseInt(n, 10, 64)
		oi, err2 := strconv.ParseInt(off, 10, 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("bad BYTERANGE %q", s)
		}
		return [2]int64{oi, ni}
	}
	for _, line := range strings.Split(m3u8, "\n") {
		if _, v, ok := strings.Cut(line, `BYTERANGE=`); ok && strings.HasPrefix(line, "#EXT-X-MAP") {
			initRange = parse(v)
		} else if v, ok := strings.CutPrefix(line, "#EXT-X-BYTERANGE:"); ok {
			segs = append(segs, parse(v))
		}
	}
	return initRange, segs
}

func TestDASHFindsRangesInShortFile(t *testing.T) {
	t.Parallel()
	vFile, aFile, vInitR, _, _, _ := buildSynthDASHFiles()
	cdn := newDASHTestCDN(t, map[string][]byte{"/v.m4s": vFile, "/a.m4s": aFile})
	base := registerTestDASH(t, cdn, &DASHSource{
		Video: DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}, Codecs: "avc1.64001f"},
		Audio: &DASHTrack{URLs: []string{cdn.URL + "/a.m4s"}},
	})

	if runtime.GOOS == "windows" {
		_, m3u8 := httpGetRange(t, base+"stream.m3u8", "")
		if !strings.Contains(string(m3u8), `#EXT-X-MAP:URI="init.mp4"`) ||
			!strings.Contains(string(m3u8), "seg_0.m4s") || !strings.Contains(string(m3u8), "seg_1.m4s") {
			t.Fatalf("windows muxed playlist:\n%s", m3u8)
		}
		code, initMP4 := httpGetRange(t, base+"init.mp4", "")
		if code != http.StatusOK {
			t.Fatalf("GET init.mp4: status %d", code)
		}
		tracks := parseMuxedInitTracks(t, initMP4)
		if len(tracks) != 2 || tracks[0].fourCC != "avc1" || tracks[1].fourCC != "mp4a" {
			t.Fatalf("unexpected windows init.mp4 tracks: %+v", tracks)
		}
		return
	}

	_, m3u8 := httpGetRange(t, base+"video.m3u8", "")
	initR, segs := hlsByteRanges(t, string(m3u8))
	_, wantInitEnd, _ := ParseByteRange(vInitR)
	if initR != [2]int64{0, wantInitEnd + 1} || len(segs) != 2 {
		t.Fatalf("video.m3u8 init %v segs %v:\n%s", initR, segs, m3u8)
	}
	for _, r := range append([][2]int64{initR}, segs...) {
		rng := fmt.Sprintf("%d-%d", r[0], r[0]+r[1]-1)
		if code, body := httpGetRange(t, base+"video.m4s", rng); code != http.StatusPartialContent || !bytes.Equal(body, vFile[r[0]:r[0]+r[1]]) {
			t.Fatalf("video.m4s %s: status %d, %d bytes differ from upstream", rng, code, len(body))
		}
	}
	_, master := httpGetRange(t, base+"stream.m3u8", "")
	if !strings.Contains(string(master), `CODECS="avc1.64001f,mp4a.40.2"`) {
		t.Fatalf("master playlist CODECS:\n%s", master)
	}
}

func TestDASHRejectsBadDecryptKey(t *testing.T) {
	t.Parallel()
	cdn := newDASHTestCDN(t, nil)
	proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
	for _, src := range []*DASHSource{
		{Video: DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}, DecryptKey: make([]byte, 15)}},
		{Video: DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}}, Audio: &DASHTrack{URLs: []string{cdn.URL + "/a.m4s"}, DecryptKey: make([]byte, 32)}},
	} {
		_, _, err := proxy.registerOptions(context.Background(), "", StreamOptions{Client: cdn.Client(), DASH: src}, true)
		if err == nil || !strings.Contains(err.Error(), "16 bytes") {
			t.Fatalf("registerOptions with bad key: err = %v", err)
		}
	}
}

func TestDASHCENCLevelDiagnostic(t *testing.T) {
	key := []byte("0123456789abcdef")
	for _, tc := range []struct {
		level byte
		want  string
	}{{120, "general_level_idc=120->120 rewrite=false"}, {186, "general_level_idc=186->153 rewrite=true"}} {
		t.Run(tc.want, func(t *testing.T) {
			diag := captureVideoDiag(t)
			sps := append([]byte{0x42, 1}, bytes.Repeat([]byte{1}, 12)...)
			sps = append(sps, tc.level)
			entry := func(typ string, tail []byte) []byte {
				b := synthHVC1Entry(typ, tail)
				b[bytes.Index(b, []byte("hvcC"))+4+12] = tc.level
				return b
			}
			video := buildCENCDASHFile(t, key, 1, 16000, entry, "hvc1", "encv", 0, 6, [][]synthSample{
				{{dur: 16000, data: makeAVCCSample(sps)}},
			})
			cdn := newDASHTestCDN(t, map[string][]byte{"/v.m4s": video.enc})
			src := &DASHSource{Video: DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}, DecryptKey: key}, ForceMuxedFMP4: true}
			u, release, err := localProxy.registerOptions(t.Context(), "", StreamOptions{Client: cdn.Client(), DASH: src}, true)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			code, body := httpGetRange(t, strings.TrimSuffix(u, "stream.m3u8")+"seg_0.m4s", "")
			sps[len(sps)-1] = min(tc.level, 153)
			if code != http.StatusOK || !bytes.Contains(body, makeAVCCSample(sps)) {
				t.Fatalf("muxed segment missing in-band SPS at level %d (HTTP %d)", sps[len(sps)-1], code)
			}
			localProxy.routeOf(u).logMFPlaybackFailure("fixture")
			if !strings.Contains(diag.String(), tc.want) {
				t.Fatalf("failure diagnostic = %q", diag.String())
			}
		})
	}
}

func TestDASHDecryptsCENCTracks(t *testing.T) {
	t.Parallel()
	key := []byte("0123456789abcdef")
	video, audio := buildHongguoLikeDASH(t, key)
	cdn := newDASHTestCDN(t, map[string][]byte{"/v.m4s": video.enc, "/a.m4s": audio.enc})
	src := func(forceMuxed bool) *DASHSource {
		return &DASHSource{
			Video:          DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}, Codecs: "bytevc1", DecryptKey: key, Width: 1920, Height: 1080},
			Audio:          &DASHTrack{URLs: []string{cdn.URL + "/a.m4s"}, DecryptKey: key},
			ForceMuxedFMP4: forceMuxed,
		}
	}

	t.Run("HLSv7_fMP4", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("split fMP4 HLS is only default on non-Windows platforms")
		}
		base := registerTestDASH(t, cdn, src(false))
		_, master := httpGetRange(t, base+"stream.m3u8", "")
		if !strings.Contains(string(master), `CODECS="hvc1.1.6.L120.90,mp4a.40.2"`) {
			t.Fatalf("master playlist CODECS:\n%s", master)
		}
		for _, tr := range []struct {
			name string
			file cencDASHFile
		}{{"video", video}, {"audio", audio}} {
			_, m3u8 := httpGetRange(t, base+tr.name+".m3u8", "")
			initR, segs := hlsByteRanges(t, string(m3u8))
			if len(segs) != len(tr.file.sidx.Refs) {
				t.Fatalf("%s.m3u8 has %d segments, want %d", tr.name, len(segs), len(tr.file.sidx.Refs))
			}
			_, init := httpGetRange(t, base+tr.name+".m4s", fmt.Sprintf("%d-%d", initR[0], initR[0]+initR[1]-1))
			if bytes.Contains(init, []byte("sinf")) || bytes.Contains(init, []byte("enc")) || !bytes.Contains(init, []byte("free")) {
				t.Fatalf("%s init still carries encryption boxes", tr.name)
			}
			want := tr.file.clear
			check := func(s, e int64) {
				t.Helper()
				code, body := httpGetRange(t, base+tr.name+".m4s", fmt.Sprintf("%d-%d", s, e))
				if code != http.StatusPartialContent || !bytes.Equal(body, want[s:e+1]) {
					t.Fatalf("%s.m4s %d-%d: status %d, body differs from clear file", tr.name, s, e, code)
				}
			}
			check(initR[0], initR[0]+initR[1]-1)
			for _, sg := range segs {
				check(sg[0], sg[0]+sg[1]-1)
			}
			last := segs[len(segs)-1]
			check(last[0]+37, last[0]+last[1]-11) // starts and ends inside a subsegment
			check(0, int64(len(want))-1)          // spans head, sidx and every subsegment
			if code, body := httpGetRange(t, base+tr.name+".m4s", ""); code != http.StatusOK || !bytes.Equal(body, want) {
				t.Fatalf("%s.m4s without Range: status %d, body differs from clear file", tr.name, code)
			}
		}
	})

	t.Run("MuxedFMP4_HLS", func(t *testing.T) {
		base := registerTestDASH(t, cdn, src(true))
		_, m3u8 := httpGetRange(t, base+"stream.m3u8", "")
		if !strings.Contains(string(m3u8), `#EXT-X-MAP:URI="init.mp4"`) ||
			!strings.Contains(string(m3u8), "seg_0.m4s") || !strings.Contains(string(m3u8), "seg_1.m4s") {
			t.Fatalf("muxed CENC playlist:\n%s", m3u8)
		}
		code, initMP4 := httpGetRange(t, base+"init.mp4", "")
		if code != http.StatusOK {
			t.Fatalf("GET init.mp4: status %d", code)
		}
		if bytes.Contains(initMP4, []byte("sinf")) || bytes.Contains(initMP4, []byte("encv")) || bytes.Contains(initMP4, []byte("enca")) {
			t.Fatalf("muxed init.mp4 still carries encryption boxes")
		}
		tracks := parseMuxedInitTracks(t, initMP4)
		if len(tracks) != 2 || tracks[0].fourCC != "hvc1" || tracks[1].fourCC != "mp4a" {
			t.Fatalf("expected clear hvc1+mp4a init.mp4, got %+v", tracks)
		}
		var gotV, gotA [][]byte
		for _, seg := range []string{"seg_0.m4s", "seg_1.m4s"} {
			code, raw := httpGetRange(t, base+seg, "")
			if code != http.StatusOK {
				t.Fatalf("GET %s: status %d", seg, code)
			}
			frag := parseMuxedFragment(t, raw, 16000, 48000)
			for _, s := range frag.video {
				gotV = append(gotV, s.Data)
			}
			for _, s := range frag.audio {
				gotA = append(gotA, s.Data)
			}
		}
		if len(gotV) != len(video.samples) {
			t.Fatalf("decrypted video sample count = %d, want %d", len(gotV), len(video.samples))
		}
		for i, want := range video.samples {
			if !bytes.Equal(gotV[i], want) {
				t.Fatalf("decrypted video sample %d differs from clear sample", i)
			}
		}
		if len(gotA) != len(audio.samples) {
			t.Fatalf("decrypted audio sample count = %d, want %d", len(gotA), len(audio.samples))
		}
		for i, want := range audio.samples {
			if !bytes.Equal(gotA[i], want) {
				t.Fatalf("decrypted audio sample %d differs from clear sample", i)
			}
		}
	})

}

// The HLS CODECS of a track declared by a bare name comes from its init
// segment for Dolby Vision, AV1, (E-)AC-3 and FLAC as for AVC, HEVC and AAC.
func TestDASHCodecStringsFromInit(t *testing.T) {
	t.Parallel()
	visual := func(typ string, kids ...[]byte) []byte {
		body := make([]byte, 78)
		binary.BigEndian.PutUint16(body[6:8], 1)
		for _, k := range kids {
			body = append(body, k...)
		}
		return dashBox(typ, body)
	}
	audio := func(typ string, kids ...[]byte) []byte {
		body := make([]byte, 28)
		binary.BigEndian.PutUint16(body[6:8], 1)
		binary.BigEndian.PutUint16(body[16:18], 2)
		binary.BigEndian.PutUint32(body[24:28], 48000<<16)
		for _, k := range kids {
			body = append(body, k...)
		}
		return dashBox(typ, body)
	}
	dovi := func(typ string, profile, level byte) []byte {
		c := make([]byte, 24)
		c[0] = 1
		c[2] = profile<<1 | level>>5
		c[3] = level<<3 | 0x5 // rpu and bl present
		return dashBox(typ, c)
	}
	av1C := func(profile, level byte, high bool, bits int) []byte {
		c := []byte{0x81, profile<<5 | level, 0x0c} // 4:2:0
		if high {
			c[2] |= 0x80
		}
		if bits > 8 {
			c[2] |= 0x40
		}
		if bits == 12 {
			c[2] |= 0x20
		}
		return dashBox("av1C", append(c, 0))
	}
	hvcC := synthHVC1Entry("hvc1", nil)[86:] // the entry's hvcC box
	for _, c := range []struct {
		declared string
		entry    []byte
		want     string
	}{
		{"dvh1", visual("dvh1", hvcC, dovi("dvcC", 5, 6)), "dvh1.05.06"},
		{"dvhe", visual("dvhe", hvcC, dovi("dvvC", 8, 10)), "dvhe.08.10"},
		{"av01", visual("av01", av1C(0, 8, false, 8)), "av01.0.08M.08"},
		{"av01", visual("av01", av1C(0, 13, true, 10)), "av01.0.13H.10"},
		{"av01", visual("av01", av1C(2, 9, false, 12)), "av01.2.09M.12"},
		{"ec-3", audio("ec-3", dashBox("dec3", []byte{0, 0, 0, 0, 0})), "ec-3"},
		{"ac-3", audio("ac-3", dashBox("dac3", []byte{0, 0, 0})), "ac-3"},
		{"", audio("fLaC", dashFullBox("dfLa", 0, 0, make([]byte, 38))), "fLaC"},
		{"bytevc1", synthHVC1Entry("hvc1", nil), "hvc1.1.6.L120.90"},
	} {
		init := makeSynthInit(1, 1024, 48000, 0, c.entry)
		if got := hlsCodec(c.declared, init); got != c.want {
			t.Errorf("%s: CODECS %q, want %q", c.entry[4:8], got, c.want)
		}
	}
}

// The Windows muxed fMP4 bridge refuses, when the stream opens, an audio track
// other than AAC, rather than playing the video silent.
func TestDASHMuxedBridgeRefusesNonAACAudio(t *testing.T) {
	t.Parallel()
	vFile, _, vInitR, vIdxR, _, _ := buildSynthDASHFiles()
	audioFile := func(entry []byte) []byte {
		init := makeSynthInit(2, 1024, 48000, 0, entry)
		seg := makeSynthFragment(2, 0, []synthSample{{dur: 48000, data: []byte{1, 2, 3}}, {dur: 48000, data: []byte{4, 5, 6}}})
		sidx := makeSynthSIDX(1, 48000, 0, 0, []struct{ size, dur uint32 }{{size: uint32(len(seg)), dur: 96000}})
		return append(append(init, sidx...), seg...)
	}
	eac3 := make([]byte, 28)
	binary.BigEndian.PutUint16(eac3[6:8], 1)
	binary.BigEndian.PutUint16(eac3[16:18], 2)
	binary.BigEndian.PutUint32(eac3[24:28], 48000<<16)
	eac3Entry := dashBox("ec-3", append(eac3, dashBox("dec3", []byte{0, 0, 0, 0, 0})...))
	cdn := newDASHTestCDN(t, map[string][]byte{"/v.m4s": vFile, "/a.m4s": audioFile(eac3Entry)})
	proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
	_, release, err := proxy.registerOptions(context.Background(), "", StreamOptions{Client: cdn.Client(), DASH: &DASHSource{
		Video:          DASHTrack{URLs: []string{cdn.URL + "/v.m4s"}, InitRange: vInitR, IndexRange: vIdxR, Codecs: "avc1.64001f"},
		Audio:          &DASHTrack{URLs: []string{cdn.URL + "/a.m4s"}, Codecs: "ec-3"},
		ForceMuxedFMP4: true,
	}}, true)
	if err == nil {
		release()
		t.Fatal("E-AC-3 audio: the muxed bridge opened")
	}
	if !strings.Contains(err.Error(), "E-AC-3") {
		t.Fatalf("E-AC-3 audio: error %q does not name it", err)
	}
}

type parsedMuxedInitTrack struct {
	trackID   uint32
	timescale uint32
	fourCC    string
}

func parseMuxedInitTracks(t *testing.T, initMP4 []byte) []parsedMuxedInitTrack {
	t.Helper()
	top, err := parseBoxes(initMP4, 0)
	if err != nil {
		t.Fatalf("parseBoxes(init.mp4): %v", err)
	}
	var moov *mp4Box
	for i := range top {
		if top[i].typ == fourCC("moov") {
			cp := top[i]
			moov = &cp
			break
		}
	}
	if moov == nil {
		t.Fatalf("init.mp4 missing moov")
	}
	kids, err := parseBoxes(moov.payload(initMP4, 0), moov.payloadOffset())
	if err != nil {
		t.Fatalf("parse moov children: %v", err)
	}
	var out []parsedMuxedInitTrack
	for _, b := range kids {
		if b.typ != fourCC("trak") {
			continue
		}
		tkids, err := parseBoxes(b.payload(initMP4, 0), b.payloadOffset())
		if err != nil {
			t.Fatalf("parse trak children: %v", err)
		}
		var tr parsedMuxedInitTrack
		for _, tb := range tkids {
			switch tb.typ {
			case fourCC("tkhd"):
				p := tb.payload(initMP4, 0)
				if len(p) >= 16 && p[0] == 0 {
					tr.trackID = binary.BigEndian.Uint32(p[12:16])
				}
			case fourCC("mdia"):
				mkids, err := parseBoxes(tb.payload(initMP4, 0), tb.payloadOffset())
				if err != nil {
					t.Fatalf("parse mdia children: %v", err)
				}
				for _, mb := range mkids {
					switch mb.typ {
					case fourCC("mdhd"):
						p := mb.payload(initMP4, 0)
						if len(p) >= 16 && p[0] == 0 {
							tr.timescale = binary.BigEndian.Uint32(p[12:16])
						}
					case fourCC("minf"):
						ents, _ := findInitStsdEntries(initMP4[b.offset:b.end()])
						if len(ents) > 0 {
							tr.fourCC = string(ents[0].typ[:])
						}
					}
				}
			}
		}
		out = append(out, tr)
	}
	return out
}

type parsedMuxedFrag struct {
	seqNum uint32
	vTFDT  uint64
	aTFDT  uint64
	video  []fMP4Sample
	audio  []fMP4Sample
}

func parseMuxedFragment(t *testing.T, frag []byte, vScale, aScale uint32) parsedMuxedFrag {
	t.Helper()
	boxes, err := parseBoxes(frag, 0)
	if err != nil {
		t.Fatalf("parseBoxes(fragment): %v", err)
	}
	if len(boxes) != 2 || boxes[0].typ != fourCC("moof") || boxes[1].typ != fourCC("mdat") {
		t.Fatalf("expected moof+mdat fragment, got %d boxes", len(boxes))
	}
	moof, mdat := boxes[0], boxes[1]
	kids, err := parseBoxes(moof.payload(frag, 0), moof.payloadOffset())
	if err != nil {
		t.Fatalf("parse moof children: %v", err)
	}
	var out parsedMuxedFrag
	for _, kb := range kids {
		switch kb.typ {
		case fourCC("mfhd"):
			p := kb.payload(frag, 0)
			if len(p) >= 8 {
				out.seqNum = binary.BigEndian.Uint32(p[4:8])
			}
		case fourCC("traf"):
			tkids, err := parseBoxes(kb.payload(frag, 0), kb.payloadOffset())
			if err != nil {
				t.Fatalf("parse traf children: %v", err)
			}
			var trackID uint32
			var tfdtVal uint64
			for _, tb := range tkids {
				switch tb.typ {
				case fourCC("tfhd"):
					p := tb.payload(frag, 0)
					if len(p) >= 8 {
						trackID = binary.BigEndian.Uint32(p[4:8])
					}
				case fourCC("tfdt"):
					p := tb.payload(frag, 0)
					if len(p) >= 12 && p[0] == 1 {
						tfdtVal = binary.BigEndian.Uint64(p[4:12])
					} else if len(p) >= 8 && p[0] == 0 {
						tfdtVal = uint64(binary.BigEndian.Uint32(p[4:8]))
					}
				}
			}
			switch trackID {
			case 1:
				out.vTFDT = tfdtVal
				out.video, err = parseDashTraf(frag, moof, kb, &mdat, &InitTrackMeta{Timescale: vScale})
				if err != nil {
					t.Fatalf("parseDashTraf(video): %v", err)
				}
			case 2:
				out.aTFDT = tfdtVal
				out.audio, err = parseDashTraf(frag, moof, kb, &mdat, &InitTrackMeta{Timescale: aScale})
				if err != nil {
					t.Fatalf("parseDashTraf(audio): %v", err)
				}
			default:
				t.Fatalf("unexpected trackID %d in muxed fragment", trackID)
			}
		}
	}
	return out
}

func TestBuildDASHMuxedInitRenamesHEV1ToHVC1WithoutMutatingInput(t *testing.T) {
	t.Parallel()
	vInit := makeSynthInit(1, 512, 16000, 0, synthHVC1Entry("hev1", nil))
	vInitCopy := bytes.Clone(vInit)
	aInit := makeSynthAudioInit(48000, 0)
	aInitCopy := bytes.Clone(aInit)

	vMeta, err := ParseInitTrack(vInit)
	if err != nil {
		t.Fatalf("ParseInitTrack(hev1): %v", err)
	}
	aMeta, err := ParseInitTrack(aInit)
	if err != nil {
		t.Fatalf("ParseInitTrack(audio): %v", err)
	}

	initMP4, err := buildDASHMuxedInit(vInit, vMeta, aInit, aMeta, 0, 0, 0)
	if err != nil {
		t.Fatalf("buildDASHMuxedInit: %v", err)
	}
	if !bytes.Equal(vInit, vInitCopy) {
		t.Fatalf("buildDASHMuxedInit mutated video init input bytes")
	}
	if !bytes.Equal(aInit, aInitCopy) {
		t.Fatalf("buildDASHMuxedInit mutated audio init input bytes")
	}

	tracks := parseMuxedInitTracks(t, initMP4)
	if len(tracks) != 2 || tracks[0].fourCC != "hvc1" || tracks[1].fourCC != "mp4a" {
		t.Fatalf("expected renamed hvc1 + mp4a tracks, got %+v", tracks)
	}
	if bytes.Contains(initMP4, []byte("hev1")) {
		t.Fatalf("init.mp4 still contains hev1 box type")
	}
}
