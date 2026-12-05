package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// A live MPEG-TS sent as one endless response, as IPTV panels serve their
// channels (often at an address with no extension), plays in neither Media
// Foundation nor AVPlayer. Its frames go the way a live FLV's do (flv.go):
// cut at keyframes into the segments of a live HLS.

const avcRecoveryMaster = `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Audio",DEFAULT=YES,AUTOSELECT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=20000000,AUDIO="audio"
video.m3u8
`

const (
	tsStreamMP3a = 0x03 // MPEG-1 audio
	tsStreamMP3b = 0x04 // MPEG-2 audio
	tsWrap       = 1 << 33
)

// isTSStart reports whether b begins with MPEG-TS packets.
func isTSStart(b []byte) bool {
	return len(b) > 2*tsPacketSize && b[0] == 0x47 && b[tsPacketSize] == 0x47 && b[2*tsPacketSize] == 0x47
}

// newTSLivePlan reads the live MPEG-TS in resp's body, as long as ctx lets
// it, up to its first keyframe, then follows the rest as newFLVPlan does a
// live FLV. keep tells the body to outlast the preflight.
func newTSLivePlan(ctx, routeCtx context.Context, client *http.Client, source string, hdrs map[string]string, resp *http.Response, keep func() bool, mfRawMP2 bool) (*flvPlan, error) {
	body := resp.Body
	d := &tsReader{r: body}
	pending, err := firstKeyframe(ctx, d, body, "MPEG-TS")
	if err != nil {
		return nil, err
	}
	if !keep() {
		body.Close()
		return nil, context.DeadlineExceeded
	}
	p := &flvPlan{ctx: routeCtx, client: client, source: source, hdrs: hdrs, grew: make(chan struct{}), live: true,
		reader: func(r io.Reader) (frameReader, error) { return &tsReader{r: r}, nil }}
	p.hevcFMP4 = enableHEVCToFMP4 && d.video.Codec == "hevc"
	p.avcRecovery = d.recovery
	p.recoveryAudio = p.avcRecovery && d.aPID != 0
	p.mfRawMP2 = p.recoveryAudio && mfRawMP2
	go p.follow(newTSCutter(p), d, pending, body, true)
	return p, nil
}

// avcRecoveryFragment carries the sync flags a decoder needs to start on a
// non-IDR recovery point.
func avcRecoveryFragment(ch *flvChunk, seq int) []byte {
	start := ch.v[0].DTS
	for i := range ch.v {
		sample := &ch.v[i]
		end := start + ch.dur
		if i+1 < len(ch.v) {
			end = ch.v[i+1].DTS
		}
		sample.Dur = uint32(max(1, end-sample.DTS) * 90)
		sample.DTS *= 90
		sample.PTS *= 90
	}
	return muxFMP4Fragment(uint32(seq+1), ch.v, nil)
}

// recoveryMP2 returns the audio as MPEG Layer II frames. Media Foundation
// stalls on this track in a TS rendition or with an ID3 prefix, but plays
// the raw frames as an alternate HLS audio rendition.
func (ch *flvChunk) recoveryMP2() []byte {
	header := ch.a[0].Data
	// Eleven sync bits followed by version, then layer bits 10 (Layer II).
	if ch.audio.Codec != "mp3" || len(header) < 4 || header[0] != 0xff || header[1]&0xe6 != 0xe4 {
		return nil
	}
	var data []byte
	for _, sample := range ch.a {
		data = append(data, sample.Data...)
	}
	return data
}

// sameMP2Format compares the MPEG version, sampling frequency, and whether
// the stream is mono. The bitrate and stereo mode can vary by frame.
func sameMP2Format(a, b []byte) bool {
	return a[1]&0x18 == b[1]&0x18 && a[2]&0x0c == b[2]&0x0c &&
		(a[3]&0xc0 == 0xc0) == (b[3]&0xc0 == 0xc0)
}

// tsReader reads an MPEG-TS's frames in order, as flvReader an FLV's: H.264
// or HEVC as length-prefixed NAL units, AAC without its ADTS headers, MP3 as
// it is; times in ms.
type tsReader struct {
	r             io.Reader
	pkt           [tsPacketSize]byte
	pmt           uint16 // 0 until the PAT names it
	vPID, aPID    uint16 // 0 until the PMT names them
	vType, aType  byte
	vPES, aPES    []byte
	video, audio  *InitTrackMeta
	sps, pps, vps []byte // as video has them
	ready         []flvFrame
	ref           int64 // the latest time read, in 90 kHz ticks past its wraps
	haveRef       bool
	recovery      bool // the latest video access unit starts at an AVC recovery point
}

func (d *tsReader) tracks() (video, audio *InitTrackMeta) { return d.video, d.audio }

func (d *tsReader) next() (flvFrame, error) {
	for len(d.ready) == 0 {
		if err := d.readPacket(); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return flvFrame{}, err
			}
			d.flushVideo()
			d.flushAudio()
			if len(d.ready) == 0 {
				return flvFrame{}, io.EOF
			}
		}
	}
	f := d.ready[0]
	d.ready = d.ready[1:]
	return f, nil
}

// readPacket reads a packet, finding the sync byte again where it is lost,
// and takes what it carries.
func (d *tsReader) readPacket() error {
	p := d.pkt[:]
	if _, err := io.ReadFull(d.r, p); err != nil {
		return err
	}
	for p[0] != 0x47 {
		i := 1
		for i < len(p) && p[i] != 0x47 {
			i++
		}
		n := copy(p, p[i:])
		if _, err := io.ReadFull(d.r, p[n:]); err != nil {
			return err
		}
	}
	pusi := p[1]&0x40 != 0
	pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
	afc := p[3] >> 4 & 3
	if afc&1 == 0 {
		return nil // no payload
	}
	payload := p[4:]
	if afc == 3 {
		if 5+int(p[4]) >= tsPacketSize {
			return nil
		}
		payload = p[5+int(p[4]):]
	}
	switch {
	case pid == tsPIDPAT:
		if pmt := parsePAT(payload, pusi); pmt != 0 {
			d.pmt = pmt
		}
	case pid == d.pmt && d.pmt != 0:
		if d.vPID == 0 {
			return d.readPMT(payload, pusi)
		}
	case pid == d.vPID && d.vPID != 0:
		if pusi {
			d.flushVideo()
		}
		if pusi || len(d.vPES) > 0 {
			d.vPES = append(d.vPES, payload...)
		}
	case pid == d.aPID && d.aPID != 0:
		if pusi {
			d.flushAudio()
		}
		if pusi || len(d.aPES) > 0 {
			d.aPES = append(d.aPES, payload...)
		}
	}
	return nil
}

// readPMT takes the program's first video and first AAC or MP3 audio.
func (d *tsReader) readPMT(payload []byte, pusi bool) error {
	if pusi {
		if len(payload) < 1 || 1+int(payload[0]) >= len(payload) {
			return nil
		}
		payload = payload[1+int(payload[0]):]
	}
	if len(payload) < 12 || payload[0] != 0x02 {
		return nil
	}
	end := min(3+int(binary.BigEndian.Uint16(payload[1:3])&0x0fff)-4, len(payload))
	var video, audio byte
	var vPID, aPID uint16
	otherAudio := false
	for off := 12 + int(binary.BigEndian.Uint16(payload[10:12])&0x0fff); off+5 <= end; {
		typ, pid := payload[off], binary.BigEndian.Uint16(payload[off+1:off+3])&0x1fff
		off += 5 + int(binary.BigEndian.Uint16(payload[off+3:off+5])&0x0fff)
		switch typ {
		case tsStreamAVC, tsStreamHEVC:
			if vPID == 0 {
				video, vPID = typ, pid
			}
		case tsStreamAAC, tsStreamMP3a, tsStreamMP3b:
			if aPID == 0 {
				audio, aPID = typ, pid
			}
		case 0x01, 0x02, 0x10, 0x1e, 0x20, 0x33, 0xea:
			if vPID == 0 {
				return fmt.Errorf("%w: MPEG-TS video is %s", ErrNeedsExternalPlayer, tsVideoNames[typ])
			}
		case 0x06, 0x11, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87:
			otherAudio = true // AC-3, E-AC-3, DTS, LATM…; private data may be subtitles
		}
	}
	if vPID == 0 {
		return nil
	}
	if aPID == 0 && otherAudio {
		return fmt.Errorf("%w: MPEG-TS audio is neither AAC nor MP3", ErrNeedsExternalPlayer)
	}
	d.vPID, d.vType, d.aPID, d.aType = vPID, video, aPID, audio
	return nil
}

var tsVideoNames = map[byte]string{0x01: "MPEG-1", 0x02: "MPEG-2", 0x10: "MPEG-4 Part 2", 0x1e: "MPEG-2", 0x20: "H.264 MVC", 0x33: "VVC", 0xea: "VC-1"}

// ms gives a 90 kHz time in ms, carried past the 33 bits it wraps at.
func (d *tsReader) ms(t int64) int64 {
	if !d.haveRef {
		d.ref, d.haveRef = t, true
	}
	t += d.ref - d.ref%tsWrap
	for t-d.ref > tsWrap/2 {
		t -= tsWrap
	}
	for d.ref-t > tsWrap/2 {
		t += tsWrap
	}
	d.ref = max(d.ref, t)
	return t / 90
}

func (d *tsReader) flushVideo() {
	pes := d.vPES
	d.vPES = d.vPES[:0]
	pts, dts, payload, ok := parsePES(pes)
	if !ok || len(payload) == 0 {
		return
	}
	hevc := d.vType == tsStreamHEVC
	var sample []byte
	key, changed := false, false
	avcSlice, avcRecovery := false, false
	param := func(cur *[]byte, nal []byte) {
		if !bytes.Equal(*cur, nal) {
			*cur, changed = append([]byte(nil), nal...), true
		}
	}
	for _, nal := range splitAnnexBNALUs(payload) {
		if len(nal) < 2 {
			continue
		}
		if hevc {
			switch t := nal[0] >> 1 & 0x3f; {
			case t == 32:
				param(&d.vps, nal)
				continue
			case t == 33:
				param(&d.sps, nal)
				continue
			case t == 34:
				param(&d.pps, nal)
				continue
			case t == 35: // access unit delimiter
				continue
			case t >= 16 && t <= 23:
				key = true
			}
		} else {
			switch t := nal[0] & 0x1f; t {
			case 7:
				param(&d.sps, nal)
				continue
			case 8:
				param(&d.pps, nal)
				continue
			case 9:
				continue
			case 5:
				key = true
			case 1, 2:
				avcSlice = true
			case 6:
				avcRecovery = avcRecovery || hasImmediateAVCRecovery(nal[1:])
			}
		}
		sample = binary.BigEndian.AppendUint32(sample, uint32(len(nal)))
		sample = append(sample, nal...)
	}
	if changed && len(d.sps) > 0 && len(d.pps) > 0 && (!hevc || len(d.vps) > 0) {
		// A new config for the segments from here on; those before keep theirs.
		m := &InitTrackMeta{Timescale: 1000, Codec: "avc", NALLengthSize: 4, SPS: [][]byte{d.sps}, PPS: [][]byte{d.pps}}
		if hevc {
			m.Codec, m.VPS = "hevc", [][]byte{d.vps}
		}
		d.video = m
	}
	if d.video == nil || len(sample) == 0 {
		return
	}
	d.recovery = !key && avcSlice && avcRecovery
	d.ready = append(d.ready, flvFrame{video: true, key: key || d.recovery, dts: d.ms(dts), pts: d.ms(pts), data: sample})
}

// hasImmediateAVCRecovery recognizes an SEI recovery point whose
// recovery_frame_cnt is zero. Some IPTV encoders send these instead of IDRs.
func hasImmediateAVCRecovery(sei []byte) bool {
	data := removeEmulationPrevention(sei)
	readValue := func() int {
		value := 0
		for len(data) > 0 {
			b := data[0]
			data = data[1:]
			value += int(b)
			if b != 0xff {
				return value
			}
		}
		return -1
	}
	for len(data) > 1 { // the last byte holds the RBSP stop bit
		kind, size := readValue(), readValue()
		if size < 0 || size >= len(data) {
			return false
		}
		if kind == 6 && size > 0 && data[0]&0x80 != 0 { // Exp-Golomb code for zero
			return true
		}
		data = data[size:]
	}
	return false
}

func (d *tsReader) flushAudio() {
	pes := d.aPES
	d.aPES = d.aPES[:0]
	pts, _, payload, ok := parsePES(pes)
	if !ok || len(payload) == 0 {
		return
	}
	if d.aType != tsStreamAAC {
		if d.audio == nil {
			meta := &InitTrackMeta{Timescale: 1000, Codec: "mp3"}
			if cfg, _, ok := parseMP3FrameHeader(payload); ok {
				meta.AudioObjectType = cfg.objectTypeIndication
				meta.ChannelConfig = uint8(cfg.channels)
				meta.SampleRate = cfg.sampleRate
				meta.SamplesPerFrame = cfg.samplesPerFrame
			}
			d.audio = meta
		}
		t := d.ms(pts)
		d.ready = append(d.ready, flvFrame{dts: t, pts: t, data: append([]byte(nil), payload...)})
		return
	}
	for off, i := 0, 0; off+7 <= len(payload); i++ {
		cfg, hdrLen, frameLen, ok := parseADTSHeader(payload[off:])
		if !ok || off+frameLen > len(payload) {
			return
		}
		if a := d.audio; a == nil || a.AudioObjectType != cfg.audioObjectType || a.SampleRateIndex != cfg.freqIdx || a.ChannelConfig != cfg.asc[1]>>3&0x0f {
			d.audio = &InitTrackMeta{Timescale: 1000, Codec: "aac", AudioObjectType: cfg.audioObjectType, SampleRateIndex: cfg.freqIdx, ChannelConfig: cfg.asc[1] >> 3 & 0x0f}
		}
		t := d.ms(pts + int64(i)*aacFrameSamples*90000/int64(cfg.sampleRate))
		d.ready = append(d.ready, flvFrame{dts: t, pts: t, data: append([]byte(nil), payload[off+hdrLen:off+frameLen]...)})
		off += frameLen
	}
}
