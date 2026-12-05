package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A live FLV with AAC, MP3 or no audio plays near its edge (#41): as HLS of fMP4
// fragments of about fragTarget each, which AVPlayer and Media Foundation
// both fetch as soon as the playlist lists them. The first playlist starts
// once the GOP cache the CDN sends on connecting ran out: at its newest
// keyframe with fragStartBack after it, holding fragStartHold, as each
// player wants (live_darwin.go, mf_windows.go). Whole-GOP segments would hold
// the player 3 target durations, 6 s and more, behind the edge.

const (
	fragTarget = 400 // ms: a fragment ends at the first frame past it, or at a keyframe
	// fragWindow is the fragments a live stream keeps once it plays, 4.8 s:
	// Media Foundation plays 3.4 to 4.6 s behind the newest, past what 8
	// would list. 8 and 12 played 6 Douyin rooms for 30 s alike.
	fragWindow = 12
	// fragCatchUp is how long the first playlist waits for the GOP cache to
	// run out, after which it starts anyway.
	fragCatchUp = 3 * time.Second
	// fragReplay is how far back a new connection's first keyframe may be
	// and be the CDN's GOP cache sending again what came before; further
	// back, the stream's clock started over.
	fragReplay = 10_000 // ms
	// fragClockJump is how far forward a stream's clock may jump and be
	// frames lost rather than the clock started over.
	fragClockJump = 30_000 // ms
)

// fragCutter cuts a live stream's frames, as follow reads them, into fMP4
// fragments for p: one at each keyframe, and once the one under way is
// fragTarget long. Video is timed in 90 kHz, audio in its sample rate.
type fragCutter struct {
	p *flvPlan

	base    int64 // ms the stream's times are less: the first frame's; -1 before it
	last    int64 // ms: the latest video DTS out, on the timeline
	lastDur int64 // ms: the latest video frame's duration
	broken  bool  // the frames that come next are a new connection's
	disc    bool  // the next fragment follows a break

	video, audio *InitTrackMeta // the configs init was made of
	init         int            // p.inits' index of the fragments' init.mp4
	rate         int64          // the audio's sample rate, 0 for none in init
	spf          int64          // samples per audio frame (1024 for AAC, 1152/576 for MP3)
	apos         int64          // where the next audio frame goes, in rate; -1 before the first

	seq int
	cur *frag

	// The latest video frames' times out and when they came, to tell when
	// the GOP cache sent on connecting has run out.
	pace   []paceMark
	caught bool
}

type frag struct {
	start int64 // ms
	key   bool
	v, a  []fMP4Sample
}

type paceMark struct {
	at  time.Time
	dts int64
}

func newFragCutter(p *flvPlan) *fragCutter {
	return &fragCutter{p: p, base: -1, apos: -1, init: -1}
}

func (c *fragCutter) add(f flvFrame, d frameReader) (bool, error) {
	if c.base < 0 {
		c.base = f.dts
	}
	if c.broken {
		// A new connection: the CDN sends its GOP cache again first. Go on
		// from the first keyframe past what came before, on the same clock,
		// unless the stream's clock started over.
		if !f.video || !f.key {
			return false, nil
		}
		t := f.dts - c.base
		if t <= c.last && c.last-t <= fragReplay {
			return false, nil
		}
		if t <= c.last || t > c.last+fragClockJump {
			c.base = f.dts - (c.last + c.lastDur)
		}
		c.broken, c.disc = false, true
	}
	t, pts := f.dts-c.base, f.pts-c.base
	if !f.video {
		c.addAudio(t, f.data, d)
		return false, nil
	}
	if c.cur == nil && !f.key {
		return false, nil // nothing decodes before a keyframe
	}
	if c.cur != nil {
		if t <= c.last { // a DTS that does not go on: keep the timeline going
			pts += c.last + 1 - t
			t = c.last + 1
		}
		c.lastDur = t - c.last
		v := c.cur.v
		v[len(v)-1].Dur = uint32((t - c.last) * 90)
	}
	ended := false
	if c.cur != nil && (f.key || t-c.cur.start >= fragTarget) {
		c.close(t)
		ended = true
	}
	if c.cur == nil {
		if err := c.open(t, f.key, d); err != nil {
			return ended, err
		}
	}
	c.cur.v = append(c.cur.v, fMP4Sample{DTS: t * 90, PTS: pts * 90, Dur: uint32(max(c.lastDur, 1) * 90), IsSync: f.key, Data: f.data})
	c.last = t
	c.watchPace(t)
	return ended, nil
}

// addAudio adds an AAC or MP3 audio tag at t ms, each frame right after the
// one before unless its time is over 2 frames off it.
func (c *fragCutter) addAudio(t int64, data []byte, d frameReader) {
	if c.cur == nil || c.rate == 0 {
		return
	}
	_, a := d.tracks()
	if a == nil || (a.Codec != "aac" && a.Codec != "mp3") {
		return
	}
	spf := c.spf
	if spf <= 0 {
		spf = aacFrameSamples
	}
	pos := (t*c.rate + 500) / 1000
	if c.apos >= 0 {
		gap, jump := pos-c.apos, fragClockJump*c.rate/1000
		switch {
		case gap > jump || gap < -jump: // a clock not the video's
			return
		case gap < -2*spf: // ahead of its time: let it catch up
			return
		case gap > 2*spf: // frames lost: the one before lasts up to this
			if a := c.cur.a; len(a) > 0 {
				a[len(a)-1].Dur = uint32(pos - a[len(a)-1].DTS)
			}
		default:
			pos = c.apos
		}
	}
	if pos < 0 {
		return
	}
	if a.Codec == "mp3" {
		for off := 0; off+4 <= len(data); {
			if data[off] != 0xFF || (data[off+1]&0xE0) != 0xE0 {
				off++
				continue
			}
			cfg, frameLen, ok := parseMP3FrameHeader(data[off:])
			if !ok || off+frameLen > len(data) {
				break
			}
			dur := cfg.samplesPerFrame
			if dur == 0 {
				dur = uint32(spf)
			}
			c.cur.a = append(c.cur.a, fMP4Sample{DTS: pos, PTS: pos, Dur: dur, IsSync: true, Data: data[off : off+frameLen]})
			pos += int64(dur)
			c.apos = pos
			off += frameLen
		}
		return
	}
	c.cur.a = append(c.cur.a, fMP4Sample{DTS: pos, PTS: pos, Dur: uint32(spf), IsSync: true, Data: data})
	c.apos = pos + spf
}

// open starts a fragment at t ms, with an init.mp4 of its own where the
// stream's configs changed.
func (c *fragCutter) open(t int64, key bool, d frameReader) error {
	c.cur = &frag{start: t, key: key}
	if key {
		c.p.mu.Lock()
		c.p.keySeq = c.seq // the sequence close gives it
		c.p.grewLocked()
		c.p.mu.Unlock()
	}
	video, audio := d.tracks()
	if video == c.video && audio == c.audio {
		return nil
	}
	c.video, c.audio = video, audio
	if audio != nil && audio.Codec != "aac" && audio.Codec != "mp3" {
		audio = nil
	}
	init, audioCfg, err := fragInitConfig(video, audio)
	if err != nil {
		return err
	}
	c.rate, c.spf = 0, 0
	if audioCfg != nil {
		c.rate = int64(audioCfg.sampleRate)
		c.spf = int64(audioCfg.samplesPerFrame)
	}
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	if c.init < 0 || !bytes.Equal(init, c.p.inits[c.init]) {
		c.p.inits = append(c.p.inits, init)
		c.disc = c.disc || c.init >= 0
		c.init = len(c.p.inits) - 1
		c.apos = -1
	}
	return nil
}

// close ends the fragment under way at next ms.
func (c *fragCutter) close(next int64) {
	f := c.cur
	c.cur = nil
	c.seq++
	c.p.addFrag(flvSeg{seq: c.seq - 1, dur: next - f.start, disc: c.disc, key: f.key, init: c.init,
		data: muxFMP4Fragment(uint32(c.seq), f.v, f.a)})
	c.disc = false
}

func (c *fragCutter) broke() {
	if c.cur != nil {
		c.close(c.last + c.lastDur)
	}
	c.broken = true
}

// watchPace tells p once frames come as fast as they play, no longer
// faster: the GOP cache sent on connecting has run out.
func (c *fragCutter) watchPace(dts int64) {
	if c.caught {
		return
	}
	now := time.Now()
	c.pace = append(c.pace, paceMark{now, dts})
	const n = 10
	if len(c.pace) < n {
		return
	}
	c.pace = c.pace[len(c.pace)-n:]
	first := c.pace[0]
	if media := dts - first.dts; media > 0 && now.Sub(first.at).Milliseconds()*10 >= media*7 {
		c.caught, c.pace = true, nil
		c.p.mu.Lock()
		c.p.caught = true
		c.p.grewLocked()
		c.p.mu.Unlock()
	}
}

// addFrag adds a fragment. Until the first playlist the window keeps where
// that playlist starts.
func (p *flvPlan) addFrag(s flvSeg) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.segs = append(p.segs, s)
	drop := len(p.segs) - fragWindow
	if !p.started {
		start := p.startSeq
		if start < 0 {
			start = p.startLocked()
		}
		drop = min(drop, start-p.segs[0].seq)
	}
	p.dropLocked(drop)
	p.grewLocked()
}

// startLocked is the sequence the first playlist would start at: the newest
// fragment, out or under way, that starts with a keyframe and has
// fragStartBack after it, else the oldest out that starts with one; -1 for
// none.
func (p *flvPlan) startLocked() int {
	start := p.keySeq // none after it yet
	var after int64
	for i := len(p.segs) - 1; i >= 0 && fragStartBack > 0; i-- {
		after += p.segs[i].dur
		if p.segs[i].key {
			start = p.segs[i].seq
			if after >= fragStartBack {
				break
			}
		}
	}
	return start
}

func (p *flvPlan) dropLocked(n int) {
	if n <= 0 {
		return
	}
	for _, s := range p.segs[:n] {
		if s.disc {
			p.dropDisc++
		}
	}
	p.segs = append(p.segs[:0:0], p.segs[n:]...)
}

// startFrags waits for the GOP cache to run out, picks where the first
// playlist starts, then waits for fragStartHold after it, and drops what
// came before it.
func (p *flvPlan) startFrags(ctx context.Context) {
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if started {
		return
	}
	ready := func() bool {
		if p.startSeq < 0 {
			if !p.caught || p.startLocked() < 0 {
				return false
			}
			// Picked once: a newer keyframe would want its hold anew.
			p.startSeq = p.startLocked()
		}
		var held int64
		for _, s := range p.segs {
			if s.seq >= p.startSeq {
				held += s.dur
			}
		}
		return held > 0 && held >= fragStartHold
	}
	if !p.wait(ctx, fragCatchUp+fragStartHold*time.Millisecond, ready) {
		p.wait(ctx, 20*time.Second, func() bool { return len(p.segs) > 0 })
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started && len(p.segs) > 0 {
		p.started = true
		if p.startSeq < 0 || p.startSeq > p.segs[len(p.segs)-1].seq {
			p.startSeq = p.segs[0].seq // waited too long: whatever there is
		}
		p.dropLocked(p.startSeq - p.segs[0].seq)
	}
}

// initLeaf reads which init.mp4 leaf names, flv/init<n>.mp4.
func initLeaf(leaf string) (int, bool) {
	name, ok := strings.CutPrefix(leaf, "flv/init")
	name, ok2 := strings.CutSuffix(name, ".mp4")
	n, err := strconv.Atoi(name)
	return n, ok && ok2 && err == nil && n >= 0
}

// fragInit is the init.mp4 of a live stream's fragments: its video, H.264
// or HEVC, on track 1 and its AAC or MP3 audio, if any, on track 2.
func fragInit(video, audio *InitTrackMeta) ([]byte, error) {
	init, _, err := fragInitConfig(video, audio)
	return init, err
}

func fragInitConfig(video, audio *InitTrackMeta) ([]byte, *fmp4AudioConfig, error) {
	if video == nil || len(video.SPS) == 0 || len(video.PPS) == 0 {
		return nil, nil, errors.New("media: live stream has no video config")
	}
	var trak []byte
	switch video.Codec {
	case "avc":
		info, err := parseAVCSPS(video.SPS[0])
		if err != nil {
			return nil, nil, err
		}
		trak = buildVideoTrak(1, hevcTimescale, "avc1", info.width, info.height, buildAVCC(video, info), info.colour.colrBox())
	case "hevc":
		info, err := parseHEVCSPS(video.SPS[0])
		if err != nil {
			return nil, nil, fmt.Errorf("media: parse HEVC SPS: %w", err)
		}
		var vps []byte
		if len(video.VPS) > 0 {
			vps = video.VPS[0]
		}
		hvcc := buildHVCC(vps, video.SPS[0], video.PPS[0], info)
		hvcc[8+21] = hvcc[8+21]&^3 | byte(video.NALLengthSize-1) // as the frames have it
		trak = buildVideoTrak(1, hevcTimescale, "hvc1", info.width, info.height, hvcc, info.colour.colrBox())
	default:
		return nil, nil, fmt.Errorf("%w: live video is %s", ErrNeedsExternalPlayer, video.Codec)
	}
	var audioCfg *fmp4AudioConfig
	if audio != nil {
		switch audio.Codec {
		case "aac":
			ch := uint16(audio.ChannelConfig)
			switch ch {
			case 0:
				ch = 2
			case 7:
				ch = 8
			}
			idx, aot := audio.SampleRateIndex, audio.AudioObjectType
			if int(idx) >= len(aacSampleRates) {
				return nil, nil, errors.New("media: AAC sample rate index out of range")
			}
			audioCfg = &fmp4AudioConfig{
				objectTypeIndication: 0x40,
				sampleRate:           aacSampleRates[idx],
				channels:             ch,
				samplesPerFrame:      aacFrameSamples,
				avgBitrate:           128000,
				asc:                  []byte{aot<<3 | idx>>1, idx<<7 | audio.ChannelConfig<<3},
			}
		case "mp3":
			if audio.SampleRate > 0 {
				ch := uint16(audio.ChannelConfig)
				if ch == 0 {
					ch = 2
				}
				oti := audio.AudioObjectType
				if oti == 0 {
					oti = 0x6B
				}
				spf := audio.SamplesPerFrame
				if spf == 0 {
					spf = 1152
				}
				audioCfg = &fmp4AudioConfig{
					objectTypeIndication: oti,
					sampleRate:           audio.SampleRate,
					channels:             ch,
					samplesPerFrame:      spf,
					avgBitrate:           128000,
				}
			}
		}
	}
	return buildFMP4Init(trak, audioCfg), audioCfg, nil
}

// buildAVCC is the avcC of an H.264 config whose first SPS reads as info.
func buildAVCC(m *InitTrackMeta, info avcSPSInfo) []byte {
	sps := m.SPS[0]
	b := []byte{1, sps[1], sps[2], sps[3], 0xFC | byte(m.NALLengthSize-1), 0xE0 | byte(len(m.SPS))}
	for _, s := range m.SPS {
		b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
		b = append(b, s...)
	}
	b = append(b, byte(len(m.PPS)))
	for _, s := range m.PPS {
		b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
		b = append(b, s...)
	}
	if info.high {
		b = append(b, 0xFC|info.chroma, 0xF8|info.depthLuma, 0xF8|info.depthChroma, 0)
	}
	return buildMP4Box("avcC", b)
}

// avcSPSInfo is what an init.mp4 takes from an H.264 SPS.
type avcSPSInfo struct {
	width, height                  uint16
	high                           bool // a profile whose avcC carries its chroma format and bit depths
	chroma, depthLuma, depthChroma byte // depths less 8
	colour                         *videoColour
}

// parseAVCSPS reads an H.264 SPS NAL unit, its header byte first (H.264
// 7.3.2.1.1).
func parseAVCSPS(nal []byte) (avcSPSInfo, error) {
	var info avcSPSInfo
	if len(nal) < 4 {
		return info, errors.New("media: H.264 SPS too short")
	}
	b := &bitFields{br: bitReader{data: removeEmulationPrevention(nal[1:])}}
	bit, ue := b.u, b.ue
	se := func() int64 {
		k := int64(ue())
		if k&1 == 1 {
			return (k + 1) / 2
		}
		return -k / 2
	}
	profile := bit(8)
	bit(16) // constraint flags, level_idc
	ue()    // seq_parameter_set_id
	info.chroma = 1
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		info.high = true
		info.chroma = byte(ue())
		if info.chroma == 3 {
			bit(1) // separate_colour_plane_flag
		}
		info.depthLuma, info.depthChroma = byte(ue()), byte(ue())
		bit(1)           // qpprime_y_zero_transform_bypass_flag
		if bit(1) == 1 { // seq_scaling_matrix_present_flag
			lists := 8
			if info.chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if bit(1) == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				last, next := int64(8), int64(8)
				for range size {
					if next != 0 {
						next = (last + se() + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	ue()          // log2_max_frame_num_minus4
	switch ue() { // pic_order_cnt_type
	case 0:
		ue()
	case 1:
		bit(1)
		se()
		se()
		n := ue()
		if n > 255 {
			return info, errors.New("media: invalid H.264 SPS")
		}
		for range n {
			se()
		}
	}
	ue()   // max_num_ref_frames
	bit(1) // gaps_in_frame_num_value_allowed_flag
	wMBs, hMaps := int(ue())+1, int(ue())+1
	frameMBsOnly := int(bit(1))
	if frameMBsOnly == 0 {
		bit(1) // mb_adaptive_frame_field_flag
	}
	bit(1) // direct_8x8_inference_flag
	var cl, cr, ct, cb int
	if bit(1) == 1 { // frame_cropping_flag
		cl, cr, ct, cb = int(ue()), int(ue()), int(ue()), int(ue())
	}
	if b.err != nil {
		return info, fmt.Errorf("media: parse H.264 SPS: %w", b.err)
	}
	cropX, cropY := 1, 2-frameMBsOnly
	switch info.chroma {
	case 1:
		cropX, cropY = 2, 2*(2-frameMBsOnly)
	case 2:
		cropX = 2
	}
	w := wMBs*16 - cropX*(cl+cr)
	h := (2-frameMBsOnly)*hMaps*16 - cropY*(ct+cb)
	if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return info, errors.New("media: invalid H.264 SPS size")
	}
	info.width, info.height = uint16(w), uint16(h)
	if bit(1) == 1 { // vui_parameters_present_flag
		info.colour = readVUIColour(b)
	}
	return info, nil
}
