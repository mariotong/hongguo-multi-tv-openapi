package media

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"io"
	"sort"
	"strings"
)

// UMP part IDs from YouTube's video_streaming.UMPPartId specification.
const (
	umpPartMediaHeader             = 20
	umpPartMedia                   = 21
	umpPartMediaEnd                = 22
	umpPartLiveMetadata            = 31
	umpPartNextRequestPolicy       = 35
	umpPartFormatInitMetadata      = 42
	umpPartSabrRedirect            = 43
	umpPartSabrError               = 44
	umpPartSabrSeek                = 45
	umpPartReloadPlayerResponse    = 46
	umpPartSabrContextUpdate       = 57
	umpPartStreamProtectionStatus  = 58
	umpPartSabrContextSendingPol   = 59
	umpPartCuepointList            = 69
)

// sabrAdBreak is a server-stitched ad slot a CUEPOINT_LIST announces. Sent
// back as an SsapPlaybackInfo in the state RATECONTROL_CLIENT, it tells the
// server the client will not play that ad, so the server carries on with the
// video instead of holding it back for the ad.
type sabrAdBreak struct {
	id      string
	stop    bool // the slot is over: forget it
	startMs int64
	durMs   int64
}

const sabrAdStateRateControlClient = 11

// SABR EnabledTrackTypes bitfield values.
const (
	sabrTrackVideoAndAudio = 0
	sabrTrackAudioOnly     = 1
	sabrTrackVideoOnly     = 2
)

// SABR StreamProtectionStatus values.
const (
	sabrProtectionOK       = 1
	sabrProtectionPending  = 2
	sabrProtectionRejected = 3
)

// SABR context write policy values.
const (
	sabrWriteOverwrite    = 1
	sabrWriteKeepExisting = 2
)

// Protobuf wire types.
const (
	pbWireVarint = 0
	pbWireI64    = 1
	pbWireLen    = 2
	pbWireI32    = 5
)

var errShortUMP = errors.New("media: truncated UMP/protobuf buffer")

// pbWriter builds protobuf wire-format messages with zero external dependencies.
type pbWriter struct {
	buf []byte
}

func appendPBVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func (w *pbWriter) tag(field, wire int) {
	w.buf = appendPBVarint(w.buf, uint64(field)<<3|uint64(wire))
}

func (w *pbWriter) varint(field int, v uint64) {
	w.tag(field, pbWireVarint)
	w.buf = appendPBVarint(w.buf, v)
}

func (w *pbWriter) bytes(field int, b []byte) {
	w.tag(field, pbWireLen)
	w.buf = appendPBVarint(w.buf, uint64(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *pbWriter) str(field int, s string) {
	w.bytes(field, []byte(s))
}

func (w *pbWriter) msg(field int, fn func(*pbWriter)) {
	var sub pbWriter
	fn(&sub)
	w.bytes(field, sub.buf)
}

type pbField struct {
	field  int
	wire   int
	varint uint64
	bytes  []byte
}

func readPBVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

func parsePBFields(b []byte) ([]pbField, error) {
	var out []pbField
	for len(b) > 0 {
		key, n := readPBVarint(b)
		if n == 0 {
			return out, errShortUMP
		}
		b = b[n:]
		f := pbField{field: int(key >> 3), wire: int(key & 7)}
		switch f.wire {
		case pbWireVarint:
			v, vn := readPBVarint(b)
			if vn == 0 {
				return out, errShortUMP
			}
			f.varint, b = v, b[vn:]
		case pbWireI64:
			if len(b) < 8 {
				return out, errShortUMP
			}
			f.varint, b = binary.LittleEndian.Uint64(b[:8]), b[8:]
		case pbWireI32:
			if len(b) < 4 {
				return out, errShortUMP
			}
			f.varint, b = uint64(binary.LittleEndian.Uint32(b[:4])), b[4:]
		case pbWireLen:
			sz, sn := readPBVarint(b)
			if sn == 0 {
				return out, errShortUMP
			}
			b = b[sn:]
			if uint64(len(b)) < sz {
				return out, errShortUMP
			}
			f.bytes, b = b[:sz], b[sz:]
		default:
			return out, errShortUMP
		}
		out = append(out, f)
	}
	return out, nil
}

// umpVarintLen is the width of the UMP varint its first byte b0 starts:
// its leading 1-bits encode 1..5.
func umpVarintLen(b0 byte) int {
	switch {
	case b0 < 0x80:
		return 1
	case b0 < 0xc0:
		return 2
	case b0 < 0xe0:
		return 3
	case b0 < 0xf0:
		return 4
	}
	return 5
}

// readUMPVarint decodes YouTube's UMP varint encoding.
func readUMPVarint(b []byte) (uint64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	b0 := b[0]
	n := umpVarintLen(b0)
	if len(b) < n {
		return 0, 0
	}
	switch n {
	case 1:
		return uint64(b0), 1
	case 2:
		return uint64(b0&0x3f) | uint64(b[1])<<6, 2
	case 3:
		return uint64(b0&0x1f) | uint64(b[1])<<5 | uint64(b[2])<<13, 3
	case 4:
		return uint64(b0&0x0f) | uint64(b[1])<<4 | uint64(b[2])<<12 | uint64(b[3])<<20, 4
	default:
		return uint64(binary.LittleEndian.Uint32(b[1:5])), 5
	}
}

func appendUMPVarint(dst []byte, v uint64) []byte {
	switch {
	case v < 1<<7:
		return append(dst, byte(v))
	case v < 1<<14:
		return append(dst, byte(0x80|(v&0x3f)), byte(v>>6))
	case v < 1<<21:
		return append(dst, byte(0xc0|(v&0x1f)), byte(v>>5), byte(v>>13))
	case v < 1<<28:
		return append(dst, byte(0xe0|(v&0x0f)), byte(v>>4), byte(v>>12), byte(v>>20))
	default:
		var tmp [5]byte
		tmp[0] = 0xf0
		binary.LittleEndian.PutUint32(tmp[1:], uint32(v))
		return append(dst, tmp[:]...)
	}
}

type umpPart struct {
	typ  int
	data []byte
}

// readUMPPart reads the next part of a UMP stream: io.EOF only where the
// stream ends between two parts.
func readUMPPart(r *bufio.Reader) (umpPart, error) {
	varint := func() (uint64, error) {
		b0, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		var buf [5]byte
		buf[0] = b0
		n := umpVarintLen(b0)
		if _, err := io.ReadFull(r, buf[1:n]); err != nil {
			return 0, err
		}
		v, _ := readUMPVarint(buf[:n])
		return v, nil
	}
	typ, err := varint()
	if err != nil {
		return umpPart{}, err
	}
	sz, err := varint()
	if err == nil && sz > sabrMaxResponseBytes {
		err = errShortUMP
	}
	var data []byte
	if err == nil {
		data = make([]byte, sz)
		_, err = io.ReadFull(r, data)
	}
	if err != nil {
		if err == io.EOF {
			err = errShortUMP
		}
		return umpPart{}, err
	}
	return umpPart{typ: int(typ), data: data}, nil
}

func writeUMPParts(parts []umpPart) []byte {
	var out []byte
	for _, p := range parts {
		out = appendUMPVarint(out, uint64(p.typ))
		out = appendUMPVarint(out, uint64(len(p.data)))
		out = append(out, p.data...)
	}
	return out
}

type sabrBufferedRange struct {
	track    SABRTrack
	startSeg int
	endSeg   int
	startMs  int64
	durMs    int64
}

type sabrRequestParams struct {
	playerTimeMs       int64
	elapsedWallMs      int64
	bandwidthBps       int64
	enabledTrackTypes  int
	video              SABRTrack
	audio              *SABRTrack
	videoInitialized   bool
	audioInitialized   bool
	bufferedRanges     []sabrBufferedRange
	ustreamerConfig    []byte
	clientNameID       int
	clientVersion      string
	poToken            []byte
	playbackCookie     []byte
	adSkips            []sabrAdBreak
	sabrContexts       map[int][]byte
	activeContextTypes map[int]bool
}

func sabrVideoCodecEnum(t SABRTrack) uint64 {
	low := strings.ToLower(t.Codecs + " " + t.MimeType)
	switch {
	case strings.Contains(low, "av01"):
		return 8 // AV1
	case strings.Contains(low, "vp9") || strings.Contains(low, "vp09"):
		return 4 // VP9
	default:
		return 2 // H.264 / AVC
	}
}

func sabrAudioCodecEnum(t SABRTrack) uint64 {
	low := strings.ToLower(t.Codecs + " " + t.MimeType)
	if strings.Contains(low, "opus") {
		return 3
	}
	return 1 // AAC / mp4a
}

func writeSABRFormatID(w *pbWriter, t SABRTrack) {
	if t.Itag > 0 {
		w.varint(1, uint64(t.Itag))
	}
	if t.LastModified > 0 {
		w.varint(2, t.LastModified)
	}
	if t.Xtags != "" {
		w.str(3, t.Xtags)
	}
}

func encodeSABRRequest(p sabrRequestParams) []byte {
	var w pbWriter

	// field 1: ClientAbrState
	w.msg(1, func(c *pbWriter) {
		if p.video.Height > 0 {
			c.varint(21, uint64(p.video.Height)) // sticky_resolution
		}
		c.varint(22, 0) // client_viewport_is_flexible = false
		bw := p.bandwidthBps
		if bw <= 0 {
			bw = 8_000_000
		}
		c.varint(23, uint64(bw))
		c.varint(28, uint64(max(0, p.playerTimeMs)))
		c.varint(29, uint64(max(0, p.elapsedWallMs))) // time_since_last_seek
		c.varint(34, 2)                               // visibility
		c.varint(36, uint64(max(0, p.elapsedWallMs))) // elapsed_wall_time_ms
		c.varint(39, uint64(max(0, p.elapsedWallMs))) // time_since_last_action_ms
		c.varint(40, uint64(p.enabledTrackTypes))
		if p.audio != nil && p.audio.IsDRC {
			c.varint(46, 1)
		} else {
			c.varint(46, 0)
		}
		if p.audio != nil && p.audio.AudioTrackID != "" {
			c.str(69, p.audio.AudioTrackID)
		}
		c.varint(71, 1) // enable_sabr_host_fallback

		// field 38: MediaCapabilities
		c.msg(38, func(mc *pbWriter) {
			mc.msg(1, func(vc *pbWriter) {
				vc.varint(1, sabrVideoCodecEnum(p.video))
				vc.varint(2, 1) // efficient
				if p.video.Height > 0 {
					vc.varint(3, uint64(p.video.Height))
				}
				if p.video.Width > 0 {
					vc.varint(4, uint64(p.video.Width))
				}
				fps := p.video.FPS
				if fps <= 0 {
					fps = 30
				}
				vc.varint(11, uint64(fps))
				br := p.video.Bitrate
				if br <= 0 {
					br = 2_000_000
				}
				vc.varint(12, uint64(br))
				if p.video.IsHDR {
					vc.varint(15, 1)
				}
			})
			if p.audio != nil {
				mc.msg(2, func(ac *pbWriter) {
					ac.varint(1, sabrAudioCodecEnum(*p.audio))
					ch := p.audio.AudioChannels
					if ch <= 0 {
						ch = 2
					}
					ac.varint(2, uint64(ch))
				})
			}
			mc.varint(5, 3) // hdr_mode_bitmask
		})
	})

	// field 2: initialization_format_ids
	if p.videoInitialized {
		w.msg(2, func(sub *pbWriter) { writeSABRFormatID(sub, p.video) })
	}
	if p.audio != nil && p.audioInitialized {
		w.msg(2, func(sub *pbWriter) { writeSABRFormatID(sub, *p.audio) })
	}

	// field 3: buffered_ranges
	for _, br := range p.bufferedRanges {
		if br.endSeg <= 0 {
			continue
		}
		startSeg := max(1, br.startSeg)
		startMs := max(0, br.startMs)
		durMs := max(1, br.durMs)
		w.msg(3, func(m *pbWriter) {
			m.msg(1, func(sub *pbWriter) { writeSABRFormatID(sub, br.track) })
			m.varint(2, uint64(startMs))
			m.varint(3, uint64(durMs))
			m.varint(4, uint64(startSeg))
			m.varint(5, uint64(br.endSeg))
			m.msg(6, func(tr *pbWriter) {
				tr.varint(1, uint64(startMs))
				tr.varint(2, uint64(durMs))
				tr.varint(3, 1000)
			})
		})
	}

	// field 5: video_playback_ustreamer_config
	if len(p.ustreamerConfig) > 0 {
		w.bytes(5, p.ustreamerConfig)
	}

	// field 16: selected_audio_format_ids
	if p.audio != nil {
		w.msg(16, func(sub *pbWriter) { writeSABRFormatID(sub, *p.audio) })
	}
	// field 17: selected_video_format_ids
	w.msg(17, func(sub *pbWriter) { writeSABRFormatID(sub, p.video) })

	// field 19: streamer_context
	w.msg(19, func(sc *pbWriter) {
		clientID := p.clientNameID
		if clientID <= 0 {
			clientID = 1 // WEB
		}
		clientVer := p.clientVersion
		if clientVer == "" {
			clientVer = "2.20261125.00.00"
		}
		sc.msg(1, func(ci *pbWriter) {
			ci.str(1, "en")
			ci.varint(16, uint64(clientID))
			ci.str(17, clientVer)
		})
		if len(p.poToken) > 0 {
			sc.bytes(2, p.poToken)
		}
		if len(p.playbackCookie) > 0 {
			sc.bytes(3, p.playbackCookie)
		}
		if len(p.sabrContexts) > 0 {
			types := make([]int, 0, len(p.sabrContexts))
			for t := range p.sabrContexts {
				types = append(types, t)
			}
			sort.Ints(types)
			for _, t := range types {
				val := p.sabrContexts[t]
				if p.activeContextTypes[t] {
					sc.msg(5, func(cu *pbWriter) {
						cu.varint(1, uint64(t))
						cu.bytes(2, val)
					})
				} else {
					sc.varint(6, uint64(t))
				}
			}
		}
	})

	// field 24: ssap_playback_infos, the ad slots the client declines.
	for _, ad := range p.adSkips {
		w.msg(24, func(s *pbWriter) {
			s.str(7, ad.id)
			s.varint(8, sabrAdStateRateControlClient)
			s.varint(10, uint64(max(0, ad.startMs)))
			s.varint(11, uint64(max(0, ad.durMs)))
		})
	}

	return w.buf
}

// decodeSABRCuepointList reads the ad slots of a CUEPOINT_LIST part.
func decodeSABRCuepointList(b []byte) []sabrAdBreak {
	var out []sabrAdBreak
	infos, _ := parsePBFields(b)
	for _, info := range infos {
		if info.field != 1 || info.wire != pbWireLen {
			continue
		}
		var ad sabrAdBreak
		var playheadSec, totalSec float64
		var startTicks, timescale int64
		fields, _ := parsePBFields(info.bytes)
		for _, f := range fields {
			switch f.field {
			case 1: // Cuepoint
				cue, _ := parsePBFields(f.bytes)
				for _, c := range cue {
					switch c.field {
					case 2:
						ad.stop = c.varint == 3 // CuepointEvent STOP
					case 3:
						totalSec = math.Float64frombits(c.varint)
					case 4:
						playheadSec = math.Float64frombits(c.varint)
					case 6:
						ad.id = string(c.bytes)
					}
				}
			case 4: // TimeRange
				tr, _ := parsePBFields(f.bytes)
				for _, t := range tr {
					switch t.field {
					case 1:
						startTicks = int64(t.varint)
					case 3:
						timescale = int64(t.varint)
					}
				}
			}
		}
		if ad.id == "" {
			continue
		}
		if timescale <= 0 {
			timescale = 1000
		}
		ad.startMs = startTicks*1000/timescale - int64(playheadSec*1000)
		ad.durMs = int64(totalSec * 1000)
		out = append(out, ad)
	}
	return out
}

type sabrMediaHeader struct {
	headerID        uint32
	videoID         string
	itag            int
	xtags           string
	compressionType int
	isInit          bool
	segNum          int
	startMs         int64
	durMs           int64
}

func decodeSABRMediaHeader(b []byte) sabrMediaHeader {
	var h sabrMediaHeader
	fields, _ := parsePBFields(b)
	var startT, durT, scale int64
	for _, f := range fields {
		switch f.field {
		case 1:
			h.headerID = uint32(f.varint)
		case 2:
			h.videoID = string(f.bytes)
		case 3:
			h.itag = int(f.varint)
		case 5:
			h.xtags = string(f.bytes)
		case 7:
			h.compressionType = int(f.varint)
		case 8:
			h.isInit = f.varint != 0
		case 9:
			h.segNum = int(f.varint)
		case 11:
			h.startMs = int64(f.varint)
		case 12:
			h.durMs = int64(f.varint)
		case 13:
			if h.itag == 0 {
				sub, _ := parsePBFields(f.bytes)
				for _, sf := range sub {
					if sf.field == 1 {
						h.itag = int(sf.varint)
					} else if sf.field == 3 && h.xtags == "" {
						h.xtags = string(sf.bytes)
					}
				}
			}
		case 15:
			sub, _ := parsePBFields(f.bytes)
			for _, tf := range sub {
				switch tf.field {
				case 1:
					startT = int64(tf.varint)
				case 2:
					durT = int64(tf.varint)
				case 3:
					scale = int64(tf.varint)
				}
			}
		}
	}
	if scale > 0 {
		if h.startMs == 0 && startT > 0 {
			h.startMs = startT * 1000 / scale
		}
		if h.durMs == 0 && durT > 0 {
			h.durMs = durT * 1000 / scale
		}
	}
	return h
}

type sabrFormatInitMeta struct {
	videoID      string
	itag         int
	endTimeMs    int64
	endSegNum    int
	mimeType     string
	endTimeTicks int64
	endTimescale int64
}

func decodeSABRFormatInitMeta(b []byte) sabrFormatInitMeta {
	var m sabrFormatInitMeta
	fields, _ := parsePBFields(b)
	for _, f := range fields {
		switch f.field {
		case 1:
			m.videoID = string(f.bytes)
		case 2:
			sub, _ := parsePBFields(f.bytes)
			for _, sf := range sub {
				if sf.field == 1 {
					m.itag = int(sf.varint)
				}
			}
		case 3:
			m.endTimeMs = int64(f.varint)
		case 4:
			m.endSegNum = int(f.varint)
		case 5:
			m.mimeType = string(f.bytes)
		case 9:
			m.endTimeTicks = int64(f.varint)
		case 10:
			m.endTimescale = int64(f.varint)
		}
	}
	return m
}

func (m sabrFormatInitMeta) durationSec() float64 {
	if m.endTimeTicks > 0 && m.endTimescale > 0 {
		return float64(m.endTimeTicks) / float64(m.endTimescale)
	}
	if m.endTimeMs > 0 {
		return float64(m.endTimeMs) / 1000.0
	}
	return 0
}

type sabrSegment struct {
	header sabrMediaHeader
	data   []byte
}

type sabrContextUpdate struct {
	typ           int
	value         []byte
	sendByDefault bool
	writePolicy   int
}

type sabrContextPolicy struct {
	start   []int
	stop    []int
	discard []int
}

type sabrParsedResponse struct {
	initMetas          []sabrFormatInitMeta
	segments           []sabrSegment
	redirectURL        string
	playbackCookie     []byte
	backoffMs          int
	sendInitialReq     bool
	protectionState    int
	protectionMaxRetry int
	sabrError          string
	reloadToken        string
	contextUpdates     []sabrContextUpdate
	contextPolicy      sabrContextPolicy
	skippedOtherVideo  int
	liveHeadSeq        int // LiveMetadata: the newest segment the broadcast has, 0 when absent
	adBreaks           []sabrAdBreak
}

func appendPBVarintInts(dst []int, f pbField) []int {
	if f.wire == pbWireVarint {
		return append(dst, int(f.varint))
	}
	if f.wire == pbWireLen {
		b := f.bytes
		for len(b) > 0 {
			v, n := readPBVarint(b)
			if n == 0 {
				break
			}
			dst = append(dst, int(v))
			b = b[n:]
		}
	}
	return dst
}

// decodeSABRStream decodes a SABR response as it arrives, handing each media
// segment, with the response decoded so far, to onSegment once its last byte
// is in, so a player can start on the first ones while the rest still
// downloads. On a read error it returns what came before it with the error.
func decodeSABRStream(r io.Reader, expectVideoID string, onSegment func(sabrSegment, *sabrParsedResponse)) (*sabrParsedResponse, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	res := &sabrParsedResponse{}
	headers := map[uint32]sabrMediaHeader{}
	chunks := map[uint32][]byte{}

	for {
		p, err := readUMPPart(br)
		if err == io.EOF {
			return res, nil
		}
		if err != nil {
			return res, err
		}
		switch p.typ {
		case umpPartFormatInitMetadata:
			m := decodeSABRFormatInitMeta(p.data)
			if expectVideoID == "" || m.videoID == "" || m.videoID == expectVideoID {
				res.initMetas = append(res.initMetas, m)
			}
		case umpPartMediaHeader:
			h := decodeSABRMediaHeader(p.data)
			if expectVideoID == "" || h.videoID == "" || h.videoID == expectVideoID {
				headers[h.headerID] = h
			} else {
				res.skippedOtherVideo++
			}
		case umpPartMedia:
			if len(p.data) > 1 {
				hid := uint32(p.data[0])
				if _, ok := headers[hid]; ok {
					chunks[hid] = append(chunks[hid], p.data[1:]...)
				}
			}
		case umpPartMediaEnd:
			if len(p.data) >= 1 {
				hid := uint32(p.data[0])
				h, ok := headers[hid]
				if !ok {
					continue
				}
				raw := chunks[hid]
				delete(chunks, hid)
				delete(headers, hid)
				if h.compressionType == 1 && len(raw) > 0 {
					if gz, gerr := gzip.NewReader(bytes.NewReader(raw)); gerr == nil {
						if dec, derr := io.ReadAll(io.LimitReader(gz, dashMaxSubsegBytes)); derr == nil {
							raw = dec
						}
						gz.Close()
					}
				}
				if len(raw) > 0 {
					seg := sabrSegment{header: h, data: raw}
					res.segments = append(res.segments, seg)
					if onSegment != nil {
						onSegment(seg, res)
					}
				}
			}
		case umpPartNextRequestPolicy:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				switch f.field {
				case 4:
					res.backoffMs = int(f.varint)
				case 7:
					res.playbackCookie = append([]byte(nil), f.bytes...)
				case 9:
					res.sendInitialReq = f.varint != 0
				}
			}
		case umpPartSabrRedirect:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				if f.field == 1 && len(f.bytes) > 0 {
					res.redirectURL = string(f.bytes)
				}
			}
		case umpPartSabrError:
			fields, _ := parsePBFields(p.data)
			var errType string
			var errCode uint64
			for _, f := range fields {
				if f.field == 1 {
					errType = string(f.bytes)
				} else if f.field == 2 {
					errCode = f.varint
				}
			}
			res.sabrError = fmt.Sprintf("type=%s code=%d", errType, errCode)
		case umpPartReloadPlayerResponse:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				if f.field == 1 && len(f.bytes) > 0 {
					// ReloadPlaybackParams.token is field 1 inside field 1.
					sub, _ := parsePBFields(f.bytes)
					for _, sf := range sub {
						if sf.field == 1 && len(sf.bytes) > 0 {
							res.reloadToken = string(sf.bytes)
						}
					}
					if res.reloadToken == "" {
						res.reloadToken = "reload"
					}
				}
			}
		case umpPartStreamProtectionStatus:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				switch f.field {
				case 1:
					res.protectionState = int(f.varint)
				case 2:
					res.protectionMaxRetry = int(f.varint)
				}
			}
		case umpPartSabrContextUpdate:
			fields, _ := parsePBFields(p.data)
			var u sabrContextUpdate
			for _, f := range fields {
				switch f.field {
				case 1:
					u.typ = int(f.varint)
				case 3:
					u.value = append([]byte(nil), f.bytes...)
				case 4:
					u.sendByDefault = f.varint != 0
				case 5:
					u.writePolicy = int(f.varint)
				}
			}
			if u.typ != 0 && len(u.value) > 0 {
				res.contextUpdates = append(res.contextUpdates, u)
			}
		case umpPartCuepointList:
			res.adBreaks = append(res.adBreaks, decodeSABRCuepointList(p.data)...)
		case umpPartLiveMetadata:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				if f.field == 3 && f.wire == pbWireVarint {
					res.liveHeadSeq = int(f.varint)
				}
			}
		case umpPartSabrContextSendingPol:
			fields, _ := parsePBFields(p.data)
			for _, f := range fields {
				switch f.field {
				case 1:
					res.contextPolicy.start = appendPBVarintInts(res.contextPolicy.start, f)
				case 2:
					res.contextPolicy.stop = appendPBVarintInts(res.contextPolicy.stop, f)
				case 3:
					res.contextPolicy.discard = appendPBVarintInts(res.contextPolicy.discard, f)
				}
			}
		}
	}
}
