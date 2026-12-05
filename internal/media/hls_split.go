package media

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// splitAudioSupported tells whether StreamOptions.SplitAudio does anything:
// on Windows, Media Foundation stalls the picture 150–400 ms each time a
// video with sound changes speed, and not one without (#26), so a MyTV
// video plays its picture from segments the proxy took the sound out of,
// and its sound from audio.ts, through mygo/audio (split_windows.go).
var splitAudioSupported = runtime.GOOS == "windows"

type splitState int

const (
	splitPending splitState = iota // no media playlist seen yet
	splitOn                        // segments are served without sound
	splitOff                       // the stream is not one to split: as it is
)

// hlsSplit is a VOD HLS stream of MPEG-TS segments played as two: the
// player's segments without their sound, and audio.ts, the segments from
// one on, whole, one after another, for the sound alone.
type hlsSplit struct {
	ctx context.Context // the route's: what fetches segments lives as long

	mu     sync.Mutex
	state  splitState
	segs   []string        // the segments' upstream URLs
	starts []time.Duration // where each begins, by the playlist's EXTINFs
	total  time.Duration
	// checked tells the first segment showed sound the split plays: else
	// it turned the split off.
	checked bool

	// The segments fetched last, for both the picture and the sound, so
	// that each is fetched once.
	cache []*splitSeg
	// playhead is where the picture is: audio.ts fetches no further than
	// splitAhead past it.
	playhead time.Duration
	// lead is, of segments audio.ts began at, how much later the picture
	// begins in it than the sound.
	lead map[int]time.Duration
}

type splitSeg struct {
	url  string
	done chan struct{}
	data []byte
	err  error
}

const (
	splitAhead = 20 * time.Second
	splitKeep  = 8 // segments cached
)

func (s *hlsSplit) current() splitState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// observe takes the first media playlist the player loads: a stream of
// plain TS segments turns the split on, any other off.
func (s *hlsSplit) observe(text string, base *url.URL) {
	if !strings.Contains(text, "#EXTINF") {
		return // a master playlist: its variant comes next
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != splitPending {
		return
	}
	s.state = splitOff
	if !strings.Contains(text, "#EXT-X-ENDLIST") && !strings.Contains(text, "#EXT-X-PLAYLIST-TYPE:VOD") {
		return
	}
	var segs []string
	var starts []time.Duration
	var at, dur time.Duration
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || f < 0 {
				return
			}
			dur = time.Duration(f * float64(time.Second))
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			if !strings.Contains(line, "METHOD=NONE") {
				return // MF decrypts what we would have to cut
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"), strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			return // fMP4 or parts of one file
		case strings.HasPrefix(line, "#"):
		default:
			ref, err := url.Parse(line)
			if err != nil {
				return
			}
			abs := base.ResolveReference(ref).String()
			if urlExt(abs, ".ts") != ".ts" {
				return
			}
			segs = append(segs, abs)
			starts = append(starts, at)
			at += dur
		}
	}
	if len(segs) == 0 {
		return
	}
	s.segs, s.starts, s.total, s.state = segs, starts, at, splitOn
}

// master keeps of a master playlist only its variant of the most bits per
// second: Media Foundation, switching variants without sound, moves its
// clock back a segment's length, which with sound it does not. Sound in
// renditions of their own turns the split off.
func (s *hlsSplit) master(text string) string {
	if !strings.Contains(text, "#EXT-X-STREAM-INF") {
		return text
	}
	lines := strings.Split(text, "\n")
	best, bestBW := -1, -1
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") && strings.Contains(line, "TYPE=AUDIO") && strings.Contains(line, "URI=") {
			s.mu.Lock()
			if s.state == splitPending {
				s.state = splitOff
			}
			s.mu.Unlock()
			return text
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			bw := 0
			if m := streamInfBandwidth.FindStringSubmatch(line); m != nil {
				bw, _ = strconv.Atoi(m[1])
			}
			if bw > bestBW {
				best, bestBW = i, bw
			}
		}
	}
	var out []string
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF") {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") && i != best {
			// and its URI, the next line that is not a tag
			for i+1 < len(lines) && (strings.TrimSpace(lines[i+1]) == "" || strings.HasPrefix(strings.TrimSpace(lines[i+1]), "#")) {
				i++
			}
			i++
			continue
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

var streamInfBandwidth = regexp.MustCompile(`[:,]BANDWIDTH=(\d+)`)

// locate returns the segment t is in and where it begins.
func (s *hlsSplit) locate(t time.Duration) (int, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := 0
	for i+1 < len(s.starts) && s.starts[i+1] <= t {
		i++
	}
	if i >= len(s.starts) {
		return 0, 0
	}
	return i, s.starts[i]
}

func (s *hlsSplit) length() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// accept checks, of the first segment the split serves, that its sound is
// what audio.ts plays (AAC or MPEG audio), turning the split off if not, and
// reports whether it is on.
func (s *hlsSplit) accept(ts []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checked && s.state == splitOn {
		s.checked = true
		if _, ok := tsStreams(ts, isSplitSoundType); !ok {
			s.state = splitOff
			VideoDiagf("split off: no sound it plays")
		}
	}
	return s.state == splitOn
}

// segment returns the bare TS of the segment at url, fetched once for the
// picture and the sound.
func (s *hlsSplit) segment(url string, fetchTS func(context.Context, string) ([]byte, error)) ([]byte, error) {
	s.mu.Lock()
	for _, c := range s.cache {
		if c.url == url {
			s.mu.Unlock()
			<-c.done
			return c.data, c.err
		}
	}
	c := &splitSeg{url: url, done: make(chan struct{})}
	s.cache = append(s.cache, c)
	if len(s.cache) > splitKeep {
		s.cache = s.cache[1:]
	}
	s.mu.Unlock()
	VideoDiagf("split fetch %s", url)
	c.data, c.err = fetchTS(s.ctx, url)
	if c.err != nil && s.ctx.Err() == nil {
		c.data, c.err = fetchTS(s.ctx, url) // once more
	}
	close(c.done)
	if c.err != nil {
		s.mu.Lock()
		for i, e := range s.cache {
			if e == c {
				s.cache = append(s.cache[:i], s.cache[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}
	return c.data, c.err
}

func (s *hlsSplit) setPlayhead(t time.Duration) {
	s.mu.Lock()
	s.playhead = t
	s.mu.Unlock()
}

// waitFor waits until segment i is due: within splitAhead of the playhead.
func (s *hlsSplit) waitFor(ctx context.Context, i int) error {
	for {
		s.mu.Lock()
		due := s.starts[i] <= s.playhead+splitAhead
		s.mu.Unlock()
		if due {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// leadOf returns the lead of segment i, once audio.ts began there.
func (s *hlsSplit) leadOf(i int) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lead[i]
}

// bareTS is the MPEG-TS in a segment as fetched: gunzipped, and without
// the image some sites disguise it behind; nil when it is no TS.
func bareTS(data []byte) []byte {
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b, 0x08}) {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		if data, err = io.ReadAll(io.LimitReader(zr, maxTSSegmentSize+1)); err != nil || len(data) > maxTSSegmentSize {
			return nil
		}
	}
	off := tsStart(data[:min(len(data), tsDisguisePeek)])
	if off < 0 {
		return nil
	}
	return data[off:]
}

// fetchTS fetches a segment of route whole, as bare TS.
func (route *proxyRoute) fetchTS(ctx context.Context, target string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	route.applyHeaders(req.Header, req.URL)
	resp, err := fetch(route.client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("media: segment HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTSSegmentSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxTSSegmentSize {
		return nil, fmt.Errorf("media: segment over %d bytes", maxTSSegmentSize)
	}
	ts := bareTS(data)
	if ts == nil {
		return nil, fmt.Errorf("media: segment is not MPEG-TS")
	}
	return ts, nil
}

// serveSplitAudio serves audio.ts?from=i: the segments from i on, whole,
// one after another, as one stream of unknown length, no further ahead of
// the picture than splitAhead.
func (route *proxyRoute) serveSplitAudio(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	s := route.split
	s.mu.Lock()
	segs := s.segs
	s.mu.Unlock()
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	if s.current() != splitOn || from < 0 || from >= len(segs) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	flusher, _ := w.(http.Flusher)
	for i := from; i < len(segs); i++ {
		if i > from && s.waitFor(ctx, i) != nil {
			return
		}
		ts, err := s.segment(segs[i], route.fetchTS)
		if err == nil && !s.accept(ts) {
			err = fmt.Errorf("media: no sound to split")
		}
		if err != nil {
			VideoDiagf("split audio: %v", err)
			if i == from {
				http.Error(w, err.Error(), http.StatusBadGateway)
			}
			return
		}
		if i == from {
			lead := time.Duration(0)
			if v, a, ok := segmentPTS(ts); ok {
				lead = time.Duration((v - a) * int64(time.Second) / 90000)
			}
			s.mu.Lock()
			if s.lead == nil {
				s.lead = map[int]time.Duration{}
			}
			s.lead[i] = lead
			s.mu.Unlock()
			VideoDiagf("split audio from segment %d, picture %v after sound", i, lead)
			w.WriteHeader(http.StatusOK)
		}
		if _, err := w.Write(stripTS(ts, true)); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// segmentPTS returns the earliest PTS, in 90 kHz ticks, of a segment's
// first video stream and of its sound.
func segmentPTS(ts []byte) (video, sound int64, ok bool) {
	vs, _ := tsStreams(ts, isVideoStreamType)
	as, _ := tsStreams(ts, isSplitSoundType)
	if len(vs) == 0 || len(as) == 0 {
		return 0, 0, false
	}
	video, sound = -1, -1
	for i := 0; i+tsPacketSize <= len(ts); i += tsPacketSize {
		pkt := ts[i : i+tsPacketSize]
		pid := binary.BigEndian.Uint16(pkt[1:3]) & 0x1FFF
		if pkt[0] != 0x47 || pkt[1]&0x40 == 0 || pid != vs[0] && pid != as[0] {
			continue
		}
		payload, has := tsPayload(pkt)
		if !has {
			continue
		}
		pts, _, _, ok := parsePES(payload)
		if !ok || payload[7]>>6 < 2 {
			continue // no PTS
		}
		if pid == vs[0] && (video < 0 || pts < video) {
			video = pts
		} else if pid == as[0] && (sound < 0 || pts < sound) {
			sound = pts
		}
	}
	return video, sound, video >= 0 && sound >= 0
}

// isVideoStreamType tells a stream type of the PMT that carries pictures.
func isVideoStreamType(t byte) bool {
	switch t {
	case 0x01, 0x02, 0x10, 0x1B, 0x20, 0x24, 0x42, 0xD1, 0xEA:
		return true
	}
	return false
}

// isSplitSoundType tells a stream type of sound audio.ts plays: MPEG-1 and
// -2 audio, and AAC in ADTS.
func isSplitSoundType(t byte) bool { return t == 0x03 || t == 0x04 || t == 0x0F }

// tsStreams returns the PIDs of the streams of keep's types the segment's
// first PMT lists.
func tsStreams(ts []byte, keep func(byte) bool) ([]uint16, bool) {
	pmtPID := -1
	for i := 0; i+tsPacketSize <= len(ts); i += tsPacketSize {
		pkt := ts[i : i+tsPacketSize]
		if pkt[0] != 0x47 {
			continue
		}
		pid := int(binary.BigEndian.Uint16(pkt[1:3]) & 0x1FFF)
		if pid == 0 && pmtPID < 0 {
			if payload, ok := tsPayload(pkt); ok {
				if p := parsePAT(payload, pkt[1]&0x40 != 0); p != 0 {
					pmtPID = int(p)
				}
			}
		} else if pid == pmtPID {
			if _, kept, _, ok := filterPMT(pkt, keep); ok {
				return kept, true
			}
		}
	}
	return nil, false
}

// stripTS retains either the sound or the pictures and the program clock.
func stripTS(ts []byte, audioOnly bool) []byte {
	ts = ts[:len(ts)-len(ts)%tsPacketSize]
	pmtPID := -1
	for i := 0; i+tsPacketSize <= len(ts); i += tsPacketSize {
		pkt := ts[i : i+tsPacketSize]
		if pkt[0] != 0x47 || binary.BigEndian.Uint16(pkt[1:3])&0x1FFF != 0 {
			continue
		}
		if payload, ok := tsPayload(pkt); ok {
			if pid := parsePAT(payload, pkt[1]&0x40 != 0); pid != 0 {
				pmtPID = int(pid)
				break
			}
		}
	}
	if pmtPID < 0 {
		return ts
	}
	var pids [8192 / 64]uint64
	pids[0] = 1 // PAT
	pcrPID := uint16(0x1FFF)
	capacity, keep := len(ts), isVideoStreamType
	if audioOnly {
		keep = isSplitSoundType
		capacity = min(len(ts), max(96<<10, len(ts)/4))
	}
	out := make([]byte, 0, capacity)
	for i := 0; i+tsPacketSize <= len(ts); i += tsPacketSize {
		pkt := ts[i : i+tsPacketSize]
		if pkt[0] != 0x47 {
			continue
		}
		pid := binary.BigEndian.Uint16(pkt[1:3]) & 0x1FFF
		switch {
		case pid == uint16(pmtPID):
			p, kept, pcr, ok := filterPMT(pkt, keep)
			if ok {
				for _, v := range kept {
					pids[v/64] |= uint64(1) << (v % 64)
				}
				pcrPID = pcr
				pkt = p
			}
			out = append(out, pkt...)
		case pids[pid/64]&(uint64(1)<<(pid%64)) != 0:
			out = append(out, pkt...)
		case pid == pcrPID:
			out = appendPCROnly(out, pkt)
		}
	}
	return out
}

// tsPayload is a packet's payload, after its adaptation field.
func tsPayload(pkt []byte) ([]byte, bool) {
	afc := (pkt[3] >> 4) & 3
	off := 4
	if afc == 2 || afc == 0 {
		return nil, false
	}
	if afc == 3 {
		off += 1 + int(pkt[4])
	}
	if off >= len(pkt) {
		return nil, false
	}
	return pkt[off:], true
}

// filterPMT rewrites a packet that starts a PMT section to list only the
// program's streams of keep's types, returning them and the PCR PID.
func filterPMT(pkt []byte, keep func(byte) bool) ([]byte, []uint16, uint16, bool) {
	if pkt[1]&0x40 == 0 {
		return nil, nil, 0, false
	}
	payload, ok := tsPayload(pkt)
	if !ok || len(payload) < 1 {
		return nil, nil, 0, false
	}
	head := len(pkt) - len(payload) + 1 + int(payload[0]) // where the section starts
	if head+12 > len(pkt) || pkt[head] != 0x02 {
		return nil, nil, 0, false
	}
	sec := pkt[head:]
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	if 3+secLen > len(sec) || secLen < 13 {
		return nil, nil, 0, false // a section over more than one packet
	}
	pcr := binary.BigEndian.Uint16(sec[8:10]) & 0x1FFF
	infoLen := int(sec[10]&0x0F)<<8 | int(sec[11])
	end := 3 + secLen - 4
	if 12+infoLen > end {
		return nil, nil, 0, false
	}
	body := append([]byte(nil), sec[:12+infoLen]...)
	var kept []uint16
	for off := 12 + infoLen; off+5 <= end; {
		esLen := int(sec[off+3]&0x0F)<<8 | int(sec[off+4])
		if off+5+esLen > end {
			return nil, nil, 0, false
		}
		if keep(sec[off]) {
			kept = append(kept, binary.BigEndian.Uint16(sec[off+1:off+3])&0x1FFF)
			body = append(body, sec[off:off+5+esLen]...)
		}
		off += 5 + esLen
	}
	if len(kept) == 0 {
		return nil, nil, 0, false
	}
	n := len(body) - 3 + 4
	body[1] = body[1]&0xF0 | byte(n>>8)&0x0F
	body[2] = byte(n)
	body = binary.BigEndian.AppendUint32(body, mpegTSCRC32(body))
	out := make([]byte, tsPacketSize)
	copy(out, pkt[:head])
	copy(out[head:], body)
	for i := head + len(body); i < tsPacketSize; i++ {
		out[i] = 0xFF
	}
	return out, kept, pcr, true
}

// appendPCROnly retains the adaptation field of packets carrying a PCR.
func appendPCROnly(out, pkt []byte) []byte {
	afc := (pkt[3] >> 4) & 3
	if afc != 2 && afc != 3 || pkt[4] == 0 || pkt[5]&0x10 == 0 {
		return out
	}
	start := len(out)
	out = append(out, pkt...)
	out[start+3] = pkt[3]&0xCF | 0x20 // adaptation field only
	out[start+4] = 183
	for i := start + 5 + min(int(pkt[4]), 183); i < len(out); i++ {
		out[i] = 0xFF
	}
	return out
}
