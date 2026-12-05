package media

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// SIDXRef describes one media subsegment indexed by an ISO-BMFF sidx box.
type SIDXRef struct {
	Offset        uint64
	Size          uint64
	Duration      uint32
	StartsWithSAP bool
	SAPType       uint8
}

// SIDX holds the parsed ISO-BMFF Segment Index box for one fMP4 track.
type SIDX struct {
	Timescale                uint32
	EarliestPresentationTime uint64
	Refs                     []SIDXRef
}

// InitTrackMeta holds codec parameters and timing metadata extracted from an
// fMP4 initialization segment (ftyp + moov).
type InitTrackMeta struct {
	TrackID               uint32
	Timescale             uint32
	MovieTimescale        uint32
	MediaTimeOffset       int64 // elst media_time in Timescale ticks (subtracted from presentation time)
	EditDelayTicks        int64 // elst empty-edit delay converted to Timescale ticks (added to presentation time)
	DefaultSampleDuration uint32
	DefaultSampleSize     uint32
	DefaultSampleFlags    uint32

	Codec         string // "avc", "hevc", "av1", "aac", "mp3"
	NALLengthSize int    // 1..4 for AVC/HEVC
	VPS           [][]byte
	SPS           [][]byte
	PPS           [][]byte

	// AAC AudioSpecificConfig fields for 7-byte ADTS headers, or MP3 parameters.
	AudioObjectType uint8
	SampleRateIndex uint8
	ChannelConfig   uint8
	SampleRate      uint32
	SamplesPerFrame uint32
}

// fMP4Sample is one elementary video or audio access unit parsed from a
// moof+mdat fragment.
type fMP4Sample struct {
	DTS    int64 // decode time in track Timescale ticks
	PTS    int64 // presentation time in track Timescale ticks
	Dur    uint32
	IsSync bool
	Data   []byte
}

// ParseByteRange parses a DASH SegmentBase byte range such as "0-983".
func ParseByteRange(s string) (start, end int64, ok bool) {
	s = strings.TrimSpace(s)
	dash := strings.IndexByte(s, '-')
	if dash <= 0 || dash >= len(s)-1 {
		return 0, 0, false
	}
	a, err1 := strconv.ParseInt(strings.TrimSpace(s[:dash]), 10, 64)
	b, err2 := strconv.ParseInt(strings.TrimSpace(s[dash+1:]), 10, 64)
	if err1 != nil || err2 != nil || a < 0 || b < a {
		return 0, 0, false
	}
	return a, b, true
}

// ParseSIDX parses the first ISO-BMFF sidx box (version 0 or 1) within data,
// where data begins at boxStartOffset in the upstream fMP4 file.
func ParseSIDX(data []byte, boxStartOffset uint64) (*SIDX, error) {
	boxes, err := parseBoxes(data, boxStartOffset)
	if err != nil {
		return nil, fmt.Errorf("media: parse sidx container: %w", err)
	}
	for _, box := range boxes {
		if box.typ != fourCC("sidx") {
			continue
		}
		payload := box.payload(data, boxStartOffset)
		if len(payload) < 12 {
			return nil, errors.New("media: truncated sidx header")
		}
		version := payload[0]
		timescale := binary.BigEndian.Uint32(payload[8:12])
		if timescale == 0 {
			return nil, errors.New("media: zero sidx timescale")
		}
		pos := 12
		var (
			ept         uint64
			firstOffset uint64
		)
		switch version {
		case 0:
			if len(payload) < pos+8 {
				return nil, errors.New("media: truncated sidx v0")
			}
			ept = uint64(binary.BigEndian.Uint32(payload[pos : pos+4]))
			firstOffset = uint64(binary.BigEndian.Uint32(payload[pos+4 : pos+8]))
			pos += 8
		case 1:
			if len(payload) < pos+16 {
				return nil, errors.New("media: truncated sidx v1")
			}
			ept = binary.BigEndian.Uint64(payload[pos : pos+8])
			firstOffset = binary.BigEndian.Uint64(payload[pos+8 : pos+16])
			pos += 16
		default:
			return nil, fmt.Errorf("media: unsupported sidx version %d", version)
		}
		if len(payload) < pos+4 {
			return nil, errors.New("media: truncated sidx ref count")
		}
		refCount := int(binary.BigEndian.Uint16(payload[pos+2 : pos+4]))
		pos += 4
		if refCount == 0 {
			return nil, errors.New("media: empty sidx reference list")
		}
		if len(payload) < pos+refCount*12 {
			return nil, errors.New("media: truncated sidx references")
		}
		if box.end() > math.MaxUint64-firstOffset {
			return nil, errors.New("media: sidx first_offset overflow")
		}
		cur := box.end() + firstOffset
		refs := make([]SIDXRef, 0, refCount)
		for range refCount {
			w0 := binary.BigEndian.Uint32(payload[pos : pos+4])
			dur := binary.BigEndian.Uint32(payload[pos+4 : pos+8])
			w2 := binary.BigEndian.Uint32(payload[pos+8 : pos+12])
			pos += 12

			refType := w0 >> 31
			refSize := uint64(w0 & 0x7fffffff)
			if cur > math.MaxUint64-refSize {
				return nil, errors.New("media: sidx reference offset overflow")
			}
			if refType == 0 && refSize > 0 {
				refs = append(refs, SIDXRef{
					Offset:        cur,
					Size:          refSize,
					Duration:      dur,
					StartsWithSAP: (w2 >> 31) != 0,
					SAPType:       uint8((w2 >> 28) & 0x07),
				})
			}
			cur += refSize
		}
		if len(refs) == 0 {
			return nil, errors.New("media: sidx contains no media subsegments")
		}
		return &SIDX{
			Timescale:                timescale,
			EarliestPresentationTime: ept,
			Refs:                     refs,
		}, nil
	}
	return nil, errors.New("media: missing sidx box")
}

// ParseInitTrack extracts timescale, edit-list offsets, trex defaults, and
// AVC/HEVC/AAC codec configuration from an fMP4 init segment (ftyp + moov).
func ParseInitTrack(initData []byte) (*InitTrackMeta, error) {
	return parseInitTrack(initData, true)
}

func parseInitTrack(initData []byte, readCodec bool) (*InitTrackMeta, error) {
	topBoxes, err := parseBoxes(initData, 0)
	if err != nil {
		return nil, fmt.Errorf("media: parse init boxes: %w", err)
	}
	var moovBox *mp4Box
	for i := range topBoxes {
		if topBoxes[i].typ == fourCC("moov") {
			cp := topBoxes[i]
			moovBox = &cp
			break
		}
	}
	if moovBox == nil {
		return nil, errors.New("media: init segment missing moov box")
	}

	moovChildren, err := parseBoxes(moovBox.payload(initData, 0), moovBox.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse moov children: %w", err)
	}

	meta := &InitTrackMeta{MovieTimescale: 1000}
	type trexInfo struct {
		dur   uint32
		size  uint32
		flags uint32
	}
	trexByTrack := map[uint32]trexInfo{}
	var firstTrak *mp4Box

	for i := range moovChildren {
		b := moovChildren[i]
		switch b.typ {
		case fourCC("mvhd"):
			p := b.payload(initData, 0)
			if len(p) >= 16 && p[0] == 0 {
				if ts := binary.BigEndian.Uint32(p[12:16]); ts > 0 {
					meta.MovieTimescale = ts
				}
			} else if len(p) >= 24 && p[0] == 1 {
				if ts := binary.BigEndian.Uint32(p[20:24]); ts > 0 {
					meta.MovieTimescale = ts
				}
			}
		case fourCC("mvex"):
			mvexKids, err := parseBoxes(b.payload(initData, 0), b.payloadOffset())
			if err != nil {
				continue
			}
			for _, kb := range mvexKids {
				if kb.typ != fourCC("trex") {
					continue
				}
				p := kb.payload(initData, 0)
				if len(p) < 24 {
					continue
				}
				tid := binary.BigEndian.Uint32(p[4:8])
				trexByTrack[tid] = trexInfo{
					dur:   binary.BigEndian.Uint32(p[12:16]),
					size:  binary.BigEndian.Uint32(p[16:20]),
					flags: binary.BigEndian.Uint32(p[20:24]),
				}
			}
		case fourCC("trak"):
			if firstTrak == nil {
				cp := b
				firstTrak = &cp
			}
		}
	}
	if firstTrak == nil {
		return nil, errors.New("media: moov missing trak box")
	}

	trakKids, err := parseBoxes(firstTrak.payload(initData, 0), firstTrak.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse trak: %w", err)
	}
	var (
		edtsBox *mp4Box
		mdiaBox *mp4Box
	)
	for i := range trakKids {
		b := trakKids[i]
		switch b.typ {
		case fourCC("tkhd"):
			p := b.payload(initData, 0)
			if len(p) >= 16 && p[0] == 0 {
				meta.TrackID = binary.BigEndian.Uint32(p[12:16])
			} else if len(p) >= 24 && p[0] == 1 {
				meta.TrackID = binary.BigEndian.Uint32(p[20:24])
			}
		case fourCC("edts"):
			cp := b
			edtsBox = &cp
		case fourCC("mdia"):
			cp := b
			mdiaBox = &cp
		}
	}
	if tr, ok := trexByTrack[meta.TrackID]; ok {
		meta.DefaultSampleDuration = tr.dur
		meta.DefaultSampleSize = tr.size
		meta.DefaultSampleFlags = tr.flags
	}
	if mdiaBox == nil {
		return nil, errors.New("media: trak missing mdia box")
	}

	mdiaKids, err := parseBoxes(mdiaBox.payload(initData, 0), mdiaBox.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse mdia: %w", err)
	}
	var minfBox *mp4Box
	for i := range mdiaKids {
		b := mdiaKids[i]
		switch b.typ {
		case fourCC("mdhd"):
			p := b.payload(initData, 0)
			if len(p) >= 16 && p[0] == 0 {
				meta.Timescale = binary.BigEndian.Uint32(p[12:16])
			} else if len(p) >= 24 && p[0] == 1 {
				meta.Timescale = binary.BigEndian.Uint32(p[20:24])
			}
		case fourCC("minf"):
			cp := b
			minfBox = &cp
		}
	}
	if meta.Timescale == 0 {
		return nil, errors.New("media: track missing valid mdhd timescale")
	}
	if edtsBox != nil {
		parseInitEditList(initData, *edtsBox, meta)
	}
	if minfBox == nil {
		return nil, errors.New("media: mdia missing minf box")
	}
	if !readCodec {
		return meta, nil
	}

	minfKids, err := parseBoxes(minfBox.payload(initData, 0), minfBox.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse minf: %w", err)
	}
	var stblBox *mp4Box
	for i := range minfKids {
		if minfKids[i].typ == fourCC("stbl") {
			cp := minfKids[i]
			stblBox = &cp
			break
		}
	}
	if stblBox == nil {
		return nil, errors.New("media: minf missing stbl box")
	}

	stblKids, err := parseBoxes(stblBox.payload(initData, 0), stblBox.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse stbl: %w", err)
	}
	for i := range stblKids {
		if stblKids[i].typ == fourCC("stsd") {
			if err := parseInitStsd(stblKids[i].payload(initData, 0), meta); err != nil {
				return nil, err
			}
			break
		}
	}
	if meta.Codec == "" {
		return nil, errors.New("media: unsupported or missing codec in init stsd")
	}
	return meta, nil
}

// extractInitVideoRange inspects an fMP4 init segment's stsd VisualSampleEntry
// colr (nclx) box and returns "PQ" (SMPTE ST 2084), "HLG" (ARIB STD-B67), or
// "" for standard SDR / unknown transfer characteristics.
func extractInitVideoRange(initData []byte) string {
	entries, payload := findInitStsdEntries(initData)
	if len(entries) == 0 {
		return ""
	}
	for _, entry := range entries {
		ep := entry.payload(payload, 0)
		if len(ep) < 78 {
			continue
		}
		kids, err := parseBoxes(ep[78:], 0)
		if err != nil {
			continue
		}
		for _, kb := range kids {
			if kb.typ != fourCC("colr") {
				continue
			}
			cp := kb.payload(ep[78:], 0)
			if len(cp) >= 10 && string(cp[0:4]) == "nclx" {
				tc := binary.BigEndian.Uint16(cp[6:8])
				switch tc {
				case 16:
					return "PQ"
				case 18:
					return "HLG"
				}
			}
		}
	}
	return ""
}

// extractInitAudioChannels inspects an fMP4 audio init segment and returns its
// channel count (e.g. 2 for stereo, 6 for 5.1), or 0 when unavailable.
func extractInitAudioChannels(initData []byte) int {
	if meta, err := ParseInitTrack(initData); err == nil && meta.Codec == "aac" && meta.ChannelConfig > 0 {
		if meta.ChannelConfig == 7 {
			return 8
		}
		return int(meta.ChannelConfig)
	}
	entries, payload := findInitStsdEntries(initData)
	for _, entry := range entries {
		ep := entry.payload(payload, 0)
		if len(ep) >= 18 && (entry.typ == fourCC("mp4a") || entry.typ == fourCC("ec-3") || entry.typ == fourCC("ac-3") || entry.typ == fourCC("fLaC")) {
			if ch := int(binary.BigEndian.Uint16(ep[16:18])); ch > 0 && ch <= 16 {
				return ch
			}
		}
	}
	return 0
}

func findInitStsdEntries(initData []byte) ([]mp4Box, []byte) {
	topBoxes, err := parseBoxes(initData, 0)
	if err != nil {
		return nil, nil
	}
	var walk func(boxes []mp4Box) ([]mp4Box, []byte)
	walk = func(boxes []mp4Box) ([]mp4Box, []byte) {
		for _, b := range boxes {
			switch b.typ {
			case fourCC("moov"), fourCC("trak"), fourCC("mdia"), fourCC("minf"), fourCC("stbl"):
				kids, err := parseBoxes(b.payload(initData, 0), b.payloadOffset())
				if err == nil {
					if ents, raw := walk(kids); len(ents) > 0 {
						return ents, raw
					}
				}
			case fourCC("stsd"):
				p := b.payload(initData, 0)
				if len(p) < 8 {
					return nil, nil
				}
				ents, err := parseBoxes(p[8:], 0)
				if err == nil && len(ents) > 0 {
					return ents, p[8:]
				}
			}
		}
		return nil, nil
	}
	return walk(topBoxes)
}

func parseInitEditList(buf []byte, edts mp4Box, meta *InitTrackMeta) {
	kids, err := parseBoxes(edts.payload(buf, 0), edts.payloadOffset())
	if err != nil {
		return
	}
	for _, b := range kids {
		if b.typ != fourCC("elst") {
			continue
		}
		p := b.payload(buf, 0)
		if len(p) < 8 {
			return
		}
		ver := p[0]
		count := int(binary.BigEndian.Uint32(p[4:8]))
		pos := 8
		for range count {
			var (
				segDur    uint64
				mediaTime int64
			)
			if ver == 1 {
				if pos+20 > len(p) {
					return
				}
				segDur = binary.BigEndian.Uint64(p[pos : pos+8])
				mediaTime = int64(binary.BigEndian.Uint64(p[pos+8 : pos+16]))
				pos += 20
			} else {
				if pos+12 > len(p) {
					return
				}
				segDur = uint64(binary.BigEndian.Uint32(p[pos : pos+4]))
				mediaTime = int64(int32(binary.BigEndian.Uint32(p[pos+4 : pos+8])))
				pos += 12
			}
			if mediaTime == -1 {
				if meta.MovieTimescale > 0 {
					meta.EditDelayTicks += int64(math.Round(float64(segDur) * float64(meta.Timescale) / float64(meta.MovieTimescale)))
				}
				continue
			}
			meta.MediaTimeOffset = mediaTime
			return
		}
	}
}

func parseInitStsd(payload []byte, meta *InitTrackMeta) error {
	if len(payload) < 8 {
		return errors.New("media: truncated stsd")
	}
	entryCount := binary.BigEndian.Uint32(payload[4:8])
	if entryCount == 0 {
		return errors.New("media: empty stsd")
	}
	entries, err := parseBoxes(payload[8:], 0)
	if err != nil {
		return fmt.Errorf("media: parse stsd entries: %w", err)
	}
	for _, entry := range entries {
		ep := entry.payload(payload[8:], 0)
		switch entry.typ {
		case fourCC("avc1"), fourCC("avc3"):
			if len(ep) < 78 {
				return errors.New("media: truncated avc sample entry")
			}
			kids, err := parseBoxes(ep[78:], 0)
			if err != nil {
				return err
			}
			for _, kb := range kids {
				if kb.typ == fourCC("avcC") {
					return parseAVCC(kb.payload(ep[78:], 0), meta)
				}
			}
		case fourCC("hvc1"), fourCC("hev1"):
			if len(ep) < 78 {
				return errors.New("media: truncated hevc sample entry")
			}
			kids, err := parseBoxes(ep[78:], 0)
			if err != nil {
				return err
			}
			for _, kb := range kids {
				if kb.typ == fourCC("hvcC") {
					return parseHVCC(kb.payload(ep[78:], 0), meta)
				}
			}
		case fourCC("av01"):
			// Only the fMP4 muxes carry AV1 (sabrPlan's muxed mode, DownloadSABR):
			// they copy its av1C as it is and need nothing out of it.
			meta.Codec = "av1"
			return nil
		case fourCC("mp4a"):
			if len(ep) < 28 {
				return errors.New("media: truncated mp4a sample entry")
			}
			// QuickTime AudioSampleEntry v1 adds 16 bytes, v2 adds 36 bytes.
			hdrLen := 28
			ver := binary.BigEndian.Uint16(ep[8:10])
			if ver == 1 && len(ep) >= 44 {
				hdrLen = 44
			} else if ver == 2 && len(ep) >= 64 {
				hdrLen = 64
			}
			kids, err := parseBoxes(ep[hdrLen:], 0)
			if err != nil {
				return err
			}
			for _, kb := range kids {
				if kb.typ == fourCC("esds") {
					return parseESDS(kb.payload(ep[hdrLen:], 0), meta)
				}
			}
		default:
			if name, ok := tsUncarriedCodecs[entry.typ]; ok {
				return fmt.Errorf("media: the remux bridge cannot carry %s; pick an H.264/HEVC + AAC track", name)
			}
		}
	}
	return errors.New("media: no supported avc/hevc/av01/mp4a entry in stsd")
}

// tsUncarriedCodecs are the sample entries DASH and SABR sources offer that
// the MPEG-TS bridge has no stream type or framing for.
var tsUncarriedCodecs = map[[4]byte]string{
	fourCC("dvh1"): "Dolby Vision", fourCC("dvhe"): "Dolby Vision",
	fourCC("vp09"): "VP9",
	fourCC("ec-3"): "E-AC-3 (Dolby Digital Plus)", fourCC("ac-3"): "AC-3",
	fourCC("fLaC"): "FLAC", fourCC("Opus"): "Opus",
}

func parseAVCC(p []byte, meta *InitTrackMeta) error {
	if len(p) < 7 {
		return errors.New("media: truncated avcC")
	}
	nalLenSize := int(p[4]&0x03) + 1
	numSPS := int(p[5] & 0x1f)
	pos := 6
	var sps [][]byte
	for range numSPS {
		if pos+2 > len(p) {
			return errors.New("media: truncated avcC SPS length")
		}
		l := int(binary.BigEndian.Uint16(p[pos : pos+2]))
		pos += 2
		if l == 0 || pos+l > len(p) {
			return errors.New("media: truncated avcC SPS data")
		}
		sps = append(sps, append([]byte(nil), p[pos:pos+l]...))
		pos += l
	}
	if pos >= len(p) {
		return errors.New("media: truncated avcC PPS count")
	}
	numPPS := int(p[pos])
	pos++
	var pps [][]byte
	for range numPPS {
		if pos+2 > len(p) {
			return errors.New("media: truncated avcC PPS length")
		}
		l := int(binary.BigEndian.Uint16(p[pos : pos+2]))
		pos += 2
		if l == 0 || pos+l > len(p) {
			return errors.New("media: truncated avcC PPS data")
		}
		pps = append(pps, append([]byte(nil), p[pos:pos+l]...))
		pos += l
	}
	meta.Codec = "avc"
	meta.NALLengthSize = nalLenSize
	meta.SPS = sps
	meta.PPS = pps
	return nil
}

func parseHVCC(p []byte, meta *InitTrackMeta) error {
	if len(p) < 23 {
		return errors.New("media: truncated hvcC")
	}
	nalLenSize := int(p[21]&0x03) + 1
	numArrays := int(p[22])
	pos := 23
	for range numArrays {
		if pos+3 > len(p) {
			return errors.New("media: truncated hvcC array header")
		}
		nalType := p[pos] & 0x3f
		numNalus := int(binary.BigEndian.Uint16(p[pos+1 : pos+3]))
		pos += 3
		for range numNalus {
			if pos+2 > len(p) {
				return errors.New("media: truncated hvcC NALU length")
			}
			l := int(binary.BigEndian.Uint16(p[pos : pos+2]))
			pos += 2
			if l == 0 || pos+l > len(p) {
				return errors.New("media: truncated hvcC NALU data")
			}
			nal := append([]byte(nil), p[pos:pos+l]...)
			pos += l
			switch nalType {
			case 32: // VPS
				meta.VPS = append(meta.VPS, nal)
			case 33: // SPS
				meta.SPS = append(meta.SPS, nal)
			case 34: // PPS
				meta.PPS = append(meta.PPS, nal)
			}
		}
	}
	meta.Codec = "hevc"
	meta.NALLengthSize = nalLenSize
	return nil
}

func parseESDS(payload []byte, meta *InitTrackMeta) error {
	if len(payload) < 6 {
		return errors.New("media: truncated esds")
	}
	asc, ok := findAudioSpecificConfig(payload[4:])
	if !ok {
		return errors.New("media: missing AudioSpecificConfig in esds")
	}
	return parseASC(asc, meta)
}

// parseASC reads an AAC AudioSpecificConfig into meta.
func parseASC(asc []byte, meta *InitTrackMeta) error {
	if len(asc) < 2 {
		return errors.New("media: truncated AudioSpecificConfig")
	}
	aot := (asc[0] >> 3) & 0x1f
	freqIdx := ((asc[0] & 0x07) << 1) | (asc[1] >> 7)
	chCfg := (asc[1] >> 3) & 0x0f
	if aot == 0 {
		aot = 2 // default AAC-LC
	}
	meta.Codec = "aac"
	meta.AudioObjectType = aot
	meta.SampleRateIndex = freqIdx
	meta.ChannelConfig = chCfg
	return nil
}

func findAudioSpecificConfig(b []byte) ([]byte, bool) {
	pos := 0
	for pos < len(b) {
		tag := b[pos]
		pos++
		size, n, ok := readDescriptorLen(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		if pos+size > len(b) {
			size = len(b) - pos
		}
		body := b[pos : pos+size]
		pos += size

		switch tag {
		case 0x03: // ES_DescrTag
			if len(body) < 3 {
				continue
			}
			flags := body[2]
			sub := 3
			if flags&0x80 != 0 {
				sub += 2
			}
			if flags&0x40 != 0 {
				if sub >= len(body) {
					continue
				}
				sub += 1 + int(body[sub])
			}
			if flags&0x20 != 0 {
				sub += 2
			}
			if sub < len(body) {
				if asc, ok := findAudioSpecificConfig(body[sub:]); ok {
					return asc, true
				}
			}
		case 0x04: // DecoderConfigDescrTag
			if len(body) > 13 {
				if asc, ok := findAudioSpecificConfig(body[13:]); ok {
					return asc, true
				}
			}
		case 0x05: // DecSpecificInfoTag
			if len(body) >= 2 {
				return body, true
			}
		}
	}
	return nil, false
}

func readDescriptorLen(b []byte) (size, consumed int, ok bool) {
	for i := 0; i < 4 && i < len(b); i++ {
		c := b[i]
		size = (size << 7) | int(c&0x7f)
		consumed = i + 1
		if c&0x80 == 0 {
			return size, consumed, true
		}
	}
	return 0, 0, false
}

// ParseMoofSegment parses one or more moof+mdat pairs inside a subsegment byte
// slice and returns elementary samples with exact decode/presentation times in
// meta.Timescale ticks.
func ParseMoofSegment(segData []byte, meta *InitTrackMeta) ([]fMP4Sample, error) {
	if meta == nil || meta.Timescale == 0 {
		return nil, errors.New("media: invalid init track metadata")
	}
	boxes, err := parseBoxes(segData, 0)
	if err != nil {
		return nil, fmt.Errorf("media: parse fragment boxes: %w", err)
	}

	var out []fMP4Sample
	for i := 0; i < len(boxes); i++ {
		if boxes[i].typ != fourCC("moof") {
			continue
		}
		moof := boxes[i]
		var mdat *mp4Box
		for j := i + 1; j < len(boxes); j++ {
			if boxes[j].typ == fourCC("mdat") {
				cp := boxes[j]
				mdat = &cp
				break
			}
			if boxes[j].typ == fourCC("moof") {
				break
			}
		}
		moofKids, err := parseBoxes(moof.payload(segData, 0), moof.payloadOffset())
		if err != nil {
			return nil, fmt.Errorf("media: parse moof: %w", err)
		}
		for _, kb := range moofKids {
			if kb.typ != fourCC("traf") {
				continue
			}
			samples, err := parseDashTraf(segData, moof, kb, mdat, meta)
			if err != nil {
				return nil, err
			}
			out = append(out, samples...)
		}
	}
	return out, nil
}

func parseDashTraf(segData []byte, moof, traf mp4Box, mdat *mp4Box, meta *InitTrackMeta) ([]fMP4Sample, error) {
	kids, err := parseBoxes(traf.payload(segData, 0), traf.payloadOffset())
	if err != nil {
		return nil, fmt.Errorf("media: parse traf: %w", err)
	}
	var (
		tfhd     *mp4Box
		tfdt     *mp4Box
		trunList []mp4Box
	)
	for i := range kids {
		b := kids[i]
		switch b.typ {
		case fourCC("tfhd"):
			cp := b
			tfhd = &cp
		case fourCC("tfdt"):
			cp := b
			tfdt = &cp
		case fourCC("trun"):
			trunList = append(trunList, b)
		}
	}
	if tfhd == nil || len(trunList) == 0 {
		return nil, nil
	}

	p := tfhd.payload(segData, 0)
	if len(p) < 8 {
		return nil, errors.New("media: truncated tfhd")
	}
	if meta.TrackID != 0 && binary.BigEndian.Uint32(p[4:8]) != meta.TrackID {
		return nil, nil
	}
	flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
	pos := 8

	baseDataOffset := moof.offset
	hasBaseOffset := false
	if flags&0x020000 != 0 { // default-base-is-moof
		baseDataOffset = moof.offset
		hasBaseOffset = true
	}
	if flags&0x000001 != 0 { // base-data-offset-present
		if pos+8 > len(p) {
			return nil, errors.New("media: truncated tfhd base_data_offset")
		}
		baseDataOffset = binary.BigEndian.Uint64(p[pos : pos+8])
		hasBaseOffset = true
		pos += 8
	}
	if flags&0x000002 != 0 { // sample-description-index-present
		pos += 4
	}
	defDur := meta.DefaultSampleDuration
	if flags&0x000008 != 0 {
		if pos+4 > len(p) {
			return nil, errors.New("media: truncated tfhd default_sample_duration")
		}
		defDur = binary.BigEndian.Uint32(p[pos : pos+4])
		pos += 4
	}
	defSize := meta.DefaultSampleSize
	if flags&0x000010 != 0 {
		if pos+4 > len(p) {
			return nil, errors.New("media: truncated tfhd default_sample_size")
		}
		defSize = binary.BigEndian.Uint32(p[pos : pos+4])
		pos += 4
	}
	defFlags := meta.DefaultSampleFlags
	if flags&0x000020 != 0 {
		if pos+4 > len(p) {
			return nil, errors.New("media: truncated tfhd default_sample_flags")
		}
		defFlags = binary.BigEndian.Uint32(p[pos : pos+4])
	}

	var curDTS int64
	if tfdt != nil {
		tp := tfdt.payload(segData, 0)
		if len(tp) >= 8 && tp[0] == 0 {
			curDTS = int64(binary.BigEndian.Uint32(tp[4:8]))
		} else if len(tp) >= 12 && tp[0] == 1 {
			curDTS = int64(binary.BigEndian.Uint64(tp[4:12]))
		}
	}

	var (
		out         []fMP4Sample
		implicitPos uint64
	)
	if mdat != nil {
		implicitPos = mdat.payloadOffset()
	}

	for _, trun := range trunList {
		tp := trun.payload(segData, 0)
		if len(tp) < 8 {
			return nil, errors.New("media: truncated trun")
		}
		ver := tp[0]
		tFlags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
		count := int(binary.BigEndian.Uint32(tp[4:8]))
		tPos := 8

		var dataPos uint64
		if tFlags&0x000001 != 0 { // data-offset-present
			if tPos+4 > len(tp) {
				return nil, errors.New("media: truncated trun data_offset")
			}
			rel := int64(int32(binary.BigEndian.Uint32(tp[tPos : tPos+4])))
			tPos += 4
			base := int64(baseDataOffset)
			if !hasBaseOffset {
				base = int64(moof.offset)
			}
			if base+rel < 0 {
				return nil, errors.New("media: negative trun sample offset")
			}
			dataPos = uint64(base + rel)
			// Some muxers write absolute file base_data_offset; fall back to mdat
			// payload when computed offset lies outside the local subsegment slice.
			if dataPos >= uint64(len(segData)) && mdat != nil {
				dataPos = implicitPos
			}
		} else {
			dataPos = implicitPos
		}

		firstFlags := defFlags
		hasFirstFlags := false
		if tFlags&0x000004 != 0 {
			if tPos+4 > len(tp) {
				return nil, errors.New("media: truncated trun first_sample_flags")
			}
			firstFlags = binary.BigEndian.Uint32(tp[tPos : tPos+4])
			hasFirstFlags = true
			tPos += 4
		}

		for i := range count {
			dur := defDur
			if tFlags&0x000100 != 0 {
				if tPos+4 > len(tp) {
					return nil, errors.New("media: truncated trun sample_duration")
				}
				dur = binary.BigEndian.Uint32(tp[tPos : tPos+4])
				tPos += 4
			}
			sz := defSize
			if tFlags&0x000200 != 0 {
				if tPos+4 > len(tp) {
					return nil, errors.New("media: truncated trun sample_size")
				}
				sz = binary.BigEndian.Uint32(tp[tPos : tPos+4])
				tPos += 4
			}
			sFlags := defFlags
			if i == 0 && hasFirstFlags {
				sFlags = firstFlags
			}
			if tFlags&0x000400 != 0 {
				if tPos+4 > len(tp) {
					return nil, errors.New("media: truncated trun sample_flags")
				}
				sFlags = binary.BigEndian.Uint32(tp[tPos : tPos+4])
				tPos += 4
			}
			var cto int64
			if tFlags&0x000800 != 0 {
				if tPos+4 > len(tp) {
					return nil, errors.New("media: truncated trun composition_time_offset")
				}
				rawCTO := binary.BigEndian.Uint32(tp[tPos : tPos+4])
				if ver == 0 {
					cto = int64(rawCTO)
				} else {
					cto = int64(int32(rawCTO))
				}
				tPos += 4
			}

			endPos := dataPos + uint64(sz)
			if endPos > uint64(len(segData)) || endPos < dataPos {
				return nil, errors.New("media: trun sample exceeds segment buffer")
			}
			isSync := (sFlags & 0x00010000) == 0 // sample_is_non_sync_sample == 0
			out = append(out, fMP4Sample{
				DTS:    curDTS,
				PTS:    curDTS + cto,
				Dur:    dur,
				IsSync: isSync,
				Data:   segData[dataPos:endPos],
			})
			dataPos = endPos
			implicitPos = endPos
			curDTS += int64(dur)
		}
	}
	return out, nil
}
