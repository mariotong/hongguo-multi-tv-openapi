package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flvTag is a tag of an FLV fixture, as a CDN sends it on.
type flvTag struct {
	ts     int64
	config bool // a sequence header or onMetaData, which a connection starts with
	raw    []byte
}

func flvTags(b []byte) (head []byte, tags []flvTag) {
	hs := int(binary.BigEndian.Uint32(b[5:9]))
	for p := hs + 4; p+11 <= len(b); {
		size := int(b[p+1])<<16 | int(b[p+2])<<8 | int(b[p+3])
		data := b[p+11 : p+11+size]
		var config bool
		switch b[p] & 0x1f {
		case flvTagScript:
			config = true
		case flvTagVideo:
			config = data[0]&0x80 != 0 && data[0]&0x0f == 0 || data[0]&0x80 == 0 && data[1] == 0
		case flvTagAudio:
			config = data[0]>>4 == 10 && data[1] == 0
		}
		ts := int64(uint32(b[p+7])<<24 | uint32(b[p+4])<<16 | uint32(b[p+5])<<8 | uint32(b[p+6]))
		tags = append(tags, flvTag{ts, config, b[p : p+11+size+4]})
		p += 11 + size + 4
	}
	return b[:hs+4], tags
}

// flvConn is what a CDN sends on a connection: the file's frames from from
// to to ms, those before from+burst at once, as its GOP cache, the rest as
// they play.
type flvConn struct{ from, to, burst int64 }

// cdnFLV serves file live, connection n as conns[n] says.
func cdnFLV(file []byte, conns ...flvConn) http.HandlerFunc {
	head, tags := flvTags(file)
	var n atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1)) - 1
		if i >= len(conns) {
			http.NotFound(w, r)
			return
		}
		c := conns[i]
		w.Header().Set("Content-Type", "video/x-flv")
		w.Write(head)
		for _, tag := range tags {
			if tag.config {
				w.Write(tag.raw)
			}
		}
		start := time.Now()
		for _, tag := range tags {
			if tag.config || tag.ts < c.from || tag.ts >= c.to {
				continue
			}
			if at := time.Duration(tag.ts-c.from-c.burst) * time.Millisecond; at > 0 {
				time.Sleep(time.Until(start.Add(at)))
			}
			if _, err := w.Write(tag.raw); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}
}

// frameTimes are a fixture's video frames, their DTS and PTS and whether a
// keyframe, and its audio frames' times, all in ms.
type frameTimes struct {
	vdts, vpts, adts []int64
	key              []bool
}

func readFrameTimes(t *testing.T, file []byte) frameTimes {
	t.Helper()
	d, err := openFLVReader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	var ft frameTimes
	for {
		f, err := d.next()
		if errors.Is(err, io.EOF) {
			return ft
		}
		if err != nil {
			t.Fatal(err)
		}
		if f.video {
			ft.vdts, ft.vpts, ft.key = append(ft.vdts, f.dts), append(ft.vpts, f.pts), append(ft.key, f.key)
		} else {
			ft.adts = append(ft.adts, f.dts)
		}
	}
}

// eachBox calls fn with each box in b, its type and payload.
func eachBox(b []byte, fn func(typ string, body []byte)) {
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b))
		if n < 8 || n > len(b) {
			return
		}
		fn(string(b[4:8]), b[8:n])
		b = b[n:]
	}
}

// fragSample is a sample as a fragment's trun has it.
type fragSample struct {
	dur  uint32
	sync bool
	cto  int32
}

// fragTrack is a track's run in a fragment.
type fragTrack struct {
	tfdt    int64
	samples []fragSample
}

// readFragment reads a moof's runs, by track ID.
func readFragment(t *testing.T, b []byte) map[uint32]fragTrack {
	t.Helper()
	runs := map[uint32]fragTrack{}
	eachBox(b, func(typ string, moof []byte) {
		if typ != "moof" {
			return
		}
		eachBox(moof, func(typ string, traf []byte) {
			if typ != "traf" {
				return
			}
			var id uint32
			var tr fragTrack
			var defFlags uint32
			eachBox(traf, func(typ string, p []byte) {
				flags := binary.BigEndian.Uint32(p) & 0xffffff
				switch typ {
				case "tfhd":
					id = binary.BigEndian.Uint32(p[4:])
					if flags&0x20 != 0 {
						defFlags = binary.BigEndian.Uint32(p[8:])
					}
				case "tfdt":
					tr.tfdt = int64(binary.BigEndian.Uint64(p[4:]))
				case "trun":
					n := int(binary.BigEndian.Uint32(p[4:]))
					p = p[8:]
					if flags&1 != 0 {
						p = p[4:]
					}
					for range n {
						s := fragSample{sync: defFlags == 0x02000000}
						if flags&0x100 != 0 {
							s.dur, p = binary.BigEndian.Uint32(p), p[4:]
						}
						if flags&0x200 != 0 {
							p = p[4:]
						}
						if flags&0x400 != 0 {
							s.sync, p = binary.BigEndian.Uint32(p) == 0x02000000, p[4:]
						}
						if flags&0x800 != 0 {
							s.cto, p = int32(binary.BigEndian.Uint32(p)), p[4:]
						}
						tr.samples = append(tr.samples, s)
					}
				}
			})
			runs[id] = tr
		})
	})
	return runs
}

// liveWatch is what a player polling a live FLV's playlist saw.
type liveWatch struct {
	first     string         // the first playlist
	playlists []string       // every one
	frags     map[int][]byte // each fragment it listed, by sequence
	inits     map[string][]byte
}

var (
	fragLine = regexp.MustCompile(`flv/(\d+)\.m4s`)
	mapLine  = regexp.MustCompile(`#EXT-X-MAP:URI="(flv/init\d+\.mp4)"`)
)

// watchLive opens file live through the proxy, as cdnFLV serves it to
// conns, and polls its playlist as a player does until done says so.
func watchLive(t *testing.T, file []byte, done func(w *liveWatch) bool, conns ...flvConn) *liveWatch {
	t.Helper()
	srv := httptest.NewServer(cdnFLV(file, conns...))
	t.Cleanup(srv.Close)
	pu, release, err := localProxy.register(context.Background(), srv.URL+"/live/room.flv", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	base := strings.TrimSuffix(pu, "stream.m3u8")
	w := &liveWatch{frags: map[int][]byte{}, inits: map[string][]byte{}}
	for deadline := time.Now().Add(20 * time.Second); !done(w); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never done; last playlist:\n%s", w.playlists[len(w.playlists)-1])
		}
		pl := string(get(t, pu))
		if w.first == "" {
			w.first = pl
		}
		w.playlists = append(w.playlists, pl)
		for _, m := range mapLine.FindAllStringSubmatch(pl, -1) {
			if w.inits[m[1]] == nil {
				w.inits[m[1]] = get(t, base+m[1])
			}
		}
		for _, m := range fragLine.FindAllStringSubmatch(pl, -1) {
			if seq, _ := strconv.Atoi(m[1]); w.frags[seq] == nil {
				w.frags[seq] = get(t, base+m[0])
			}
		}
	}
	return w
}

// samples are the video samples of the fragments seen, in order: their
// DTS, PTS and durations in 90 kHz, and whether each starts its fragment.
type videoRun struct {
	dts, pts []int64
	sync     []bool
	starts   []bool
}

func (w *liveWatch) video(t *testing.T) (run videoRun, audio []int64) {
	t.Helper()
	seqs := make([]int, 0, len(w.frags))
	for seq := range w.frags {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	for _, seq := range seqs {
		runs := readFragment(t, w.frags[seq])
		v := runs[1]
		if len(v.samples) == 0 {
			t.Fatalf("fragment %d has no video", seq)
		}
		at := v.tfdt
		for i, s := range v.samples {
			run.dts, run.pts = append(run.dts, at), append(run.pts, at+int64(s.cto))
			run.sync, run.starts = append(run.sync, s.sync), append(run.starts, i == 0)
			at += int64(s.dur)
		}
		if a, ok := runs[2]; ok {
			at := a.tfdt
			for _, s := range a.samples {
				audio = append(audio, at)
				at += int64(s.dur)
			}
		}
	}
	return run, audio
}

// A live FLV plays as HLS of fMP4 fragments of 0.4 s at most, each keyframe
// starting one, every frame timed as the FLV times it; its first playlist
// starts at the newest keyframe once the CDN's GOP cache ran out, and the
// playlists then slide over fragWindow fragments.
func TestLiveFLVFragments(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	for _, tc := range []struct {
		name, fourCC, config string
		file                 []byte
		size                 [2]uint16
	}{
		{"h264 b-frames aac", "avc1", "avcC", readFLVFixture(t, "avc_aac.flv"), [2]uint16{128, 72}},
		{"h264 mp3", "avc1", "avcC", readFLVFixture(t, "avc_mp3.flv"), [2]uint16{128, 72}},
		{"hevc aac", "hvc1", "hvcC", readFLVFixture(t, "hevc_aac.flv"), [2]uint16{128, 72}},
		{"hevc mp3", "hvc1", "hvcC", mixFLVVideoAudio(readFLVFixture(t, "hevc_aac.flv"), readFLVFixture(t, "avc_mp3.flv")), [2]uint16{128, 72}},
		{"hevc codec 12", "hvc1", "hvcC", rewriteFLV(readFLVFixture(t, "hevc_aac.flv"), legacyHEVC), [2]uint16{128, 72}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ft := readFrameTimes(t, tc.file)
			end := ft.vdts[len(ft.vdts)-1] + 40
			w := watchLive(t, tc.file, func(w *liveWatch) bool {
				run, _ := w.video(t)
				return len(run.dts) > 0 && run.dts[len(run.dts)-1] == ft.vdts[len(ft.vdts)-1]*90
			}, flvConn{0, end, 2000})

			if !strings.Contains(w.first, "#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n") || !strings.Contains(w.first, `#EXT-X-MAP:URI="flv/init0.mp4"`) {
				t.Fatalf("first playlist:\n%s", w.first)
			}
			init := w.inits["flv/init0.mp4"]
			wantBoxes := []string{"ftyp", tc.fourCC, tc.config, "mp4a", "esds", "trex"}
			if strings.Contains(tc.name, "mp3") {
				wantBoxes = []string{"ftyp", tc.fourCC, tc.config, ".mp3", "trex"}
			}
			for _, box := range wantBoxes {
				if !bytes.Contains(init, []byte(box)) {
					t.Fatalf("init.mp4 has no %s", box)
				}
			}
			at := bytes.Index(init, []byte(tc.fourCC)) + 4 + 24
			if got := [2]uint16{binary.BigEndian.Uint16(init[at:]), binary.BigEndian.Uint16(init[at+2:])}; got != tc.size {
				t.Fatalf("sample entry says %v, want %v", got, tc.size)
			}

			run, audio := w.video(t)
			// The earliest the first playlist may start: the GOP cache's
			// newest keyframe with fragStartBack after it, else its first.
			cached := ft.vdts[0]
			for i, dts := range ft.vdts {
				if ft.key[i] && dts <= 2000-fragStartBack {
					cached = dts
				}
			}
			start := slices.Index(ft.vdts, run.dts[0]/90)
			if start < 0 || !ft.key[start] || ft.vdts[start] < cached {
				t.Fatalf("first playlist starts at %d ms, not at a keyframe from %d ms on", run.dts[0]/90, cached)
			}
			var held float64
			for _, m := range regexp.MustCompile(`#EXTINF:([\d.]+)`).FindAllStringSubmatch(w.first, -1) {
				d, _ := strconv.ParseFloat(m[1], 64)
				held += d
			}
			if held*1000 < fragStartHold-1 {
				t.Fatalf("first playlist holds %.2fs, want %dms:\n%s", held, fragStartHold, w.first)
			}
			if got, want := len(run.dts), len(ft.vdts)-start; got != want {
				t.Fatalf("%d video frames from %d ms, want %d", got, ft.vdts[start], want)
			}
			bframes := false
			segStart := int64(0)
			for i := range run.dts {
				j := start + i
				if run.dts[i] != ft.vdts[j]*90 || run.pts[i] != ft.vpts[j]*90 || run.sync[i] != ft.key[j] {
					t.Fatalf("frame %d: dts %d pts %d sync %v, want %d %d %v", j, run.dts[i], run.pts[i], run.sync[i], ft.vdts[j]*90, ft.vpts[j]*90, ft.key[j])
				}
				if run.sync[i] && !run.starts[i] {
					t.Fatalf("keyframe at %d ms inside a fragment", ft.vdts[j])
				}
				if run.starts[i] {
					segStart = run.dts[i]
				} else if run.dts[i]-segStart >= fragTarget*90 {
					t.Fatalf("fragment from %d ms runs past %d ms", segStart/90, run.dts[i]/90)
				}
				bframes = bframes || run.pts[i] != run.dts[i]
			}
			if !bframes && tc.name == "h264 b-frames aac" {
				t.Fatal("no composition offsets: the fixture's B-frames are lost")
			}
			// Audio keeps to the FLV's clock, each frame within a ms of its
			// own time, the last as the first.
			rate := int64(44100)
			if len(audio) == 0 {
				t.Fatal("no audio")
			}
			for _, pos := range audio {
				ms := pos * 1000 / rate
				k, _ := slices.BinarySearch(ft.adts, ms)
				near := min(abs64(ms-ft.adts[min(k, len(ft.adts)-1)]), abs64(ms-ft.adts[max(k-1, 0)]))
				if near > 1 {
					t.Fatalf("audio at %d ms is %d ms off its frame", ms, near)
				}
			}

			mediaSeq := regexp.MustCompile(`#EXT-X-MEDIA-SEQUENCE:(\d+)`)
			last, full := -1, false
			for _, pl := range w.playlists {
				seq, _ := strconv.Atoi(mediaSeq.FindStringSubmatch(pl)[1])
				n := len(fragLine.FindAllString(pl, -1))
				if seq < last || n > fragWindow {
					t.Fatalf("playlist after sequence %d:\n%s", last, pl)
				}
				last, full = seq, full || n == fragWindow
			}
			if len(run.dts)/10 > fragWindow && !full {
				t.Fatal("the window never filled")
			}
		})
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// Where a live FLV breaks, it is opened again: the CDN sends its GOP cache
// first, frames already out, which are left out; the timeline goes on after
// a discontinuity, as the stream's clock does.
func TestLiveFLVReconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	file := readFLVFixture(t, "avc_aac.flv")
	w := watchLive(t, file, func(w *liveWatch) bool {
		run, _ := w.video(t)
		return len(run.dts) > 0 && run.dts[len(run.dts)-1] >= 6000*90
	}, flvConn{0, 5000, 2000}, flvConn{3000, 8000, 2000})

	run, _ := w.video(t)
	for i := 1; i < len(run.dts); i++ {
		if run.dts[i] <= run.dts[i-1] {
			t.Fatalf("DTS %d after %d: frames sent again", run.dts[i], run.dts[i-1])
		}
		if gap := run.dts[i] - run.dts[i-1]; gap != 40*90 {
			t.Fatalf("a gap of %d ms at %d ms", gap/90, run.dts[i]/90)
		}
	}
	var disc string
	for _, pl := range w.playlists {
		if strings.Contains(pl, "#EXT-X-DISCONTINUITY\n") {
			disc = pl
			break
		}
	}
	if disc == "" || len(w.inits) != 1 {
		t.Fatalf("no discontinuity, or %d inits:\n%s", len(w.inits), w.playlists[len(w.playlists)-1])
	}
	after := regexp.MustCompile(`#EXT-X-DISCONTINUITY\n#EXTINF:[\d.]+,\nflv/(\d+)\.m4s`).FindStringSubmatch(disc)
	seq, _ := strconv.Atoi(after[1])
	if v := readFragment(t, w.frags[seq])[1]; v.tfdt != 5000*90 || !v.samples[0].sync {
		t.Fatalf("after the break: tfdt %d sync %v, want the keyframe at 5000 ms", v.tfdt/90, v.samples[0].sync)
	}
}

// Late-arriving audio (past the initial 1 s probe window) switches to a new
// init.mp4 with audio rather than staying silent for the whole session.
func TestLiveFLVLateAudio(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	file := readFLVFixture(t, "avc_mp3.flv")
	head, tags := flvTags(file)
	var late []byte
	late = append(late, head...)
	for _, tg := range tags {
		if tg.raw[0]&0x1f == flvTagAudio && tg.ts < 1500 {
			continue
		}
		late = append(late, tg.raw...)
	}
	w := watchLive(t, late, func(w *liveWatch) bool {
		_, audio := w.video(t)
		return len(audio) > 0 && len(w.inits) >= 2
	}, flvConn{0, 4000, 1500})
	if len(w.inits) < 2 {
		t.Fatalf("expected init1.mp4 for late audio, got %d inits", len(w.inits))
	}
	if _, audio := w.video(t); len(audio) == 0 {
		t.Fatal("late audio was dropped")
	}
}

func TestParseMP3FrameHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		hdr      []byte
		wantOK   bool
		wantOTI  byte
		wantSR   uint32
		wantCh   uint16
		wantSPF  uint32
		wantLen  int
		wantRate uint32
	}{
		{
			// MPEG-1 (ver=3), Layer III (layer=1), 128 kbps (brIdx=9), 44100 Hz (srIdx=0), pad=0, stereo (chMode=0)
			name:   "mpeg1_l3_44100_128k_stereo",
			hdr:    []byte{0xFF, 0xFB, 0x90, 0x00},
			wantOK: true, wantOTI: 0x6B, wantSR: 44100, wantCh: 2, wantSPF: 1152, wantLen: 417, wantRate: 128000,
		},
		{
			// MPEG-1 (ver=3), Layer III (layer=1), 192 kbps (brIdx=11), 48000 Hz (srIdx=1), pad=1, mono (chMode=3)
			name:   "mpeg1_l3_48000_192k_mono_pad",
			hdr:    []byte{0xFF, 0xFB, 0xB6, 0xC0},
			wantOK: true, wantOTI: 0x6B, wantSR: 48000, wantCh: 1, wantSPF: 1152, wantLen: 577, wantRate: 192000,
		},
		{
			// MPEG-2 (ver=2), Layer III (layer=1), 64 kbps (brIdx=8), 22050 Hz (srIdx=0), pad=0, mono (chMode=3)
			name:   "mpeg2_l3_22050_64k_mono",
			hdr:    []byte{0xFF, 0xF3, 0x80, 0xC0},
			wantOK: true, wantOTI: 0x69, wantSR: 22050, wantCh: 1, wantSPF: 576, wantLen: 208, wantRate: 64000,
		},
		{
			// MPEG-1 (ver=3), Layer II (layer=2), 192 kbps (brIdx=10), 48000 Hz (srIdx=1), pad=0, stereo (chMode=0)
			name:   "mpeg1_l2_48000_192k_stereo",
			hdr:    []byte{0xFF, 0xFD, 0xA4, 0x00},
			wantOK: true, wantOTI: 0x6B, wantSR: 48000, wantCh: 2, wantSPF: 1152, wantLen: 576, wantRate: 192000,
		},
		{
			name: "invalid_sync", hdr: []byte{0x00, 0xFB, 0x90, 0x00}, wantOK: false,
		},
		{
			name: "reserved_version", hdr: []byte{0xFF, 0xEB, 0x90, 0x00}, wantOK: false,
		},
		{
			name: "invalid_bitrate", hdr: []byte{0xFF, 0xFB, 0xF0, 0x00}, wantOK: false,
		},
		{
			name: "truncated", hdr: []byte{0xFF, 0xFB, 0x90}, wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, n, ok := parseMP3FrameHeader(tc.hdr)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v, want %v (cfg=%+v len=%d)", ok, tc.wantOK, cfg, n)
			}
			if !ok {
				return
			}
			if cfg.objectTypeIndication != tc.wantOTI || cfg.sampleRate != tc.wantSR || cfg.channels != tc.wantCh || cfg.samplesPerFrame != tc.wantSPF || n != tc.wantLen || cfg.bitrate != tc.wantRate {
				t.Fatalf("got cfg=%+v len=%d, want oti=0x%02X sr=%d ch=%d spf=%d len=%d br=%d",
					cfg, n, tc.wantOTI, tc.wantSR, tc.wantCh, tc.wantSPF, tc.wantLen, tc.wantRate)
			}
		})
	}
}
