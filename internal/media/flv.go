package media

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FLV, which live rooms and older sites serve, plays in neither Media
// Foundation nor AVPlayer. The proxy serves it as HLS of MPEG-TS segments, cut
// at keyframes and muxed as the DASH bridge muxes (dash_ts.go), which both
// play: a live FLV as a window of segments that slides as the stream goes
// on, an FLV file as all its segments, each fetched by range when asked for.
// A live FLV with AAC or no audio goes as short fMP4 fragments instead,
// which play nearer its edge (flv_fmp4.go).

const (
	flvTagAudio  = 8
	flvTagVideo  = 9
	flvTagScript = 18

	flvLiveTarget = 2000 // ms: a live segment ends at the first keyframe past it
	flvVODTarget  = 4000 // ms: as flvLiveTarget, for a file
	flvLiveWindow = 8    // segments a live stream keeps
	flvMaxTag     = 16 << 20
	flvVODCache   = 3 // segments of a file kept muxed, for a player asking twice
)

// isFLVURL reports whether rawURL names an FLV, for AVFoundation, which
// plays what it fetches itself unless the proxy is to serve it.
func isFLVURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(path.Ext(u.Path), ".flv")
}

func isFLVHeader(b []byte) bool {
	return len(b) >= 9 && b[0] == 'F' && b[1] == 'L' && b[2] == 'V' && b[3] == 1
}

// flvFrame is one access unit of an FLV, its times in ms.
type flvFrame struct {
	video, key bool
	dts, pts   int64
	data       []byte
	pos        int64 // where its tag starts in the file
}

// flvMeta is what an FLV's onMetaData tells: its length and, as tools that
// make files seekable write it, where its keyframes are.
type flvMeta struct {
	duration float64 // s
	keyTimes []float64
	keyPos   []int64
}

// flvReader reads an FLV's tags in order: their configs into video and audio,
// the onMetaData into meta, and their frames out of next.
type flvReader struct {
	r            io.Reader
	pos          int64 // where the next tag starts
	video, audio *InitTrackMeta
	meta         flvMeta
	hdr          [11]byte
}

// frameReader is what a live stream's frames are read from: an FLV's tags,
// or an MPEG-TS's packets (ts_live.go).
type frameReader interface {
	next() (flvFrame, error)
	// tracks are the configs of the frames next returned last.
	tracks() (video, audio *InitTrackMeta)
}

func (d *flvReader) tracks() (video, audio *InitTrackMeta) { return d.video, d.audio }

// openFLVReader starts reading an FLV, its header first.
func openFLVReader(r io.Reader) (frameReader, error) {
	d := &flvReader{r: r}
	return d, d.readHeader()
}

func (d *flvReader) readHeader() error {
	var h [9]byte
	if _, err := io.ReadFull(d.r, h[:]); err != nil {
		return err
	}
	if !isFLVHeader(h[:]) {
		return errors.New("media: not an FLV stream")
	}
	size := int64(binary.BigEndian.Uint32(h[5:9]))
	if size < 9 || size > 1<<16 {
		return errors.New("media: invalid FLV header")
	}
	if _, err := io.CopyN(io.Discard, d.r, size-9+4); err != nil { // and PreviousTagSize0
		return err
	}
	d.pos = size + 4
	return nil
}

// next returns the next frame, io.EOF where the stream ends between tags.
func (d *flvReader) next() (flvFrame, error) {
	for {
		if _, err := io.ReadFull(d.r, d.hdr[:]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return flvFrame{}, io.EOF // a cut-off last tag
			}
			return flvFrame{}, err
		}
		h := d.hdr
		if h[0]&0x20 != 0 {
			return flvFrame{}, fmt.Errorf("%w: FLV is encrypted", ErrNeedsExternalPlayer)
		}
		kind := h[0] & 0x1f
		size := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
		if kind != flvTagAudio && kind != flvTagVideo && kind != flvTagScript || size > flvMaxTag {
			return flvFrame{}, fmt.Errorf("media: invalid FLV tag at %d", d.pos)
		}
		ts := int64(uint32(h[7])<<24 | uint32(h[4])<<16 | uint32(h[5])<<8 | uint32(h[6]))
		data := make([]byte, size+4) // and its PreviousTagSize
		if n, err := io.ReadFull(d.r, data); err != nil && n < size {
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				return flvFrame{}, io.EOF
			}
			return flvFrame{}, err
		}
		data = data[:size]
		at := d.pos
		d.pos += 11 + int64(size) + 4
		var (
			f   flvFrame
			ok  bool
			err error
		)
		switch kind {
		case flvTagScript:
			if d.meta.duration == 0 && d.meta.keyPos == nil {
				d.meta = parseFLVMeta(data)
			}
		case flvTagVideo:
			f, ok, err = d.videoTag(data, ts)
		case flvTagAudio:
			f, ok, err = d.audioTag(data, ts)
		}
		if err != nil {
			return flvFrame{}, err
		}
		if ok {
			f.pos = at
			return f, nil
		}
	}
}

// videoTag reads a video tag: H.264 or HEVC, as legacy FLV (codec 7, and 12
// as Chinese CDNs mark HEVC) or Enhanced RTMP has it.
func (d *flvReader) videoTag(data []byte, ts int64) (flvFrame, bool, error) {
	if len(data) < 5 {
		return flvFrame{}, false, nil
	}
	var (
		frameType, packet byte
		codec             string
		cts               int64
		body              []byte
	)
	if data[0]&0x80 != 0 { // Enhanced RTMP: a FourCC for the codec
		frameType, packet = (data[0]>>4)&7, data[0]&0x0f
		switch string(data[1:5]) {
		case "avc1":
			codec = "avc"
		case "hvc1":
			codec = "hevc"
		default:
			return flvFrame{}, false, fmt.Errorf("%w: FLV video is %s", ErrNeedsExternalPlayer, strings.TrimSpace(string(data[1:5])))
		}
		body = data[5:]
		switch packet {
		case 0: // SequenceStart
		case 1: // CodedFrames
			if len(body) < 3 {
				return flvFrame{}, false, nil
			}
			cts, body, packet = si24(body), body[3:], 1
		case 3: // CodedFramesX: no composition time
			packet = 1
		default: // SequenceEnd, Metadata, MPEG-2 TS start, multitrack
			return flvFrame{}, false, nil
		}
	} else {
		frameType = data[0] >> 4
		switch data[0] & 0x0f {
		case 7:
			codec = "avc"
		case 12:
			codec = "hevc"
		default:
			name := flvVideoCodecs[data[0]&0x0f]
			if name == "" {
				name = "codec " + strconv.Itoa(int(data[0]&0x0f))
			}
			return flvFrame{}, false, fmt.Errorf("%w: FLV video is %s", ErrNeedsExternalPlayer, name)
		}
		packet, cts, body = data[1], si24(data[2:5]), data[5:]
	}
	if frameType == 5 { // a command, no picture
		return flvFrame{}, false, nil
	}
	switch packet {
	case 0:
		meta := &InitTrackMeta{Timescale: 1000}
		parse := parseAVCC
		if codec == "hevc" {
			parse = parseHVCC
		}
		if err := parse(body, meta); err != nil {
			return flvFrame{}, false, err
		}
		d.video = meta
		return flvFrame{}, false, nil
	case 1:
		if d.video == nil || d.video.Codec != codec || len(body) == 0 {
			return flvFrame{}, false, nil
		}
		return flvFrame{video: true, key: frameType == 1, dts: ts, pts: ts + cts, data: body}, true, nil
	}
	return flvFrame{}, false, nil
}

var flvVideoCodecs = map[byte]string{2: "Sorenson H.263", 3: "Screen Video", 4: "VP6", 5: "VP6 with alpha", 6: "Screen Video 2"}

// audioTag reads an audio tag: AAC, or MP3, which old files carry.
func (d *flvReader) audioTag(data []byte, ts int64) (flvFrame, bool, error) {
	if len(data) < 2 {
		return flvFrame{}, false, nil
	}
	switch format := data[0] >> 4; format {
	case 10:
		if data[1] == 0 {
			meta := &InitTrackMeta{Timescale: 1000}
			if err := parseASC(data[2:], meta); err != nil {
				return flvFrame{}, false, err
			}
			d.audio = meta
			return flvFrame{}, false, nil
		}
		if d.audio == nil || d.audio.Codec != "aac" {
			return flvFrame{}, false, nil
		}
		return flvFrame{dts: ts, pts: ts, data: data[2:]}, true, nil
	case 2, 14:
		if d.audio == nil {
			meta := &InitTrackMeta{Timescale: 1000, Codec: "mp3"}
			if cfg, _, ok := parseMP3FrameHeader(data[1:]); ok {
				meta.AudioObjectType = cfg.objectTypeIndication
				meta.ChannelConfig = uint8(cfg.channels)
				meta.SampleRate = cfg.sampleRate
				meta.SamplesPerFrame = cfg.samplesPerFrame
			}
			d.audio = meta
		}
		return flvFrame{dts: ts, pts: ts, data: data[1:]}, true, nil
	default:
		name := flvAudioCodecs[format]
		if name == "" {
			name = "format " + strconv.Itoa(int(format))
		}
		return flvFrame{}, false, fmt.Errorf("%w: FLV audio is %s", ErrNeedsExternalPlayer, name)
	}
}

var flvAudioCodecs = map[byte]string{0: "PCM", 1: "ADPCM", 3: "PCM", 4: "Nellymoser", 5: "Nellymoser", 6: "Nellymoser", 7: "G.711", 8: "G.711", 9: "an Enhanced RTMP codec", 11: "Speex"}

func si24(b []byte) int64 {
	v := int64(b[0])<<16 | int64(b[1])<<8 | int64(b[2])
	if v&0x800000 != 0 {
		v -= 1 << 24
	}
	return v
}

// parseFLVMeta reads an onMetaData script tag; what it cannot read stays
// zero.
func parseFLVMeta(data []byte) flvMeta {
	a := amf0{b: data}
	if name, _ := a.value(0).(string); name != "onMetaData" {
		return flvMeta{}
	}
	props, _ := a.value(0).(map[string]any)
	var m flvMeta
	m.duration, _ = props["duration"].(float64)
	kf, _ := props["keyframes"].(map[string]any)
	times, _ := kf["times"].([]any)
	poss, _ := kf["filepositions"].([]any)
	if len(times) == 0 || len(times) != len(poss) {
		return m
	}
	for i := range times {
		t, ok1 := times[i].(float64)
		p, ok2 := poss[i].(float64)
		if !ok1 || !ok2 {
			return flvMeta{duration: m.duration}
		}
		m.keyTimes = append(m.keyTimes, t)
		m.keyPos = append(m.keyPos, int64(p))
	}
	return m
}

// amf0 reads the AMF0 values of a script tag.
type amf0 struct {
	b   []byte
	err bool
}

func (a *amf0) take(n int) []byte {
	if a.err || n < 0 || n > len(a.b) {
		a.err = true
		return nil
	}
	out := a.b[:n]
	a.b = a.b[n:]
	return out
}

func (a *amf0) str(long bool) string {
	n := 2
	if long {
		n = 4
	}
	l := a.take(n)
	if l == nil {
		return ""
	}
	size := int(binary.BigEndian.Uint16(l[len(l)-2:]))
	if long {
		size = int(binary.BigEndian.Uint32(l))
	}
	return string(a.take(size))
}

func (a *amf0) props(depth int) map[string]any {
	m := map[string]any{}
	for !a.err && len(a.b) > 0 {
		key := a.str(false)
		if key == "" && len(a.b) > 0 && a.b[0] == 9 { // object end
			a.take(1)
			break
		}
		m[key] = a.value(depth + 1)
	}
	return m
}

func (a *amf0) value(depth int) any {
	t := a.take(1)
	if t == nil || depth > 8 {
		a.err = true
		return nil
	}
	switch t[0] {
	case 0:
		if b := a.take(8); b != nil {
			return math.Float64frombits(binary.BigEndian.Uint64(b))
		}
	case 1:
		if b := a.take(1); b != nil {
			return b[0] != 0
		}
	case 2:
		return a.str(false)
	case 3:
		return a.props(depth)
	case 5, 6:
		return nil
	case 8:
		a.take(4) // a count, not to be trusted
		return a.props(depth)
	case 10:
		n := a.take(4)
		if n == nil {
			return nil
		}
		count := int(binary.BigEndian.Uint32(n))
		if count > len(a.b) { // each value takes a byte at least
			a.err = true
			return nil
		}
		out := make([]any, 0, count)
		for range count {
			out = append(out, a.value(depth+1))
		}
		return out
	case 11:
		a.take(10)
	case 12:
		return a.str(true)
	default:
		a.err = true
	}
	return nil
}

// flvChunk is the frames of a segment, from a keyframe to the one that ends
// it.
type flvChunk struct {
	video, audio *InitTrackMeta // as the segment's first keyframe found them
	v, a         []fMP4Sample
	dur          int64 // ms
}

func (c *flvChunk) add(f flvFrame) {
	s := fMP4Sample{DTS: f.dts, PTS: f.pts, IsSync: f.key, Data: f.data}
	if f.video {
		c.v = append(c.v, s)
	} else if c.audio != nil {
		c.a = append(c.a, s)
	}
}

func (c *flvChunk) mux() ([]byte, error) {
	audio := c.audio
	if len(c.a) == 0 {
		audio = nil
	}
	return muxDASHSegmentToTS(c.video, c.v, audio, c.a)
}

// flvCutter cuts frames into chunks at keyframes target ms apart or more.
type flvCutter struct {
	target int64
	cur    *flvChunk
	start  int64 // the DTS of cur's first keyframe
	last   int64 // the latest DTS
}

// add takes f, read by d, and returns the chunk a keyframe ended, if one did.
func (c *flvCutter) add(f flvFrame, d frameReader) *flvChunk {
	c.last = max(c.last, f.dts)
	var done *flvChunk
	if f.video && f.key && (c.cur == nil || f.dts-c.start >= c.target) {
		if c.cur != nil {
			done = c.cur
			done.dur = f.dts - c.start
		}
		video, audio := d.tracks()
		c.cur, c.start = &flvChunk{video: video, audio: audio}, f.dts
	}
	if c.cur != nil { // before the first keyframe nothing decodes
		if !f.video && c.cur.audio == nil {
			// An MPEG-TS's audio can come after its first keyframe.
			_, c.cur.audio = d.tracks()
		}
		c.cur.add(f)
	}
	return done
}

// flush returns what is left, as a stream ends.
func (c *flvCutter) flush() *flvChunk {
	done := c.cur
	c.cur = nil
	if done == nil || len(done.v) == 0 {
		return nil
	}
	done.dur = max(c.last-c.start+40, 40) // and the last frame's own
	return done
}

// flvSeg is a segment of the HLS: muxed, for a live stream; its tags' bytes
// in the file, for a file.
type flvSeg struct {
	seq        int
	dur        int64 // ms
	disc       bool  // a reconnect before it
	data       []byte
	audio      []byte // separate audio rendition for AVC recovery-point streams
	audioExt   string // recoveryAudioTS or recoveryAudioMP2
	start, end int64

	// A fragment's (flv_fmp4.go): whether a keyframe starts it, and which
	// of the plan's inits it follows.
	key  bool
	init int
}

// flvPlan serves an FLV as HLS (see the top of the file).
type flvPlan struct {
	ctx    context.Context // the route's
	client *http.Client
	source string
	hdrs   map[string]string

	live  bool  // the segments in memory, a window that slides; else the file's, fetched by range
	total int64 // a file's size
	// A file's configs as its head gave them, for its segments' ranges,
	// which have none.
	video, audio *InitTrackMeta
	// hevcFMP4: HEVC goes to AVPlayer, which takes it in fMP4 and not in
	// MPEG-TS, remuxed by remux, which the first segment makes.
	hevcFMP4 bool
	// frag: the live segments are short fMP4 fragments (flv_fmp4.go).
	frag bool
	// AVC recovery points need fMP4 sync flags. Serve their audio separately.
	avcRecovery, recoveryAudio, mfRawMP2 bool

	// reader reads the source again, once a live stream broke.
	reader func(io.Reader) (frameReader, error)

	mu       sync.Mutex
	remux    *tsFMP4Plan
	segs     []flvSeg
	complete bool // no segment to come: the file is indexed, or the stream ended
	err      error
	dropDisc int // live: discontinuities slid out of the window
	grew     chan struct{}
	cache    []flvSeg // a file's latest muxed segments

	// For fragments: the init.mp4s they follow; whether the first playlist
	// went out and the GOP cache sent on connecting ran out; the sequence
	// of the newest fragment, out or under way, that starts with a keyframe,
	// and the one the first playlist starts at, -1 before there is one.
	inits            [][]byte
	started, caught  bool
	keySeq, startSeq int
}

// newFLVPlan reads the start of the FLV in resp's body, as long as ctx lets
// it, up to its first keyframe, then follows the rest. A file whose server
// takes ranges plays by them; anything else, live or not, as a stream. keep
// tells the body to outlast the preflight.
func newFLVPlan(ctx, routeCtx context.Context, client *http.Client, source string, hdrs map[string]string, resp *http.Response, vod bool, keep func() bool) (*flvPlan, error) {
	body := resp.Body
	d := &flvReader{r: body}
	if err := d.readHeader(); err != nil {
		body.Close()
		return nil, err
	}
	pending, err := firstKeyframe(ctx, d, body, "FLV")
	if err != nil {
		return nil, err
	}
	p := &flvPlan{ctx: routeCtx, client: client, source: source, hdrs: hdrs, grew: make(chan struct{}), reader: openFLVReader}
	p.hevcFMP4 = enableHEVCToFMP4 && d.video.Codec == "hevc"
	total, ranged := parseContentRangeTotal(resp.Header.Get("Content-Range"))
	if vod && resp.StatusCode == http.StatusPartialContent && ranged && total > 0 {
		p.total, p.video, p.audio = total, d.video, d.audio
		p.source = resp.Request.URL.String() // the CDN a redirect went to
		if p.indexByMeta(d.meta, pending[len(pending)-1].pos) {
			body.Close()
			return p, nil
		}
		if !keep() {
			body.Close()
			return nil, context.DeadlineExceeded
		}
		go p.scan(d, pending, body)
		return p, nil
	}
	if !vod && d.audio == nil {
		// Its audio's codec, which an FLV's first keyframe may come before,
		// tells how it is cut.
		pending = readToAudio(d, pending)
	}
	if !keep() {
		body.Close()
		return nil, context.DeadlineExceeded
	}
	p.live = true
	if !vod && (d.audio == nil || d.audio.Codec == "aac" || d.audio.Codec == "mp3") {
		p.frag, p.hevcFMP4, p.keySeq, p.startSeq = true, false, -1, -1
		go p.follow(newFragCutter(p), d, pending, body, true)
		return p, nil
	}
	go p.follow(newTSCutter(p), d, pending, body, !vod)
	return p, nil
}

// readToAudio reads d on past pending, which ends at its first keyframe, to
// its first audio frame, for a second of video at most, and returns pending
// with what it read.
func readToAudio(d *flvReader, pending []flvFrame) []flvFrame {
	first := pending[len(pending)-1].dts
	for d.audio == nil {
		f, err := d.next()
		if err != nil {
			break // for follow to meet again
		}
		pending = append(pending, f)
		if f.video && f.dts-first > 1000 {
			break
		}
	}
	return pending
}

// firstKeyframe reads d's frames, as long as ctx lets it, up to its first
// video keyframe, closing body if it fails; kind names the format.
func firstKeyframe(ctx context.Context, d frameReader, body io.Closer, kind string) ([]flvFrame, error) {
	var pending []flvFrame
	for {
		f, err := d.next()
		if err != nil {
			body.Close()
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("%w: %s has no H.264 or HEVC video", ErrNeedsExternalPlayer, kind)
			}
			return nil, err
		}
		pending = append(pending, f)
		if f.video && f.key {
			return pending, nil
		}
		if len(pending) > 2000 {
			body.Close()
			return nil, fmt.Errorf("%w: %s has no H.264 or HEVC video", ErrNeedsExternalPlayer, kind)
		}
		if ctx.Err() != nil {
			body.Close()
			return nil, ctx.Err()
		}
	}
}

// indexByMeta lays the file's segments out by its onMetaData's keyframes,
// whose first is to be at first, and reports whether they told enough.
func (p *flvPlan) indexByMeta(m flvMeta, first int64) bool {
	if len(m.keyPos) == 0 || m.keyPos[0] != first {
		return false
	}
	for i := 1; i < len(m.keyPos); i++ {
		if m.keyPos[i] <= m.keyPos[i-1] || m.keyPos[i] >= p.total || m.keyTimes[i] < m.keyTimes[i-1] {
			return false
		}
	}
	end := max(m.duration, m.keyTimes[len(m.keyTimes)-1]+0.04)
	start := 0
	for i := 1; i <= len(m.keyPos); i++ {
		if i < len(m.keyPos) && (m.keyTimes[i]-m.keyTimes[start])*1000 < flvVODTarget {
			continue
		}
		seg := flvSeg{seq: len(p.segs), start: m.keyPos[start], end: p.total}
		at := end
		if i < len(m.keyPos) {
			seg.end, at = m.keyPos[i], m.keyTimes[i]
		}
		seg.dur = int64(math.Round((at - m.keyTimes[start]) * 1000))
		p.segs = append(p.segs, seg)
		start = i
	}
	p.complete = true
	return true
}

// scan reads the file on to lay out its segments, which its onMetaData
// does not, carrying on by range where its body breaks.
func (p *flvPlan) scan(d *flvReader, pending []flvFrame, body io.ReadCloser) {
	segStart, segPos, last := int64(-1), int64(0), int64(0)
	see := func(f flvFrame) {
		last = max(last, f.dts)
		if !f.video || !f.key {
			return
		}
		if segStart >= 0 && f.dts-segStart >= flvVODTarget {
			p.addFileSeg(segPos, f.pos, f.dts-segStart)
		}
		if segStart < 0 || f.dts-segStart >= flvVODTarget {
			segStart, segPos = f.dts, f.pos
		}
	}
	for _, f := range pending {
		see(f)
	}
	fails := 0
	for {
		f, err := d.next()
		if err == nil {
			see(f)
			fails = 0
			continue
		}
		body.Close()
		// The file's end, give or take what a tool left after its last tag;
		// short of it, the body broke.
		if errors.Is(err, io.EOF) && d.pos >= p.total-16 || errors.Is(err, io.EOF) && fails >= 5 {
			p.addFileSeg(segPos, p.total, last-segStart+40)
			p.finish(nil)
			return
		}
		if p.ctx.Err() != nil || errors.Is(err, ErrNeedsExternalPlayer) || fails >= 5 {
			p.finish(err)
			return
		}
		fails++
		if !sleepCtx(p.ctx, time.Duration(fails)*time.Second) {
			return
		}
		if body, err = p.open(d.pos); err == nil {
			d.r = bufio.NewReaderSize(body, 64<<10)
		} else {
			body = io.NopCloser(bytes.NewReader(nil))
		}
	}
}

func (p *flvPlan) addFileSeg(start, end, dur int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.segs = append(p.segs, flvSeg{seq: len(p.segs), start: start, end: end, dur: dur})
	p.grewLocked()
}

// liveCutter makes a stream's frames, as follow reads them, into its plan's
// segments.
type liveCutter interface {
	// add takes f, read by d, and reports whether it ended a segment.
	add(f flvFrame, d frameReader) (bool, error)
	// broke ends the segment under way, as the connection broke; the frames
	// that come next are a new connection's.
	broke()
}

// tsCutter cuts a stream into MPEG-TS segments of flvLiveTarget, its
// timeline going on after a break from where it broke.
type tsCutter struct {
	p            *flvPlan
	c            flvCutter
	offset, base int64 // the timeline: a connection's times, less its first, and offset
	disc         bool
}

func newTSCutter(p *flvPlan) *tsCutter {
	return &tsCutter{p: p, c: flvCutter{target: flvLiveTarget}, base: -1}
}

func (t *tsCutter) add(f flvFrame, d frameReader) (bool, error) {
	if t.base < 0 {
		if t.p.avcRecovery && !(f.video && f.key) {
			return false, nil
		}
		t.base = f.dts
	}
	f.dts += t.offset - t.base
	f.pts += t.offset - t.base
	ch := t.c.add(f, d)
	if ch == nil {
		return false, nil
	}
	err := t.p.addLiveSeg(ch, t.disc)
	t.disc = false
	return err == nil, err
}

func (t *tsCutter) broke() {
	if ch := t.c.flush(); ch != nil {
		t.p.addLiveSeg(ch, t.disc)
	}
	t.offset, t.base, t.disc = t.c.last+40, -1, true
}

// follow reads a stream on, cut makes it segments. A live stream that
// breaks is opened again; anything else ends where its body does.
func (p *flvPlan) follow(cut liveCutter, d frameReader, pending []flvFrame, body io.ReadCloser, live bool) {
	fails := 0
	var err error
	feed := func(f flvFrame) bool {
		ended, ferr := cut.add(f, d)
		if ended {
			fails = 0
		}
		err = ferr
		return ferr == nil
	}
	ok := true
	for i := 0; ok && i < len(pending); i++ {
		ok = feed(pending[i])
	}
	for {
		for ok {
			var f flvFrame
			if f, err = d.next(); err != nil {
				break
			}
			ok = feed(f)
		}
		body.Close()
		if p.ctx.Err() != nil {
			return
		}
		cut.broke()
		if !live || !ok || errors.Is(err, ErrNeedsExternalPlayer) {
			p.finish(err)
			return
		}
		for {
			fails++
			if fails > 5 {
				p.finish(err)
				return
			}
			if !sleepCtx(p.ctx, time.Duration(fails)*time.Second) {
				return
			}
			var b io.ReadCloser
			if b, err = p.open(-1); err != nil {
				continue
			}
			nd, rerr := p.reader(bufio.NewReaderSize(b, 64<<10))
			if err = rerr; err != nil {
				b.Close()
				continue
			}
			d, body = nd, b
			break
		}
	}
}

const (
	recoveryAudioTS  = ".audio.ts"
	recoveryAudioMP2 = ".audio.mp2"
)

func (p *flvPlan) addLiveSeg(ch *flvChunk, disc bool) error {
	seg := flvSeg{dur: ch.dur, disc: disc}
	var init []byte
	var err error
	if p.avcRecovery {
		if init, err = fragInit(ch.video, nil); err != nil {
			return err
		}
		if p.recoveryAudio && len(ch.a) > 0 {
			if p.mfRawMP2 {
				seg.audio = ch.recoveryMP2()
			}
			if len(seg.audio) != 0 {
				seg.audioExt = recoveryAudioMP2
			} else {
				seg.audio, err = muxDASHSegmentToTS(nil, nil, ch.audio, ch.a)
				if err != nil {
					return err
				}
				seg.audioExt = recoveryAudioTS
			}
		}
	} else if seg.data, err = ch.mux(); err != nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := len(p.segs); n > 0 {
		prev := p.segs[n-1]
		seg.seq = prev.seq + 1
		if prev.audioExt != "" && seg.audioExt != "" {
			switch {
			case prev.audioExt != seg.audioExt:
				seg.disc = true
			case seg.audioExt == recoveryAudioMP2:
				// The cutter continues the timeline across reconnects. MF
				// stalls on a discontinuity with unchanged raw MP2 audio.
				seg.disc = !sameMP2Format(prev.audio, seg.audio)
			}
		}
	}
	if p.avcRecovery {
		last := len(p.inits) - 1
		if last < 0 || !bytes.Equal(init, p.inits[last]) {
			p.inits = append(p.inits, init)
			seg.disc = seg.disc || last >= 0
		}
		seg.init = len(p.inits) - 1
		seg.data = avcRecoveryFragment(ch, seg.seq)
	}
	p.segs = append(p.segs, seg)
	p.dropLocked(len(p.segs) - flvLiveWindow)
	p.grewLocked()
	return nil
}

func (p *flvPlan) finish(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.complete, p.err = true, err
	p.grewLocked()
}

func (p *flvPlan) grewLocked() {
	close(p.grew)
	p.grew = make(chan struct{})
}

// open asks for the source again: from byte at on, or whole for at < 0.
func (p *flvPlan) open(at int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(p.ctx, http.MethodGet, p.source, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range p.hdrs {
		req.Header.Set(k, v)
	}
	if at >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
	}
	resp, err := fetch(p.client, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 || at > 0 && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("media: FLV HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// wait waits, as long as ctx and limit let it, for ready, which runs with mu
// held.
func (p *flvPlan) wait(ctx context.Context, limit time.Duration, ready func() bool) bool {
	t := time.NewTimer(limit)
	defer t.Stop()
	for {
		p.mu.Lock()
		ok, grew := ready() || p.complete, p.grew
		p.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-grew:
		case <-ctx.Done():
			return false
		case <-t.C:
			return false
		}
	}
}

// playlist is the HLS of the segments known.
func (p *flvPlan) playlist(audio bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	target := int64(1)
	for _, s := range p.segs {
		target = max(target, (s.dur+999)/1000)
	}
	var b strings.Builder
	version := 3
	switch {
	case p.frag || p.avcRecovery:
		version = 6
	case p.hevcFMP4:
		version = 7
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-TARGETDURATION:%d\n", version, target)
	switch {
	case p.live:
		first := 0
		if len(p.segs) > 0 {
			first = p.segs[0].seq
		}
		fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", first, p.dropDisc)
	case p.complete:
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MEDIA-SEQUENCE:0\n")
	default:
		b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MEDIA-SEQUENCE:0\n")
	}
	if p.hevcFMP4 {
		b.WriteString("#EXT-X-MAP:URI=\"flv/init.mp4\"\n")
	}
	for i, s := range p.segs {
		if s.disc {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if !audio && (p.frag || p.avcRecovery) && (i == 0 || s.init != p.segs[i-1].init) {
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"flv/init%d.mp4\"\n", s.init)
		}
		ext := p.segExt()
		if audio {
			ext = cmp.Or(s.audioExt, recoveryAudioTS)
			if len(s.audio) == 0 {
				b.WriteString("#EXT-X-GAP\n")
			}
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nflv/%d%s\n", float64(s.dur)/1000, s.seq, ext)
	}
	if p.complete {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

func (p *flvPlan) serve(ctx context.Context, w http.ResponseWriter, r *http.Request, leaf string) {
	if p.recoveryAudio && leaf == "stream.m3u8" {
		serveBytesWithRange(w, r, "application/vnd.apple.mpegurl", []byte(avcRecoveryMaster))
		return
	}
	audio := p.recoveryAudio && leaf == "audio.m3u8"
	if strings.HasPrefix(leaf, "stream") || p.recoveryAudio && leaf == "video.m3u8" || audio {
		// A player starts a live stream some segments from its end: two at
		// least, so that it does not wait on the first.
		if p.frag {
			p.startFrags(ctx)
		} else {
			need := 1
			if p.live {
				need = 2
			}
			p.wait(ctx, 20*time.Second, func() bool { return len(p.segs) >= need })
		}
		p.mu.Lock()
		empty, err := len(p.segs) == 0, p.err
		p.mu.Unlock()
		if empty {
			if err == nil {
				err = errors.New("media: FLV gave no segment")
			}
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		serveBytesWithRange(w, r, "application/vnd.apple.mpegurl", []byte(p.playlist(audio)))
		return
	}
	if n, ok := initLeaf(leaf); ok && (p.frag || p.avcRecovery) {
		p.mu.Lock()
		var init []byte
		if n < len(p.inits) {
			init = p.inits[n]
		}
		p.mu.Unlock()
		if init == nil {
			http.NotFound(w, r)
			return
		}
		serveBytesWithRange(w, r, "video/mp4", init)
		return
	}
	if leaf == "flv/init.mp4" && p.hevcFMP4 {
		plan, err := p.remuxPlan(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		serveBytesWithRange(w, r, "video/mp4", plan.initMP4)
		return
	}
	name, ok := strings.CutPrefix(leaf, "flv/")
	ext := p.segExt()
	if p.recoveryAudio {
		for _, suffix := range []string{recoveryAudioTS, recoveryAudioMP2} {
			if strings.HasSuffix(name, suffix) {
				ext, audio = suffix, true
				break
			}
		}
	}
	name, ok2 := strings.CutSuffix(name, ext)
	seq, err := strconv.Atoi(name)
	if !ok || !ok2 || err != nil || seq < 0 {
		http.NotFound(w, r)
		return
	}
	if audio {
		seg := p.liveSegment(ctx, seq)
		if len(seg.audio) == 0 || seg.audioExt != ext {
			http.NotFound(w, r)
			return
		}
		ct := "video/mp2t"
		if ext == recoveryAudioMP2 {
			ct = "audio/mpeg"
		}
		serveBytesWithRange(w, r, ct, seg.audio)
		return
	}
	data, err := p.segment(ctx, seq)
	if err == nil && data != nil && p.hevcFMP4 {
		var plan *tsFMP4Plan
		if plan, err = p.remuxPlan(ctx); err == nil {
			data, err = remuxTSToFMP4(data, uint32(seq+1), plan)
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if data == nil {
		http.NotFound(w, r)
		return
	}
	ct := "video/mp2t"
	if p.hevcFMP4 || p.frag || p.avcRecovery {
		ct = "video/mp4"
	}
	serveBytesWithRange(w, r, ct, data)
}

func (p *flvPlan) segExt() string {
	if p.hevcFMP4 || p.frag || p.avcRecovery {
		return ".m4s"
	}
	return ".ts"
}

// segment waits for a live segment or fetches a file segment on demand.
func (p *flvPlan) segment(ctx context.Context, seq int) ([]byte, error) {
	if !p.live {
		return p.fileSeg(ctx, seq)
	}
	return p.liveSegment(ctx, seq).data, nil
}

func (p *flvPlan) liveSegment(ctx context.Context, seq int) flvSeg {
	p.wait(ctx, 3*flvLiveTarget*time.Millisecond, func() bool {
		return len(p.segs) > 0 && p.segs[len(p.segs)-1].seq >= seq
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.segs {
		if s.seq == seq {
			return s
		}
	}
	return flvSeg{}
}

// remuxPlan is the HEVC remux, made from the first segment there is.
func (p *flvPlan) remuxPlan(ctx context.Context) (*tsFMP4Plan, error) {
	p.mu.Lock()
	plan, first := p.remux, 0
	if len(p.segs) > 0 {
		first = p.segs[0].seq
	}
	p.mu.Unlock()
	if plan != nil {
		return plan, nil
	}
	ts, err := p.segment(ctx, first)
	if err != nil || ts == nil {
		return nil, cmp.Or(err, errors.New("media: FLV gave no segment"))
	}
	plan, ok, err := probeTSHasHEVC(ts)
	if err != nil || !ok {
		return nil, cmp.Or(err, errors.New("media: FLV segment has no HEVC"))
	}
	p.mu.Lock()
	if p.remux == nil {
		p.remux = plan
	}
	plan = p.remux
	p.mu.Unlock()
	return plan, nil
}

// fileSeg fetches a file's segment seq by range and muxes it.
func (p *flvPlan) fileSeg(ctx context.Context, seq int) ([]byte, error) {
	p.mu.Lock()
	var seg flvSeg
	found := seq < len(p.segs)
	if found {
		seg = p.segs[seq]
	}
	for _, s := range p.cache {
		if s.seq == seq {
			p.mu.Unlock()
			return s.data, nil
		}
	}
	p.mu.Unlock()
	if !found {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.source, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range p.hdrs {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seg.start, seg.end-1))
	resp, err := fetch(p.client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("media: FLV range HTTP %d", resp.StatusCode)
	}
	d := &flvReader{r: io.LimitReader(resp.Body, seg.end-seg.start), pos: seg.start, video: p.video, audio: p.audio}
	ch := &flvChunk{video: p.video, audio: p.audio}
	for {
		f, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		ch.video, ch.audio = d.video, d.audio
		ch.add(f)
	}
	if len(ch.v) == 0 {
		return nil, errors.New("media: FLV segment has no video")
	}
	ts, err := ch.mux()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.cache = append(p.cache, flvSeg{seq: seq, data: ts})
	if len(p.cache) > flvVODCache {
		p.cache = p.cache[1:]
	}
	p.mu.Unlock()
	return ts, nil
}
