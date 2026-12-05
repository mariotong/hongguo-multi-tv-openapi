package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	tsPacketSize = 188
	tsPIDPAT     = 0x0000
	tsPIDPMT     = 0x1000
	tsPIDVideo   = 0x0100
	tsPIDAudio   = 0x0101

	tsStreamAVC  = 0x1B
	tsStreamHEVC = 0x24
	tsStreamAAC  = 0x0F
	tsStreamMP3  = 0x03 // MPEG-1 audio, as FFmpeg marks MP3

	// Positive 90 kHz base offset (1.4 s, matching FFmpeg's mpegts muxdelay)
	// ensures DTS/PTS never underflow below zero after elst trimming or B-frame
	// composition offsets.
	tsBasePTS90k = int64(126000)
)

var (
	annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}
	h264AUD         = []byte{0x00, 0x00, 0x00, 0x01, 0x09, 0xF0}
	h265AUD         = []byte{0x00, 0x00, 0x00, 0x01, 0x46, 0x01, 0x50}
)

type tsSample struct {
	isVideo bool
	dts90k  int64
	pts90k  int64
	isSync  bool
	payload []byte
}

// muxDASHSegmentToTS muxes one fMP4 video subsegment and its aligned AAC audio
// samples into a single-program ISO/IEC 13818-1 MPEG-TS byte slice suitable for
// native HLS playback on Windows Media Foundation and macOS AVFoundation.
func muxDASHSegmentToTS(videoMeta *InitTrackMeta, videoSamples []fMP4Sample, audioMeta *InitTrackMeta, audioSamples []fMP4Sample) ([]byte, error) {
	var videoStreamType byte
	if videoMeta != nil {
	switch videoMeta.Codec {
	case "avc":
		videoStreamType = tsStreamAVC
	case "hevc":
		videoStreamType = tsStreamHEVC
	default:
		return nil, errors.New("media: unsupported video codec for MPEG-TS mux: " + videoMeta.Codec)
		}
	} else if len(videoSamples) != 0 || audioMeta == nil {
		return nil, errors.New("media: missing metadata for TS mux")
	}
	if audioMeta != nil {
		if err := tsAudioSupported(audioMeta); err != nil {
			return nil, err
		}
	}
	hasAudio := audioMeta != nil && len(audioSamples) > 0

	// ISO-BMFF trun v1 allows negative composition_time_offset (when B-frame
	// reorder delay shifts raw DTS forward so tfdt stays non-negative). Compute
	// the stream's reorder shift so MPEG-TS DTS <= PTS for every frame while
	// keeping PTS completely untouched for exact A/V sync.
	var dtsShift int64
	for _, s := range videoSamples {
		if diff := s.DTS - s.PTS; diff > dtsShift {
			dtsShift = diff
		}
	}

	// Convert samples to 90 kHz timeline with Annex-B / ADTS framing.
	vItems := make([]tsSample, 0, len(videoSamples))
	for i, s := range videoSamples {
		dts := trackTicksTo90k(s.DTS-dtsShift, videoMeta)
		pts := trackTicksTo90k(s.PTS, videoMeta)
		if pts < dts {
			dts = pts
		}
		annexB, key := convertVideoToAnnexB(s.Data, videoMeta, i == 0 || s.IsSync)
		if len(annexB) == 0 {
			continue
		}
		vItems = append(vItems, tsSample{
			isVideo: true,
			dts90k:  dts,
			pts90k:  pts,
			isSync:  key || i == 0,
			payload: annexB,
		})
	}
	if videoMeta != nil && len(vItems) == 0 {
		return nil, errors.New("media: empty video subsegment")
	}

	var aItems []tsSample
	if hasAudio {
		aItems = make([]tsSample, 0, len(audioSamples))
		for _, s := range audioSamples {
			if len(s.Data) == 0 {
				continue
			}
			pts := trackTicksTo90k(s.PTS, audioMeta)
			payload := s.Data // MP3 frames frame themselves
			if audioMeta.Codec == "aac" {
				payload = wrapAACWithADTS(s.Data, audioMeta)
			}
			aItems = append(aItems, tsSample{
				isVideo: false,
				dts90k:  pts,
				pts90k:  pts,
				isSync:  true,
				payload: payload,
			})
		}
	}

	if len(vItems) == 0 && len(aItems) == 0 {
		return nil, errors.New("media: empty audio subsegment")
	}

	// Estimate output buffer capacity to minimize allocations.
	estBytes := 2 * tsPacketSize
	for _, v := range vItems {
		estBytes += len(v.payload) + (len(v.payload)/180+3)*8
	}
	for _, a := range aItems {
		estBytes += len(a.payload) + 32
	}
	m := &tsMuxer{
		buf: make([]byte, 0, estBytes+4096),
	}
	m.writePAT()
	var audioStreamType byte
	if hasAudio {
		audioStreamType = tsStreamAAC
		if audioMeta.Codec == "mp3" {
			audioStreamType = tsStreamMP3
		}
	}
	m.writePMT(videoStreamType, audioStreamType)

	// Interleave video and audio packets in ascending DTS order.
	vi, ai := 0, 0
	for vi < len(vItems) || ai < len(aItems) {
		takeAudio := false
		if vi >= len(vItems) {
			takeAudio = true
		} else if ai < len(aItems) && aItems[ai].dts90k <= vItems[vi].dts90k {
			takeAudio = true
		}
		if takeAudio {
			// Batch up to 4 contiguous AAC frames (<= ~4 KB) into one PES packet
			// to keep overhead tiny and stay well under the 64 KiB PES length cap.
			start := ai
			firstPTS := aItems[start].pts90k
			totalPayload := len(aItems[start].payload)
			ai++
			for ai < len(aItems) && ai-start < 4 && totalPayload+len(aItems[ai].payload) < 8192 {
				if vi < len(vItems) && aItems[ai].dts90k > vItems[vi].dts90k {
					break
				}
				totalPayload += len(aItems[ai].payload)
				ai++
			}
			var combined []byte
			if ai-start == 1 {
				combined = aItems[start].payload
			} else {
				combined = make([]byte, 0, totalPayload)
				for j := start; j < ai; j++ {
					combined = append(combined, aItems[j].payload...)
				}
			}
			m.writeAudioPES(firstPTS, combined, videoMeta == nil)
		} else {
			v := vItems[vi]
			vi++
			m.writeVideoPES(v.pts90k, v.dts90k, v.isSync, v.payload)
		}
	}
	return m.buf, nil
}

func trackTicksTo90k(raw int64, meta *InitTrackMeta) int64 {
	adj := raw - meta.MediaTimeOffset + meta.EditDelayTicks
	ticks := int64(math.Round(float64(adj) * 90000.0 / float64(meta.Timescale)))
	res := tsBasePTS90k + ticks
	if res < 0 {
		res = 0
	}
	return res
}

func trackTimeSeconds(raw int64, meta *InitTrackMeta) float64 {
	adj := raw - meta.MediaTimeOffset + meta.EditDelayTicks
	return float64(adj) / float64(meta.Timescale)
}

func convertVideoToAnnexB(sample []byte, meta *InitTrackMeta, hintSync bool) ([]byte, bool) {
	nalLenSize := meta.NALLengthSize
	if nalLenSize < 1 || nalLenSize > 4 {
		nalLenSize = 4
	}
	var (
		nals       [][]byte
		hasAUD     bool
		hasParam   bool
		isKeyframe bool
	)
	pos := 0
	for pos+nalLenSize <= len(sample) {
		var l int
		for range nalLenSize {
			l = (l << 8) | int(sample[pos])
			pos++
		}
		if l <= 0 || pos+l > len(sample) {
			break
		}
		nal := sample[pos : pos+l]
		pos += l
		nals = append(nals, nal)
		if meta.Codec == "avc" {
			nt := nal[0] & 0x1f
			switch nt {
			case 9:
				hasAUD = true
			case 7, 8:
				hasParam = true
			case 5:
				isKeyframe = true
			}
		} else {
			nt := (nal[0] >> 1) & 0x3f
			switch {
			case nt == 35:
				hasAUD = true
			case nt == 32 || nt == 33 || nt == 34:
				hasParam = true
			case nt >= 16 && nt <= 21:
				isKeyframe = true
			}
		}
	}
	if len(nals) == 0 {
		return nil, false
	}
	needParams := (isKeyframe || hintSync) && !hasParam

	var out bytes.Buffer
	out.Grow(len(sample) + 128)
	if !hasAUD {
		if meta.Codec == "avc" {
			out.Write(h264AUD)
		} else {
			out.Write(h265AUD)
		}
	}
	if needParams {
		for _, vps := range meta.VPS {
			out.Write(annexBStartCode)
			out.Write(vps)
		}
		for _, sps := range meta.SPS {
			out.Write(annexBStartCode)
			out.Write(sps)
		}
		for _, pps := range meta.PPS {
			out.Write(annexBStartCode)
			out.Write(pps)
		}
	}
	for _, nal := range nals {
		out.Write(annexBStartCode)
		out.Write(nal)
	}
	return out.Bytes(), isKeyframe
}

// tsAudioSupported reports why an audio track cannot go into the bridge's
// ADTS framing, whose 2-bit profile holds AAC Main, LC, SSR and LTP; HE-AAC
// rides as LC with its SBR in the payload. ParseInitTrack has already
// refused codecs other than AAC; MP3, which an FLV may carry, goes as it is.
func tsAudioSupported(meta *InitTrackMeta) error {
	if meta != nil && meta.Codec == "mp3" {
		return nil
	}
	if meta == nil || meta.Codec != "aac" {
		return errors.New("media: the MPEG-TS bridge carries only AAC and MP3 audio")
	}
	switch meta.AudioObjectType {
	case 1, 2, 3, 4, 5, 29:
		return nil
	}
	return fmt.Errorf("media: the MPEG-TS bridge cannot frame AAC object type %d in ADTS; pick an AAC-LC track", meta.AudioObjectType)
}

func wrapAACWithADTS(raw []byte, meta *InitTrackMeta) []byte {
	frameLen := 7 + len(raw)
	profile := meta.AudioObjectType
	if profile == 0 || profile == 5 || profile == 29 {
		profile = 2 // AAC-LC base profile for ADTS (HE-AAC/SBR carries extension in payload)
	}
	profileMinus1 := (profile - 1) & 0x03
	freqIdx := meta.SampleRateIndex & 0x0f
	chCfg := meta.ChannelConfig & 0x07

	out := make([]byte, frameLen)
	out[0] = 0xFF
	out[1] = 0xF1 // MPEG-4, Layer 0, no CRC
	out[2] = (profileMinus1 << 6) | (freqIdx << 2) | (chCfg >> 2)
	out[3] = ((chCfg & 0x03) << 6) | byte((frameLen>>11)&0x03)
	out[4] = byte((frameLen >> 3) & 0xFF)
	out[5] = byte(((frameLen & 0x07) << 5) | 0x1F)
	out[6] = 0xFC
	copy(out[7:], raw)
	return out
}

type tsMuxer struct {
	buf     []byte
	ccPAT   byte
	ccPMT   byte
	ccVideo byte
	ccAudio byte
}

func (m *tsMuxer) writePAT() {
	sec := []byte{
		0x00,       // table_id (PAT)
		0xB0, 0x0D, // section_syntax_indicator=1, length=13
		0x00, 0x01, // transport_stream_id=1
		0xC1,       // version=0, current_next=1
		0x00, 0x00, // section_number=0, last_section_number=0
		0x00, 0x01, // program_number=1
		0xE0 | byte(tsPIDPMT>>8), byte(tsPIDPMT & 0xFF),
	}
	crc := mpegTSCRC32(sec)
	sec = binary.BigEndian.AppendUint32(sec, crc)
	m.writePSI(tsPIDPAT, &m.ccPAT, sec)
}

// writePMT declares the streams and names the PID carrying the program clock.
func (m *tsMuxer) writePMT(videoStreamType, audioStreamType byte) {
	pcrPID := uint16(tsPIDVideo)
	if videoStreamType == 0 {
		pcrPID = tsPIDAudio
	}
	body := []byte{
		0x00, 0x01, // program_number=1
		0xC1,                                                 // version=0, current_next=1
		0x00, 0x00,                                           // section_number, last_section_number
		0xE0 | byte(pcrPID>>8), byte(pcrPID),
		0xF0, 0x00,                                           // program_info_length = 0
	}
	if videoStreamType != 0 {
		body = append(body, videoStreamType, 0xE0|byte(tsPIDVideo>>8), byte(tsPIDVideo&0xFF), 0xF0, 0x00)
	}
	if audioStreamType != 0 {
		body = append(body,
			audioStreamType,
			0xE0|byte(tsPIDAudio>>8), byte(tsPIDAudio&0xFF),
			0xF0, 0x00,
		)
	}
	secLen := len(body) + 4 // +4 for CRC32
	sec := make([]byte, 0, 3+secLen)
	sec = append(sec, 0x02, 0xB0|byte((secLen>>8)&0x0F), byte(secLen&0xFF))
	sec = append(sec, body...)
	crc := mpegTSCRC32(sec)
	sec = binary.BigEndian.AppendUint32(sec, crc)
	m.writePSI(tsPIDPMT, &m.ccPMT, sec)
}

func (m *tsMuxer) writePSI(pid uint16, cc *byte, section []byte) {
	var pkt [tsPacketSize]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte((pid>>8)&0x1F) // PUSI=1
	pkt[2] = byte(pid & 0xFF)
	pkt[3] = 0x10 | (*cc & 0x0F)
	*cc = (*cc + 1) & 0x0F
	pkt[4] = 0x00 // pointer_field = 0
	copy(pkt[5:], section)
	m.buf = append(m.buf, pkt[:]...)
}

func (m *tsMuxer) writeVideoPES(pts, dts int64, isSync bool, payload []byte) {
	var hdr [19]byte
	hdr[0], hdr[1], hdr[2] = 0x00, 0x00, 0x01
	hdr[3] = 0xE0 // video stream_id
	hdr[4], hdr[5] = 0x00, 0x00 // unbounded PES length for video
	hdr[6] = 0x80
	var hdrLen int
	if pts == dts {
		hdr[7] = 0x80 // PTS only
		hdr[8] = 5
		encodeTS90k(hdr[9:14], 0x02, pts)
		hdrLen = 14
	} else {
		hdr[7] = 0xC0 // PTS + DTS
		hdr[8] = 10
		encodeTS90k(hdr[9:14], 0x03, pts)
		encodeTS90k(hdr[14:19], 0x01, dts)
		hdrLen = 19
	}
	m.writePESPackets(tsPIDVideo, &m.ccVideo, hdr[:hdrLen], payload, true, dts, isSync)
}

func (m *tsMuxer) writeAudioPES(pts int64, payload []byte, withPCR bool) {
	var hdr [14]byte
	hdr[0], hdr[1], hdr[2] = 0x00, 0x00, 0x01
	hdr[3] = 0xC0 // audio stream_id
	pesLen := 3 + 5 + len(payload)
	if pesLen <= 0xFFFF {
		binary.BigEndian.PutUint16(hdr[4:6], uint16(pesLen))
	}
	hdr[6] = 0x80
	hdr[7] = 0x80 // PTS only
	hdr[8] = 5
	encodeTS90k(hdr[9:14], 0x02, pts)
	m.writePESPackets(tsPIDAudio, &m.ccAudio, hdr[:14], payload, withPCR, pts, false)
}

func (m *tsMuxer) writePESPackets(pid uint16, cc *byte, pesHdr, payload []byte, withPCR bool, pcrBase int64, randomAccess bool) {
	total := len(pesHdr) + len(payload)
	offset := 0
	first := true

	for offset < total {
		var pkt [tsPacketSize]byte
		pkt[0] = 0x47
		pkt[1] = byte((pid >> 8) & 0x1F)
		if first {
			pkt[1] |= 0x40 // PUSI
		}
		pkt[2] = byte(pid & 0xFF)

		remaining := total - offset
		if first && withPCR {
			// Adaptation field with 6-byte PCR: 1 (len) + 1 (flags) + 6 (PCR) = 8 bytes min.
			const minAdapt = 8
			maxPayload := tsPacketSize - 4 - minAdapt // 176 bytes
			take := min(remaining, maxPayload)
			pad := maxPayload - take
			adaptLen := 1 + 6 + pad

			pkt[3] = 0x30 | (*cc & 0x0F) // adaptation + payload
			pkt[4] = byte(adaptLen)
			var afFlags byte = 0x10 // PCR_flag
			if randomAccess {
				afFlags |= 0x40 // random_access_indicator
			}
			pkt[5] = afFlags
			encodePCR(pkt[6:12], pcrBase)
			for i := 0; i < pad; i++ {
				pkt[12+i] = 0xFF
			}
			copyPESChunk(pkt[4+1+adaptLen:], pesHdr, payload, offset, take)
			offset += take
		} else if remaining >= tsPacketSize-4 {
			pkt[3] = 0x10 | (*cc & 0x0F) // payload only
			copyPESChunk(pkt[4:], pesHdr, payload, offset, tsPacketSize-4)
			offset += tsPacketSize - 4
		} else {
			pad := (tsPacketSize - 4) - remaining
			pkt[3] = 0x30 | (*cc & 0x0F) // adaptation + payload
			if pad == 1 {
				pkt[4] = 0x00 // 1-byte adaptation field (length=0, no flags)
				copyPESChunk(pkt[5:], pesHdr, payload, offset, remaining)
			} else {
				pkt[4] = byte(pad - 1)
				pkt[5] = 0x00 // no flags
				for i := 0; i < pad-2; i++ {
					pkt[6+i] = 0xFF
				}
				copyPESChunk(pkt[4+pad:], pesHdr, payload, offset, remaining)
			}
			offset += remaining
		}

		*cc = (*cc + 1) & 0x0F
		first = false
		m.buf = append(m.buf, pkt[:]...)
	}
}

func copyPESChunk(dst, pesHdr, payload []byte, offset, n int) {
	hdrLen := len(pesHdr)
	written := 0
	if offset < hdrLen {
		k := min(n, hdrLen-offset)
		copy(dst[:k], pesHdr[offset:offset+k])
		written += k
		offset += k
	}
	if written < n {
		pOff := offset - hdrLen
		copy(dst[written:n], payload[pOff:pOff+(n-written)])
	}
}

func encodeTS90k(dst []byte, prefix byte, ts int64) {
	u := uint64(ts) & ((1 << 33) - 1)
	dst[0] = (prefix << 4) | byte(((u>>30)&0x07)<<1) | 0x01
	dst[1] = byte((u >> 22) & 0xFF)
	dst[2] = byte(((u>>15)&0x7F)<<1) | 0x01
	dst[3] = byte((u >> 7) & 0xFF)
	dst[4] = byte((u&0x7F)<<1) | 0x01
}

func encodePCR(dst []byte, base int64) {
	u := uint64(base) & ((1 << 33) - 1)
	dst[0] = byte((u >> 25) & 0xFF)
	dst[1] = byte((u >> 17) & 0xFF)
	dst[2] = byte((u >> 9) & 0xFF)
	dst[3] = byte((u >> 1) & 0xFF)
	dst[4] = byte((u&0x01)<<7) | 0x7E // 6 reserved '1' bits + 1 bit ext high (0)
	dst[5] = 0x00
}

// mpegTSCRC32 computes the ISO/IEC 13818-1 CRC-32/MPEG-2 checksum
// (polynomial 0x04C11DB7, initial value 0xFFFFFFFF, no final reflection/XOR).
func mpegTSCRC32(data []byte) uint32 {
	var crc uint32 = 0xFFFFFFFF
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
