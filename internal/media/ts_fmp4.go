package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	tsProbeMaxBytes  = 128 << 10 // 128 KiB initial probe window
	tsProbeTimeout   = 3 * time.Second
	maxTSSegmentSize = 64 << 20 // 64 MiB safety cap for a single TS segment
	hevcTimescale    = 90000
	aacFrameSamples  = 1024
)

// enableHEVCToFMP4 controls whether the local proxy probes HLS TS playlists on
// macOS to transparently remux HEVC-in-MPEG-TS into fMP4 for AVFoundation.
var enableHEVCToFMP4 = runtime.GOOS == "darwin"

// aacSampleRates maps MPEG-4 ADTS sampling_frequency_index to Hz.
var aacSampleRates = [...]uint32{
	96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050,
	16000, 12000, 11025, 8000, 7350,
}

// tsFMP4Plan holds the codec configuration and prebuilt init.mp4 for an
// HEVC-in-MPEG-TS HLS stream remuxed on the fly into fMP4 fragments.
type tsFMP4Plan struct {
	videoPID   uint16
	audioPID   uint16
	hasAudio   bool
	sampleRate uint32
	channels   uint16
	width      uint16
	height     uint16
	initMP4    []byte
}

// hevcSPSInfo holds the parsed fields from an HEVC SPS NALU needed to build an
// ISO/IEC 14496-15 hvcC box and track dimensions.
type hevcSPSInfo struct {
	profileSpace       uint8
	tierFlag           uint8
	profileIDC         uint8
	profileCompatFlags uint32
	constraintFlags    [6]byte
	levelIDC           uint8
	maxSubLayersMinus1 uint8
	temporalIDNested   uint8
	chromaFormatIDC    uint8
	bitDepthLumaMinus8 uint8
	bitDepthChromaM8   uint8
	width              uint16
	height             uint16
	colour             *videoColour // from the VUI; nil when it has none
}

// videoColour is an ISO/IEC 23091-2 colour description, as an nclx colr box
// carries it.
type videoColour struct {
	primaries, transfer, matrix uint16
	fullRange                   bool
}

// colrBox is the nclx colr box of c, nil for no c.
func (c *videoColour) colrBox() []byte {
	if c == nil {
		return nil
	}
	var b [11]byte
	copy(b[:4], "nclx")
	binary.BigEndian.PutUint16(b[4:], c.primaries)
	binary.BigEndian.PutUint16(b[6:], c.transfer)
	binary.BigEndian.PutUint16(b[8:], c.matrix)
	if c.fullRange {
		b[10] = 0x80
	}
	return buildMP4Box("colr", b[:])
}

// fmp4AudioConfig holds the audio track parameters for init.mp4 (AAC or MP3).
type fmp4AudioConfig struct {
	objectTypeIndication byte // 0x40 MPEG-4 AAC, 0x6B MPEG-1 Audio, 0x69 MPEG-2 Audio
	sampleRate           uint32
	channels             uint16
	samplesPerFrame      uint32
	avgBitrate           uint32
	asc                  []byte // optional DecoderSpecificInfo (2 bytes for AAC, nil for MP3)
}

// aacConfigInfo holds the AAC parameters parsed from an ADTS header.
type aacConfigInfo struct {
	audioObjectType uint8
	freqIdx         uint8
	sampleRate      uint32
	channels        uint16
	asc             [2]byte
}

func (c *aacConfigInfo) fmp4Config() *fmp4AudioConfig {
	if c == nil {
		return nil
	}
	return &fmp4AudioConfig{
		objectTypeIndication: 0x40,
		sampleRate:           c.sampleRate,
		channels:             c.channels,
		samplesPerFrame:      aacFrameSamples,
		avgBitrate:           128000,
		asc:                  c.asc[:],
	}
}

// mp3ConfigInfo holds the MPEG audio parameters parsed from an MP3 frame header.
type mp3ConfigInfo struct {
	objectTypeIndication byte // 0x6B (MPEG-1) or 0x69 (MPEG-2/2.5)
	sampleRate           uint32
	channels             uint16
	samplesPerFrame      uint32
	bitrate              uint32
}

func (c *mp3ConfigInfo) fmp4Config() *fmp4AudioConfig {
	if c == nil {
		return nil
	}
	br := c.bitrate
	if br == 0 {
		br = 128000
	}
	return &fmp4AudioConfig{
		objectTypeIndication: c.objectTypeIndication,
		sampleRate:           c.sampleRate,
		channels:             c.channels,
		samplesPerFrame:      c.samplesPerFrame,
		avgBitrate:           br,
	}
}

// tsDemuxResult holds demuxed video/audio samples and codec headers from an
// MPEG-TS buffer.
type tsDemuxResult struct {
	hasHEVC  bool
	videoPID uint16
	audioPID uint16
	audioTyp byte

	vps []byte
	sps []byte
	pps []byte

	aacCfg     *aacConfigInfo
	mp3Cfg     *mp3ConfigInfo
	videoSamps []tsVideoSample
	audioSamps []tsAudioSample
}

type tsVideoSample struct {
	dts    int64
	pts    int64
	isSync bool
	data   []byte // 4-byte length-prefixed HVCC NALUs
}

type tsAudioSample struct {
	pts90k int64
	dur    uint32 // in audio sampleRate ticks; 0 uses default samplesPerFrame
	data   []byte // raw AAC frame without ADTS header, or complete MP3 frame
}

// probeTSHasHEVC parses an MPEG-TS buffer (typically the first 128 KiB of the
// first HLS segment) to check whether it carries HEVC (PMT stream_type 0x24)
// and, if so, builds the corresponding tsFMP4Plan (including init.mp4).
func probeTSHasHEVC(tsData []byte) (*tsFMP4Plan, bool, error) {
	res, err := demuxTS(tsData, true)
	if err != nil {
		return nil, false, err
	}
	if !res.hasHEVC {
		return nil, false, nil
	}
	if len(res.sps) == 0 || len(res.pps) == 0 {
		return nil, true, errors.New("media: HEVC TS probe missing SPS/PPS")
	}
	spsInfo, err := parseHEVCSPS(res.sps)
	if err != nil {
		return nil, true, fmt.Errorf("media: parse HEVC SPS: %w", err)
	}
	var audioCfg *fmp4AudioConfig
	if res.aacCfg != nil {
		audioCfg = res.aacCfg.fmp4Config()
	} else if res.mp3Cfg != nil {
		audioCfg = res.mp3Cfg.fmp4Config()
	}
	initMP4, err := buildInitMP4(res.vps, res.sps, res.pps, spsInfo, audioCfg)
	if err != nil {
		return nil, true, fmt.Errorf("media: build init.mp4: %w", err)
	}
	plan := &tsFMP4Plan{
		videoPID: res.videoPID,
		audioPID: res.audioPID,
		width:    spsInfo.width,
		height:   spsInfo.height,
		initMP4:  initMP4,
	}
	if audioCfg != nil {
		plan.hasAudio = true
		plan.sampleRate = audioCfg.sampleRate
		plan.channels = audioCfg.channels
	}
	return plan, true, nil
}

// remuxTSToFMP4 remuxes a single MPEG-TS segment into an ISO-BMFF fMP4 media
// fragment (moof + mdat) matching the init.mp4 in plan.
func remuxTSToFMP4(tsData []byte, seqNum uint32, plan *tsFMP4Plan) ([]byte, error) {
	if plan == nil {
		return nil, errors.New("media: nil tsFMP4Plan")
	}
	res, err := demuxTS(tsData, false)
	if err != nil {
		return nil, err
	}
	if len(res.videoSamps) == 0 {
		return nil, errors.New("media: TS segment has no HEVC video samples")
	}

	// Unwrap 33-bit timestamps within the segment so monotonic ordering holds
	// even if a broadcast crosses the 2^33 (~26.5h) wrap boundary.
	unwrapVideoTimestamps(res.videoSamps)
	if len(res.audioSamps) > 0 {
		unwrapAudioTimestamps(res.audioSamps, res.videoSamps[0].dts)
	}

	// Compute per-sample video durations in 90 kHz ticks.
	vDurs := make([]uint32, len(res.videoSamps))
	var lastValidDur uint32 = 3600 // default 25fps fallback
	for i := 0; i < len(res.videoSamps)-1; i++ {
		d := res.videoSamps[i+1].dts - res.videoSamps[i].dts
		if d > 0 && d < hevcTimescale*10 {
			vDurs[i] = uint32(d)
			lastValidDur = uint32(d)
		} else {
			vDurs[i] = lastValidDur
		}
	}
	vDurs[len(vDurs)-1] = lastValidDur

	useAudio := plan.hasAudio && plan.sampleRate > 0 && len(res.audioSamps) > 0
	video := make([]fMP4Sample, len(res.videoSamps))
	for i, s := range res.videoSamps {
		video[i] = fMP4Sample{DTS: s.dts, PTS: s.pts, Dur: vDurs[i], IsSync: s.isSync, Data: s.data}
	}
	var audio []fMP4Sample
	if useAudio {
		var aPos int64
		if res.audioSamps[0].pts90k > 0 {
			// Convert 90 kHz PTS to audio track timescale (sampleRate).
			aPos = res.audioSamps[0].pts90k * int64(plan.sampleRate) / hevcTimescale
		}
		audio = make([]fMP4Sample, len(res.audioSamps))
		for i, s := range res.audioSamps {
			dur := s.dur
			if dur == 0 {
				dur = aacFrameSamples
			}
			audio[i] = fMP4Sample{DTS: aPos, PTS: aPos, Dur: dur, IsSync: true, Data: s.data}
			aPos += int64(dur)
		}
	}
	return muxFMP4Fragment(seqNum, video, audio), nil
}

// muxFMP4Fragment writes a moof+mdat with video on track 1 and audio on
// track 2. Either track can be absent. Timestamps use each track's timescale.
func muxFMP4Fragment(seqNum uint32, video, audio []fMP4Sample) []byte {
	var vPayloadLen, aPayloadLen int
	for _, s := range video {
		vPayloadLen += len(s.Data)
	}
	for _, s := range audio {
		aPayloadLen += len(s.Data)
	}
	buildMoof := func(vDataOffset, aDataOffset int32) []byte {
		var moofBody bytes.Buffer
		moofBody.Write(buildMP4FullBox("mfhd", 0, 0, uint32Bytes(seqNum)))

		if len(video) > 0 {
			// Video traf (track 1).
			var vTraf bytes.Buffer
			// tfhd flags: 0x020000 = default-base-is-moof
			vTraf.Write(buildMP4FullBox("tfhd", 0, 0x020000, uint32Bytes(1)))
			vTraf.Write(buildMP4FullBox("tfdt", 1, 0, uint64Bytes(uint64(max(video[0].DTS, 0)))))

			// trun v1 flags:
			// 0x000001 data-offset-present
			// 0x000100 sample-duration-present
			// 0x000200 sample-size-present
			// 0x000400 sample-flags-present
			// 0x000800 sample-composition-time-offsets-present
			var vTrun bytes.Buffer
			_ = binary.Write(&vTrun, binary.BigEndian, uint32(len(video)))
			_ = binary.Write(&vTrun, binary.BigEndian, vDataOffset)
			for _, s := range video {
				flags := uint32(0x01010000) // non-sync, depends on others
				if s.IsSync {
					flags = 0x02000000 // sync sample, independent
				}
				cto := int32(s.PTS - s.DTS)
				_ = binary.Write(&vTrun, binary.BigEndian, s.Dur)
				_ = binary.Write(&vTrun, binary.BigEndian, uint32(len(s.Data)))
				_ = binary.Write(&vTrun, binary.BigEndian, flags)
				_ = binary.Write(&vTrun, binary.BigEndian, cto)
			}
			vTraf.Write(buildMP4FullBox("trun", 1, 0x000F01, vTrun.Bytes()))
			moofBody.Write(buildMP4Box("traf", vTraf.Bytes()))
		}

		// Audio traf (track 2).
		if len(audio) > 0 {
			var aTraf bytes.Buffer
			// tfhd flags: 0x020020 = default-base-is-moof | default-sample-flags-present
			var aTfhd [8]byte
			binary.BigEndian.PutUint32(aTfhd[0:4], 2)
			binary.BigEndian.PutUint32(aTfhd[4:8], 0x02000000) // sync sample
			aTraf.Write(buildMP4FullBox("tfhd", 0, 0x020020, aTfhd[:]))
			aTraf.Write(buildMP4FullBox("tfdt", 1, 0, uint64Bytes(uint64(max(audio[0].DTS, 0)))))

			// trun v0 flags: data-offset + sample-duration + sample-size
			var aTrun bytes.Buffer
			_ = binary.Write(&aTrun, binary.BigEndian, uint32(len(audio)))
			_ = binary.Write(&aTrun, binary.BigEndian, aDataOffset)
			for _, s := range audio {
				_ = binary.Write(&aTrun, binary.BigEndian, s.Dur)
				_ = binary.Write(&aTrun, binary.BigEndian, uint32(len(s.Data)))
			}
			aTraf.Write(buildMP4FullBox("trun", 0, 0x000301, aTrun.Bytes()))
			moofBody.Write(buildMP4Box("traf", aTraf.Bytes()))
		}

		return buildMP4Box("moof", moofBody.Bytes())
	}

	// Two-pass moof sizing to compute exact data_offset from start of moof into mdat.
	probeMoof := buildMoof(0, 0)
	moofSize := int32(len(probeMoof))
	vOffset := moofSize + 8
	aOffset := moofSize + 8 + int32(vPayloadLen)
	moof := buildMoof(vOffset, aOffset)

	totalMdat := 8 + vPayloadLen + aPayloadLen
	out := make([]byte, 0, len(moof)+totalMdat)
	out = append(out, moof...)
	var mdatHdr [8]byte
	binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(totalMdat))
	copy(mdatHdr[4:8], "mdat")
	out = append(out, mdatHdr[:]...)
	for _, s := range video {
		out = append(out, s.Data...)
	}
	for _, s := range audio {
		out = append(out, s.Data...)
	}
	return out
}

// ---------------------------------------------------------------------------
// MPEG-TS Demuxer (PAT / PMT / PES / Annex-B / ADTS)
// ---------------------------------------------------------------------------

func demuxTS(data []byte, probeOnly bool) (*tsDemuxResult, error) {
	return demuxTSMode(data, probeOnly, false)
}

func demuxTSMode(data []byte, probeOnly, audioOnly bool) (*tsDemuxResult, error) {
	start := findTSSync(data)
	if start < 0 {
		return nil, errors.New("media: not an MPEG-TS stream")
	}

	res := &tsDemuxResult{}
	var pmtPID uint16
	havePMT := false

	var vPES []byte
	var aPES []byte
	var mp3Tail []byte
	var mp3TailPTS int64

	flushVideoPES := func() {
		if len(vPES) == 0 {
			return
		}
		pts, dts, payload, ok := parsePES(vPES)
		vPES = vPES[:0]
		if !ok || len(payload) == 0 {
			return
		}
		nals := splitAnnexBNALUs(payload)
		if len(nals) == 0 {
			return
		}
		var sampleBuf bytes.Buffer
		isSync := false
		hasVCL := false
		for _, nalu := range nals {
			if len(nalu) < 2 {
				continue
			}
			nalType := (nalu[0] >> 1) & 0x3F
			switch nalType {
			case 32: // VPS
				if len(res.vps) == 0 {
					res.vps = append([]byte(nil), nalu...)
				}
				continue
			case 33: // SPS
				if len(res.sps) == 0 {
					res.sps = append([]byte(nil), nalu...)
				}
				continue
			case 34: // PPS
				if len(res.pps) == 0 {
					res.pps = append([]byte(nil), nalu...)
				}
				continue
			case 35: // AUD
				continue
			}
			if nalType >= 16 && nalType <= 23 {
				// IRAP: BLA / IDR / CRA
				isSync = true
			}
			if nalType <= 31 {
				hasVCL = true
			}
			if !probeOnly {
				var lenBuf [4]byte
				binary.BigEndian.PutUint32(lenBuf[:], uint32(len(nalu)))
				sampleBuf.Write(lenBuf[:])
				sampleBuf.Write(nalu)
			}
		}
		if !probeOnly && hasVCL && sampleBuf.Len() > 0 {
			res.videoSamps = append(res.videoSamps, tsVideoSample{
				dts:    dts,
				pts:    pts,
				isSync: isSync,
				data:   sampleBuf.Bytes(),
			})
		}
	}

	flushAudioPES := func() {
		if len(aPES) == 0 {
			return
		}
		pts, _, payload, ok := parsePES(aPES)
		aPES = aPES[:0]
		if !ok || len(payload) == 0 {
			return
		}
		if res.audioTyp == tsStreamMP3a || res.audioTyp == tsStreamMP3b {
			buf := payload
			basePTS := pts
			if len(mp3Tail) > 0 {
				buf = append(mp3Tail, payload...)
				basePTS = mp3TailPTS
				mp3Tail = nil
			}
			off := 0
			var elapsedTicks int64
			for off+4 <= len(buf) {
				if buf[off] != 0xFF || (buf[off+1]&0xE0) != 0xE0 {
					off++
					continue
				}
				cfg, frameLen, ok := parseMP3FrameHeader(buf[off:])
				if !ok {
					off++
					continue
				}
				if off+frameLen > len(buf) {
					if !probeOnly {
						mp3Tail = append([]byte(nil), buf[off:]...)
						mp3TailPTS = basePTS + elapsedTicks
					}
					break
				}
				if res.mp3Cfg == nil {
					c := cfg
					res.mp3Cfg = &c
				}
				if !probeOnly {
					raw := append([]byte(nil), buf[off:off+frameLen]...)
					res.audioSamps = append(res.audioSamps, tsAudioSample{
						pts90k: basePTS + elapsedTicks,
						dur:    cfg.samplesPerFrame,
						data:   raw,
					})
					if cfg.sampleRate > 0 {
						elapsedTicks += int64(cfg.samplesPerFrame) * hevcTimescale / int64(cfg.sampleRate)
					}
				}
				off += frameLen
			}
			return
		}
		off := 0
		frameIdx := 0
		for off+7 <= len(payload) {
			// Scan forward to ADTS syncword 0xFFF.
			if payload[off] != 0xFF || (payload[off+1]&0xF0) != 0xF0 {
				off++
				continue
			}
			cfg, hdrLen, frameLen, ok := parseADTSHeader(payload[off:])
			if !ok {
				break
			}
			if res.aacCfg == nil {
				c := cfg
				res.aacCfg = &c
			}
			if off+frameLen > len(payload) {
				break
			}
			if !probeOnly && frameLen > hdrLen {
				framePTS := pts
				if cfg.sampleRate > 0 && frameIdx > 0 {
					framePTS = pts + int64(frameIdx)*aacFrameSamples*hevcTimescale/int64(cfg.sampleRate)
				}
				raw := append([]byte(nil), payload[off+hdrLen:off+frameLen]...)
				res.audioSamps = append(res.audioSamps, tsAudioSample{
					pts90k: framePTS,
					dur:    aacFrameSamples,
					data:   raw,
				})
			}
			off += frameLen
			frameIdx++
		}
	}

	for off := start; off+tsPacketSize <= len(data); off += tsPacketSize {
		pkt := data[off : off+tsPacketSize]
		if pkt[0] != 0x47 {
			// Resync if garbage appears between packets.
			next := findTSSync(data[off+1:])
			if next < 0 {
				break
			}
			off += next // loop adds tsPacketSize; adjust by subtracting tsPacketSize-1
			off -= tsPacketSize - 1
			continue
		}
		pusi := (pkt[1] & 0x40) != 0
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		afc := (pkt[3] >> 4) & 0x03
		if afc == 0 || afc == 2 {
			continue // no payload
		}
		payOff := 4
		if afc == 3 {
			afLen := int(pkt[4])
			payOff = 5 + afLen
			if payOff >= tsPacketSize {
				continue
			}
		}
		payload := pkt[payOff:]

		if pid == tsPIDPAT {
			if p := parsePAT(payload, pusi); p != 0 {
				pmtPID = p
			}
			continue
		}
		if pmtPID != 0 && pid == pmtPID && !havePMT {
			vPID, aPID, aTyp, hasHEVC := parsePMT(payload, pusi)
			if vPID != 0 || aPID != 0 {
				havePMT = true
				res.hasHEVC = hasHEVC
				res.videoPID = vPID
				res.audioPID = aPID
				res.audioTyp = aTyp
				if probeOnly && !hasHEVC {
					return res, nil
				}
			}
			continue
		}
		if !havePMT || !res.hasHEVC && !audioOnly {
			continue
		}

		if pid == res.videoPID && !audioOnly {
			if pusi {
				flushVideoPES()
				vPES = append(vPES[:0], payload...)
			} else if len(vPES) > 0 {
				vPES = append(vPES, payload...)
			}
		} else if res.audioPID != 0 && pid == res.audioPID {
			if pusi {
				flushAudioPES()
				aPES = append(aPES[:0], payload...)
			} else if len(aPES) > 0 {
				aPES = append(aPES, payload...)
			}
		}

		// In probe mode, stop early once we have VPS/SPS/PPS and (if audio PID
		// exists) the audio config.
		if probeOnly && len(res.sps) > 0 && len(res.pps) > 0 && (res.audioPID == 0 || res.aacCfg != nil || res.mp3Cfg != nil) {
			break
		}
	}

	flushVideoPES()
	flushAudioPES()
	return res, nil
}

func findTSSync(data []byte) int {
	if len(data) < tsPacketSize {
		return -1
	}
	limit := len(data) - tsPacketSize
	if limit > tsPacketSize*4 {
		limit = tsPacketSize * 4
	}
	for i := 0; i <= limit; i++ {
		if data[i] != 0x47 {
			continue
		}
		if i+tsPacketSize >= len(data) || data[i+tsPacketSize] == 0x47 {
			return i
		}
	}
	return -1
}

func parsePAT(payload []byte, pusi bool) uint16 {
	if pusi {
		if len(payload) < 1 {
			return 0
		}
		ptr := int(payload[0])
		if 1+ptr >= len(payload) {
			return 0
		}
		payload = payload[1+ptr:]
	}
	if len(payload) < 12 || payload[0] != 0x00 {
		return 0
	}
	secLen := int(payload[1]&0x0F)<<8 | int(payload[2])
	end := 3 + secLen - 4 // exclude CRC32
	if end > len(payload) {
		end = len(payload)
	}
	for off := 8; off+4 <= end; off += 4 {
		progNum := binary.BigEndian.Uint16(payload[off : off+2])
		if progNum != 0 {
			return binary.BigEndian.Uint16(payload[off+2:off+4]) & 0x1FFF
		}
	}
	return 0
}

func parsePMT(payload []byte, pusi bool) (videoPID, audioPID uint16, audioType byte, hasHEVC bool) {
	if pusi {
		if len(payload) < 1 {
			return 0, 0, 0, false
		}
		ptr := int(payload[0])
		if 1+ptr >= len(payload) {
			return 0, 0, 0, false
		}
		payload = payload[1+ptr:]
	}
	if len(payload) < 12 || payload[0] != 0x02 {
		return 0, 0, 0, false
	}
	secLen := int(payload[1]&0x0F)<<8 | int(payload[2])
	progInfoLen := int(payload[10]&0x0F)<<8 | int(payload[11])
	end := 3 + secLen - 4
	if end > len(payload) {
		end = len(payload)
	}
	for off := 12 + progInfoLen; off+5 <= end; {
		streamType := payload[off]
		elemPID := binary.BigEndian.Uint16(payload[off+1:off+3]) & 0x1FFF
		esInfoLen := int(payload[off+3]&0x0F)<<8 | int(payload[off+4])
		off += 5 + esInfoLen
		switch streamType {
		case tsStreamAVC:
			if videoPID == 0 {
				videoPID = elemPID
			}
		case tsStreamHEVC:
			if !hasHEVC {
				videoPID = elemPID
				hasHEVC = true
			}
		case tsStreamAAC, tsStreamMP3a, tsStreamMP3b:
			if audioPID == 0 {
				audioPID = elemPID
				audioType = streamType
			}
		}
	}
	return videoPID, audioPID, audioType, hasHEVC
}

func parsePES(pes []byte) (pts, dts int64, payload []byte, ok bool) {
	if len(pes) < 9 || pes[0] != 0x00 || pes[1] != 0x00 || pes[2] != 0x01 {
		return 0, 0, nil, false
	}
	ptsDTSFlags := (pes[7] >> 6) & 0x03
	hdrDataLen := int(pes[8])
	payOff := 9 + hdrDataLen
	if payOff > len(pes) {
		return 0, 0, nil, false
	}
	if ptsDTSFlags == 2 && hdrDataLen >= 5 && len(pes) >= 14 {
		pts = parseTS33Bit(pes[9:14])
		dts = pts
	} else if ptsDTSFlags == 3 && hdrDataLen >= 10 && len(pes) >= 19 {
		pts = parseTS33Bit(pes[9:14])
		dts = parseTS33Bit(pes[14:19])
	}
	return pts, dts, pes[payOff:], true
}

func parseTS33Bit(b []byte) int64 {
	return int64(b[0]&0x0E)<<29 |
		int64(b[1])<<22 |
		int64(b[2]&0xFE)<<14 |
		int64(b[3])<<7 |
		int64(b[4])>>1
}

const ts33BitMod = int64(1) << 33

func unwrapVideoTimestamps(samps []tsVideoSample) {
	if len(samps) == 0 {
		return
	}
	ref := samps[0].dts
	for i := range samps {
		if samps[i].dts < ref-ts33BitMod/2 {
			samps[i].dts += ts33BitMod
		}
		if samps[i].pts < samps[i].dts-ts33BitMod/2 {
			samps[i].pts += ts33BitMod
		}
	}
}

func unwrapAudioTimestamps(samps []tsAudioSample, videoRef int64) {
	for i := range samps {
		if samps[i].pts90k < videoRef-ts33BitMod/2 {
			samps[i].pts90k += ts33BitMod
		}
	}
}

// splitAnnexBNALUs splits an Annex-B byte stream into individual NAL units
// (without start codes).
func splitAnnexBNALUs(data []byte) [][]byte {
	startCode := annexBStartCode[1:]
	first := bytes.Index(data, startCode)
	if first < 0 {
		return nil
	}
	data = data[first+len(startCode):]
	var nals [][]byte
	for len(data) > 0 {
		next := bytes.Index(data, startCode)
		if next < 0 {
			return append(nals, data)
		}
		end := next
		if end > 0 && data[end-1] == 0 {
			end-- // four-byte start code
		}
		if end > 0 {
			nals = append(nals, data[:end])
		}
		data = data[next+len(startCode):]
	}
	return nals
}

func parseADTSHeader(b []byte) (cfg aacConfigInfo, hdrLen, frameLen int, ok bool) {
	if len(b) < 7 || b[0] != 0xFF || (b[1]&0xF0) != 0xF0 {
		return cfg, 0, 0, false
	}
	protectionAbsent := (b[1] & 0x01) != 0
	hdrLen = 7
	if !protectionAbsent {
		hdrLen = 9
	}
	profile := (b[2] >> 6) & 0x03
	freqIdx := (b[2] >> 2) & 0x0F
	if int(freqIdx) >= len(aacSampleRates) {
		return cfg, 0, 0, false
	}
	chanCfg := ((b[2] & 0x01) << 2) | ((b[3] >> 6) & 0x03)
	frameLen = (int(b[3]&0x03) << 11) | (int(b[4]) << 3) | (int(b[5]>>5) & 0x07)
	if frameLen < hdrLen {
		return cfg, 0, 0, false
	}
	aot := profile + 1
	channels := uint16(chanCfg)
	if channels == 7 {
		channels = 8
	}
	if channels == 0 {
		channels = 2
	}
	cfg = aacConfigInfo{
		audioObjectType: aot,
		freqIdx:         freqIdx,
		sampleRate:      aacSampleRates[freqIdx],
		channels:        channels,
		asc: [2]byte{
			(aot << 3) | ((freqIdx >> 1) & 0x07),
			((freqIdx & 0x01) << 7) | ((chanCfg & 0x0F) << 3),
		},
	}
	return cfg, hdrLen, frameLen, true
}

var (
	mp3RatesV1     = [3]uint32{44100, 48000, 32000}
	mp3RatesV2     = [3]uint32{22050, 24000, 16000}
	mp3RatesV25    = [3]uint32{11025, 12000, 8000}
	mp3BitrateL3V1 = [16]uint32{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3BitrateL3V2 = [16]uint32{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3BitrateL2V1 = [16]uint32{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0}
	mp3BitrateL1V1 = [16]uint32{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0}
	mp3BitrateL1V2 = [16]uint32{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0}
)

// parseMP3FrameHeader parses an MPEG-1/2/2.5 Audio Layer I/II/III frame header.
func parseMP3FrameHeader(b []byte) (cfg mp3ConfigInfo, frameLen int, ok bool) {
	if len(b) < 4 || b[0] != 0xFF || (b[1]&0xE0) != 0xE0 {
		return cfg, 0, false
	}
	ver := (b[1] >> 3) & 0x03
	layer := (b[1] >> 1) & 0x03
	brIdx := (b[2] >> 4) & 0x0F
	srIdx := (b[2] >> 2) & 0x03
	pad := int((b[2] >> 1) & 0x01)
	chMode := (b[3] >> 6) & 0x03
	if ver == 1 || layer == 0 || brIdx == 0 || brIdx == 15 || srIdx == 3 {
		return cfg, 0, false
	}
	var sr uint32
	var oti byte
	switch ver {
	case 3: // MPEG-1
		sr, oti = mp3RatesV1[srIdx], 0x6B
	case 2: // MPEG-2
		sr, oti = mp3RatesV2[srIdx], 0x69
	case 0: // MPEG-2.5
		sr, oti = mp3RatesV25[srIdx], 0x69
	}
	var kbps, spf uint32
	switch layer {
	case 3: // Layer I
		spf = 384
		if ver == 3 {
			kbps = mp3BitrateL1V1[brIdx]
		} else {
			kbps = mp3BitrateL1V2[brIdx]
		}
		frameLen = (12*int(kbps)*1000/int(sr) + pad) * 4
	case 2: // Layer II
		spf = 1152
		if ver == 3 {
			kbps = mp3BitrateL2V1[brIdx]
		} else {
			kbps = mp3BitrateL3V2[brIdx]
		}
		frameLen = 144*int(kbps)*1000/int(sr) + pad
	case 1: // Layer III (MP3)
		if ver == 3 {
			kbps, spf = mp3BitrateL3V1[brIdx], 1152
			frameLen = 144*int(kbps)*1000/int(sr) + pad
		} else {
			kbps, spf = mp3BitrateL3V2[brIdx], 576
			frameLen = 72*int(kbps)*1000/int(sr) + pad
		}
	}
	if frameLen < 4 || kbps == 0 || sr == 0 {
		return cfg, 0, false
	}
	ch := uint16(2)
	if chMode == 3 {
		ch = 1
	}
	return mp3ConfigInfo{
		objectTypeIndication: oti,
		sampleRate:           sr,
		channels:             ch,
		samplesPerFrame:      spf,
		bitrate:              kbps * 1000,
	}, frameLen, true
}

// ---------------------------------------------------------------------------
// HEVC SPS RBSP Parser (ITU-T H.265 7.3.2.2.1)
// ---------------------------------------------------------------------------

type bitReader struct {
	data   []byte
	bitPos int
}

func (br *bitReader) readBits(n int) (uint64, error) {
	if n == 0 {
		return 0, nil
	}
	if br.bitPos+n > len(br.data)*8 {
		return 0, io.ErrUnexpectedEOF
	}
	var val uint64
	for range n {
		byteIdx := br.bitPos >> 3
		bitIdx := 7 - (br.bitPos & 7)
		val = (val << 1) | uint64((br.data[byteIdx]>>bitIdx)&1)
		br.bitPos++
	}
	return val, nil
}

func (br *bitReader) skipBits(n int) error {
	if br.bitPos+n > len(br.data)*8 {
		return io.ErrUnexpectedEOF
	}
	br.bitPos += n
	return nil
}

// bitFields reads fields off br, keeping the first error and reading zeros
// past it, so that a syntax reads straight through and checks err once.
type bitFields struct {
	br  bitReader
	err error
}

func (b *bitFields) u(n int) uint64 {
	if b.err != nil {
		return 0
	}
	v, err := b.br.readBits(n)
	b.err = err
	return v
}

// ue reads ue(v); se(v), of the same length, is skipped with it too.
func (b *bitFields) ue() uint64 {
	if b.err != nil {
		return 0
	}
	v, err := b.br.readUE()
	b.err = err
	return v
}

func (b *bitFields) skip(n int) {
	if b.err == nil {
		b.err = b.br.skipBits(n)
	}
}

func (br *bitReader) readUE() (uint64, error) {
	zeros := 0
	for {
		b, err := br.readBits(1)
		if err != nil {
			return 0, err
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, errors.New("media: invalid exp-golomb code in SPS")
		}
	}
	if zeros == 0 {
		return 0, nil
	}
	rest, err := br.readBits(zeros)
	if err != nil {
		return 0, err
	}
	return (1 << zeros) - 1 + rest, nil
}

func removeEmulationPrevention(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if i+2 < len(in) && in[i] == 0x00 && in[i+1] == 0x00 && in[i+2] == 0x03 {
			out = append(out, 0x00, 0x00)
			i += 2
			continue
		}
		out = append(out, in[i])
	}
	return out
}

func parseHEVCSPS(spsNALU []byte) (hevcSPSInfo, error) {
	var info hevcSPSInfo
	if len(spsNALU) < 4 {
		return info, errors.New("media: HEVC SPS too short")
	}
	rbsp := removeEmulationPrevention(spsNALU[2:])
	br := &bitReader{data: rbsp}

	// sps_video_parameter_set_id (4)
	if err := br.skipBits(4); err != nil {
		return info, err
	}
	maxSubLayersMinus1, err := br.readBits(3)
	if err != nil {
		return info, err
	}
	info.maxSubLayersMinus1 = uint8(maxSubLayersMinus1)
	temporalIDNested, err := br.readBits(1)
	if err != nil {
		return info, err
	}
	info.temporalIDNested = uint8(temporalIDNested)

	// profile_tier_level(1, sps_max_sub_layers_minus1)
	ps, err := br.readBits(2)
	if err != nil {
		return info, err
	}
	tf, err := br.readBits(1)
	if err != nil {
		return info, err
	}
	pidc, err := br.readBits(5)
	if err != nil {
		return info, err
	}
	compat, err := br.readBits(32)
	if err != nil {
		return info, err
	}
	info.profileSpace = uint8(ps)
	info.tierFlag = uint8(tf)
	info.profileIDC = uint8(pidc)
	info.profileCompatFlags = uint32(compat)
	for i := range 6 {
		b, err := br.readBits(8)
		if err != nil {
			return info, err
		}
		info.constraintFlags[i] = uint8(b)
	}
	lvl, err := br.readBits(8)
	if err != nil {
		return info, err
	}
	info.levelIDC = uint8(lvl)

	subProfilePresent := make([]bool, maxSubLayersMinus1)
	subLevelPresent := make([]bool, maxSubLayersMinus1)
	for i := 0; i < int(maxSubLayersMinus1); i++ {
		sp, err := br.readBits(1)
		if err != nil {
			return info, err
		}
		sl, err := br.readBits(1)
		if err != nil {
			return info, err
		}
		subProfilePresent[i] = sp != 0
		subLevelPresent[i] = sl != 0
	}
	if maxSubLayersMinus1 > 0 {
		for i := int(maxSubLayersMinus1); i < 8; i++ {
			if err := br.skipBits(2); err != nil {
				return info, err
			}
		}
	}
	for i := 0; i < int(maxSubLayersMinus1); i++ {
		if subProfilePresent[i] {
			if err := br.skipBits(88); err != nil {
				return info, err
			}
		}
		if subLevelPresent[i] {
			if err := br.skipBits(8); err != nil {
				return info, err
			}
		}
	}

	// sps_seq_parameter_set_id
	if _, err := br.readUE(); err != nil {
		return info, err
	}
	chromaFormatIDC, err := br.readUE()
	if err != nil {
		return info, err
	}
	info.chromaFormatIDC = uint8(chromaFormatIDC)
	if chromaFormatIDC == 3 {
		if err := br.skipBits(1); err != nil {
			return info, err
		}
	}
	picW, err := br.readUE()
	if err != nil {
		return info, err
	}
	picH, err := br.readUE()
	if err != nil {
		return info, err
	}
	confWinFlag, err := br.readBits(1)
	if err != nil {
		return info, err
	}
	width, height := picW, picH
	if confWinFlag == 1 {
		left, err := br.readUE()
		if err != nil {
			return info, err
		}
		right, err := br.readUE()
		if err != nil {
			return info, err
		}
		top, err := br.readUE()
		if err != nil {
			return info, err
		}
		bottom, err := br.readUE()
		if err != nil {
			return info, err
		}
		subW, subH := uint64(1), uint64(1)
		if chromaFormatIDC == 1 {
			subW, subH = 2, 2
		} else if chromaFormatIDC == 2 {
			subW, subH = 2, 1
		}
		if cw := subW * (left + right); cw < width {
			width -= cw
		}
		if ch := subH * (top + bottom); ch < height {
			height -= ch
		}
	}
	bdLuma, err := br.readUE()
	if err != nil {
		return info, err
	}
	bdChroma, err := br.readUE()
	if err != nil {
		return info, err
	}
	info.bitDepthLumaMinus8 = uint8(bdLuma)
	info.bitDepthChromaM8 = uint8(bdChroma)
	info.width = uint16(width)
	info.height = uint16(height)
	// An SPS cut short of its VUI still serves; it only has no colour.
	info.colour = readHEVCSPSColour(&bitFields{br: *br}, maxSubLayersMinus1)
	return info, nil
}

// readHEVCSPSColour reads on from an SPS's bit_depth_chroma_minus8 to the
// colour description of its vui_parameters() (H.265 7.3.2.2.1, E.2.1).
func readHEVCSPSColour(b *bitFields, maxSubLayersMinus1 uint64) *videoColour {
	bit, ue := b.u, b.ue
	log2MaxPocLsb := int(ue()) + 4
	first := maxSubLayersMinus1
	if bit(1) == 1 { // sps_sub_layer_ordering_info_present_flag
		first = 0
	}
	for i := first; i <= maxSubLayersMinus1; i++ {
		ue()
		ue()
		ue()
	}
	for range 6 { // coding/transform block sizes, transform hierarchy depths
		ue()
	}
	if bit(1) == 1 && bit(1) == 1 { // scaling_list_enabled, sps_scaling_list_data_present
		for sizeID := 0; sizeID < 4; sizeID++ {
			step := 1
			if sizeID == 3 {
				step = 3
			}
			for matrixID := 0; matrixID < 6; matrixID += step {
				if bit(1) == 0 { // scaling_list_pred_mode_flag
					ue()
					continue
				}
				if sizeID > 1 {
					ue()
				}
				for range min(64, 1<<(4+(sizeID<<1))) {
					ue()
				}
			}
		}
	}
	// amp_enabled_flag, sample_adaptive_offset_enabled_flag
	bit(2)
	if bit(1) == 1 { // pcm_enabled_flag
		bit(8)
		ue()
		ue()
		bit(1)
	}
	numSets := ue()
	if b.err != nil || numSets > 64 {
		return nil
	}
	numDeltaPocs := make([]uint64, numSets)
	for idx := range numSets {
		if idx != 0 && bit(1) == 1 { // inter_ref_pic_set_prediction_flag
			bit(1)
			ue()
			for j := uint64(0); j <= numDeltaPocs[idx-1]; j++ {
				used := bit(1)
				if used == 1 || bit(1) == 1 { // use_delta_flag
					numDeltaPocs[idx]++
				}
			}
			continue
		}
		neg, pos := ue(), ue()
		if b.err != nil || neg > 16 || pos > 16 {
			return nil
		}
		for range neg + pos {
			ue()
			bit(1)
		}
		numDeltaPocs[idx] = neg + pos
	}
	if bit(1) == 1 { // long_term_ref_pics_present_flag
		n := ue()
		if b.err != nil || n > 32 {
			return nil
		}
		for range n {
			bit(log2MaxPocLsb)
			bit(1)
		}
	}
	// sps_temporal_mvp_enabled_flag, strong_intra_smoothing_enabled_flag
	bit(2)
	if bit(1) == 0 { // vui_parameters_present_flag
		return nil
	}
	return readVUIColour(b)
}

// readVUIColour reads the colour description that starts the
// vui_parameters() of an H.264 or HEVC SPS (H.264 E.1.1, H.265 E.2.1).
func readVUIColour(b *bitFields) *videoColour {
	bit := b.u
	if bit(1) == 1 && bit(8) == 255 { // aspect_ratio_info_present_flag, aspect_ratio_idc
		bit(32)
	}
	if bit(1) == 1 { // overscan_info_present_flag
		bit(1)
	}
	if bit(1) == 0 { // video_signal_type_present_flag
		return nil
	}
	bit(3) // video_format
	c := &videoColour{primaries: 2, transfer: 2, matrix: 2, fullRange: bit(1) == 1}
	described := bit(1) == 1
	if described {
		c.primaries, c.transfer, c.matrix = uint16(bit(8)), uint16(bit(8)), uint16(bit(8))
	}
	if b.err != nil || (!described && !c.fullRange) {
		return nil
	}
	return c
}

// ---------------------------------------------------------------------------
// ISO-BMFF init.mp4 Builder (ftyp + moov: mvhd, hvc1 trak, mp4a trak, mvex)
// ---------------------------------------------------------------------------

func buildInitMP4(vps, sps, pps []byte, spsInfo hevcSPSInfo, audioCfg *fmp4AudioConfig) ([]byte, error) {
	if len(sps) == 0 || len(pps) == 0 {
		return nil, errors.New("media: missing HEVC SPS/PPS for init.mp4")
	}
	hvcc := buildHVCC(vps, sps, pps, spsInfo)
	return buildFMP4Init(buildVideoTrak(1, hevcTimescale, "hvc1", spsInfo.width, spsInfo.height, hvcc, spsInfo.colour.colrBox()), audioCfg), nil
}

// buildFMP4Init is the init.mp4 of fragments of videoTrak, track 1, and of
// audio (AAC or MP3) as audioCfg tells, if any, on track 2.
func buildFMP4Init(videoTrak []byte, audioCfg *fmp4AudioConfig) []byte {
	// ftyp box
	var ftypBody bytes.Buffer
	ftypBody.WriteString("isom")
	_ = binary.Write(&ftypBody, binary.BigEndian, uint32(1))
	ftypBody.WriteString("isomiso5iso6mp41cmfc")
	ftyp := buildMP4Box("ftyp", ftypBody.Bytes())

	// mvhd box (v0)
	nextTrackID := uint32(2)
	if audioCfg != nil {
		nextTrackID = 3
	}
	mvhd := buildMVHD(hevcTimescale, nextTrackID)

	// mvex
	var mvexBody bytes.Buffer
	mvexBody.Write(buildTREX(1, 0, 0, 0))

	var moovBody bytes.Buffer
	moovBody.Write(mvhd)
	moovBody.Write(videoTrak)

	if audioCfg != nil {
		audioTrak := buildAudioTrak(2, audioCfg)
		moovBody.Write(audioTrak)
		defDur := audioCfg.samplesPerFrame
		if defDur == 0 {
			defDur = aacFrameSamples
		}
		mvexBody.Write(buildTREX(2, defDur, 0, 0x02000000))
	}

	moovBody.Write(buildMP4Box("mvex", mvexBody.Bytes()))
	moov := buildMP4Box("moov", moovBody.Bytes())

	out := make([]byte, 0, len(ftyp)+len(moov))
	out = append(out, ftyp...)
	out = append(out, moov...)
	return out
}

func buildHVCC(vps, sps, pps []byte, spsInfo hevcSPSInfo) []byte {
	var buf bytes.Buffer
	buf.WriteByte(1) // configurationVersion
	buf.WriteByte((spsInfo.profileSpace << 6) | (spsInfo.tierFlag << 5) | (spsInfo.profileIDC & 0x1F))
	_ = binary.Write(&buf, binary.BigEndian, spsInfo.profileCompatFlags)
	buf.Write(spsInfo.constraintFlags[:])
	buf.WriteByte(spsInfo.levelIDC)
	_ = binary.Write(&buf, binary.BigEndian, uint16(0xF000)) // min_spatial_segmentation_idc = 0
	buf.WriteByte(0xFC)                                      // parallelismType = 0
	buf.WriteByte(0xFC | (spsInfo.chromaFormatIDC & 0x03))
	buf.WriteByte(0xF8 | (spsInfo.bitDepthLumaMinus8 & 0x07))
	buf.WriteByte(0xF8 | (spsInfo.bitDepthChromaM8 & 0x07))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0)) // avgFrameRate = 0
	numTempLayers := (spsInfo.maxSubLayersMinus1 + 1) & 0x07
	buf.WriteByte((numTempLayers << 3) | ((spsInfo.temporalIDNested & 0x01) << 2) | 3) // lengthSizeMinusOne = 3

	type nalArr struct {
		typ  byte
		data []byte
	}
	var arrays []nalArr
	if len(vps) > 0 {
		arrays = append(arrays, nalArr{32, vps})
	}
	arrays = append(arrays, nalArr{33, sps}, nalArr{34, pps})

	buf.WriteByte(byte(len(arrays)))
	for _, a := range arrays {
		buf.WriteByte(0x80 | (a.typ & 0x3F)) // array_completeness = 1
		_ = binary.Write(&buf, binary.BigEndian, uint16(1))
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(a.data)))
		buf.Write(a.data)
	}
	cfg := buf.Bytes()
	lowerHEVCLevel(cfg, int(spsInfo.width), int(spsInfo.height))
	return buildMP4Box("hvcC", cfg)
}

func buildESDS(asc [2]byte) []byte {
	// ES_Descriptor (tag 0x03) -> DecoderConfigDescriptor (0x04) -> DecoderSpecificInfo (0x05) + SLConfig (0x06)
	decSpec := []byte{0x05, 0x02, asc[0], asc[1]}
	slCfg := []byte{0x06, 0x01, 0x02}
	var decCfg bytes.Buffer
	decCfg.WriteByte(0x04)
	decCfg.WriteByte(byte(13 + len(decSpec)))
	decCfg.WriteByte(0x40) // MPEG-4 Audio
	decCfg.WriteByte(0x15) // AudioStream
	decCfg.Write([]byte{0, 0, 0})
	_ = binary.Write(&decCfg, binary.BigEndian, uint32(128000)) // maxBitrate
	_ = binary.Write(&decCfg, binary.BigEndian, uint32(128000)) // avgBitrate
	decCfg.Write(decSpec)
	var es bytes.Buffer
	es.WriteByte(0x03)
	es.WriteByte(byte(3 + decCfg.Len() + len(slCfg)))
	_ = binary.Write(&es, binary.BigEndian, uint16(2)) // ES_ID
	es.WriteByte(0x00)                                 // flags
	es.Write(decCfg.Bytes())
	es.Write(slCfg)
	return buildMP4FullBox("esds", 0, 0, es.Bytes())
}

var unityMatrix = [36]byte{
	0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
	0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
}

func buildMVHD(timescale, nextTrackID uint32) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(0))          // creation_time
	_ = binary.Write(&b, binary.BigEndian, uint32(0))          // modification_time
	_ = binary.Write(&b, binary.BigEndian, timescale)          // timescale
	_ = binary.Write(&b, binary.BigEndian, uint32(0))          // duration
	_ = binary.Write(&b, binary.BigEndian, uint32(0x00010000)) // rate 1.0
	_ = binary.Write(&b, binary.BigEndian, uint16(0x0100))     // volume 1.0
	b.Write(make([]byte, 10))                                  // reserved
	b.Write(unityMatrix[:])
	b.Write(make([]byte, 24)) // pre_defined
	_ = binary.Write(&b, binary.BigEndian, nextTrackID)
	return buildMP4FullBox("mvhd", 0, 0, b.Bytes())
}

func buildTKHD(trackID uint32, volume uint16, width, height uint16) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(0)) // creation_time
	_ = binary.Write(&b, binary.BigEndian, uint32(0)) // modification_time
	_ = binary.Write(&b, binary.BigEndian, trackID)
	_ = binary.Write(&b, binary.BigEndian, uint32(0)) // reserved
	_ = binary.Write(&b, binary.BigEndian, uint32(0)) // duration
	b.Write(make([]byte, 8))                          // reserved
	_ = binary.Write(&b, binary.BigEndian, uint16(0)) // layer
	_ = binary.Write(&b, binary.BigEndian, uint16(0)) // alternate_group
	_ = binary.Write(&b, binary.BigEndian, volume)
	_ = binary.Write(&b, binary.BigEndian, uint16(0)) // reserved
	b.Write(unityMatrix[:])
	_ = binary.Write(&b, binary.BigEndian, uint32(width)<<16)
	_ = binary.Write(&b, binary.BigEndian, uint32(height)<<16)
	return buildMP4FullBox("tkhd", 0, 3, b.Bytes()) // flags = track_enabled | track_in_movie
}

func buildMDHD(timescale uint32) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	_ = binary.Write(&b, binary.BigEndian, timescale)
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	_ = binary.Write(&b, binary.BigEndian, uint16(0x55C4)) // "und"
	_ = binary.Write(&b, binary.BigEndian, uint16(0))
	return buildMP4FullBox("mdhd", 0, 0, b.Bytes())
}

func buildHDLR(handlerType, name string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(0)) // pre_defined
	b.WriteString(handlerType)
	b.Write(make([]byte, 12)) // reserved
	b.WriteString(name)
	b.WriteByte(0)
	return buildMP4FullBox("hdlr", 0, 0, b.Bytes())
}

func buildDINF() []byte {
	urlBox := buildMP4FullBox("url ", 0, 1, nil)
	var dref bytes.Buffer
	_ = binary.Write(&dref, binary.BigEndian, uint32(1))
	dref.Write(urlBox)
	return buildMP4Box("dinf", buildMP4FullBox("dref", 0, 0, dref.Bytes()))
}

func buildEmptySampleTables(sampleEntry []byte) []byte {
	var stsd bytes.Buffer
	_ = binary.Write(&stsd, binary.BigEndian, uint32(1))
	stsd.Write(sampleEntry)

	var stbl bytes.Buffer
	stbl.Write(buildMP4FullBox("stsd", 0, 0, stsd.Bytes()))
	stbl.Write(buildMP4FullBox("stts", 0, 0, uint32Bytes(0)))
	stbl.Write(buildMP4FullBox("stsc", 0, 0, uint32Bytes(0)))
	stbl.Write(buildMP4FullBox("stsz", 0, 0, make([]byte, 8)))
	stbl.Write(buildMP4FullBox("stco", 0, 0, uint32Bytes(0)))
	return buildMP4Box("stbl", stbl.Bytes())
}

// buildVideoTrak builds a video trak whose one sample entry, of type fourCC,
// holds boxes (its decoder configuration first; nil ones are left out).
func buildVideoTrak(trackID, timescale uint32, fourCC string, width, height uint16, boxes ...[]byte) []byte {
	var hvc1 bytes.Buffer
	hvc1.Write(make([]byte, 6))                          // reserved
	_ = binary.Write(&hvc1, binary.BigEndian, uint16(1)) // data_reference_index
	hvc1.Write(make([]byte, 16))                         // pre_defined + reserved
	_ = binary.Write(&hvc1, binary.BigEndian, width)
	_ = binary.Write(&hvc1, binary.BigEndian, height)
	_ = binary.Write(&hvc1, binary.BigEndian, uint32(0x00480000)) // horizresolution 72 dpi
	_ = binary.Write(&hvc1, binary.BigEndian, uint32(0x00480000)) // vertresolution 72 dpi
	_ = binary.Write(&hvc1, binary.BigEndian, uint32(0))          // reserved
	_ = binary.Write(&hvc1, binary.BigEndian, uint16(1))          // frame_count
	hvc1.Write(make([]byte, 32))                                  // compressorname
	_ = binary.Write(&hvc1, binary.BigEndian, uint16(0x0018))     // depth
	_ = binary.Write(&hvc1, binary.BigEndian, uint16(0xFFFF))     // pre_defined = -1
	for _, b := range boxes {
		hvc1.Write(b)
	}

	var minf bytes.Buffer
	minf.Write(buildMP4FullBox("vmhd", 0, 1, make([]byte, 8)))
	minf.Write(buildDINF())
	minf.Write(buildEmptySampleTables(buildMP4Box(fourCC, hvc1.Bytes())))

	var mdia bytes.Buffer
	mdia.Write(buildMDHD(timescale))
	mdia.Write(buildHDLR("vide", "VideoHandler"))
	mdia.Write(buildMP4Box("minf", minf.Bytes()))

	var trak bytes.Buffer
	trak.Write(buildTKHD(trackID, 0, width, height))
	trak.Write(buildMP4Box("mdia", mdia.Bytes()))
	return buildMP4Box("trak", trak.Bytes())
}

func buildAudioTrak(trackID uint32, cfg *fmp4AudioConfig) []byte {
	fourCC := "mp4a"
	isMPEG := cfg.objectTypeIndication == 0x6B || cfg.objectTypeIndication == 0x69
	if isMPEG {
		// Use the ".mp3" sample entry (CoreAudio kAudioFormatMPEGLayer3 /
		// Windows Media Foundation MFAudioFormat_MP3) across platforms; both
		// AVFoundation and mfmp4srcsnk reject or ignore mp4a+esds 0x6B in fMP4.
		fourCC = ".mp3"
	}

	var entry bytes.Buffer
	entry.Write(make([]byte, 6))                          // reserved
	_ = binary.Write(&entry, binary.BigEndian, uint16(1)) // data_reference_index
	entry.Write(make([]byte, 8))                          // reserved
	_ = binary.Write(&entry, binary.BigEndian, cfg.channels)
	_ = binary.Write(&entry, binary.BigEndian, uint16(16)) // samplesize
	entry.Write(make([]byte, 4))                           // pre_defined + reserved
	_ = binary.Write(&entry, binary.BigEndian, cfg.sampleRate<<16)
	if !isMPEG && len(cfg.asc) == 2 {
		entry.Write(buildESDS([2]byte{cfg.asc[0], cfg.asc[1]}))
	}

	var minf bytes.Buffer
	minf.Write(buildMP4FullBox("smhd", 0, 0, make([]byte, 4)))
	minf.Write(buildDINF())
	minf.Write(buildEmptySampleTables(buildMP4Box(fourCC, entry.Bytes())))

	var mdia bytes.Buffer
	mdia.Write(buildMDHD(cfg.sampleRate))
	mdia.Write(buildHDLR("soun", "SoundHandler"))
	mdia.Write(buildMP4Box("minf", minf.Bytes()))

	var trak bytes.Buffer
	trak.Write(buildTKHD(trackID, 0x0100, 0, 0))
	trak.Write(buildMP4Box("mdia", mdia.Bytes()))
	return buildMP4Box("trak", trak.Bytes())
}

func buildTREX(trackID, defaultDur, defaultSize, defaultFlags uint32) []byte {
	var b [20]byte
	binary.BigEndian.PutUint32(b[0:4], trackID)
	binary.BigEndian.PutUint32(b[4:8], 1) // default_sample_description_index
	binary.BigEndian.PutUint32(b[8:12], defaultDur)
	binary.BigEndian.PutUint32(b[12:16], defaultSize)
	binary.BigEndian.PutUint32(b[16:20], defaultFlags)
	return buildMP4FullBox("trex", 0, 0, b[:])
}

func buildMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func buildMP4FullBox(typ string, version byte, flags uint32, payload []byte) []byte {
	out := make([]byte, 12+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	out[8] = version
	out[9] = byte(flags >> 16)
	out[10] = byte(flags >> 8)
	out[11] = byte(flags)
	copy(out[12:], payload)
	return out
}

func uint32Bytes(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

func uint64Bytes(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

// ---------------------------------------------------------------------------
// HLS Playlist Detection, Probing & Rewriting for HEVC-in-TS -> fMP4
// ---------------------------------------------------------------------------

// firstMediaSegmentURL returns the resolved URL of the first media segment in
// an HLS media playlist, or "" if the playlist is a master playlist, already
// uses fMP4 (#EXT-X-MAP), or is encrypted (#EXT-X-KEY).
func firstMediaSegmentURL(body string, base *url.URL) string {
	if !strings.Contains(body, "#EXTINF:") {
		return ""
	}
	if strings.Contains(body, "#EXT-X-MAP:") {
		return ""
	}
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	afterExtinf := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-KEY:") {
			if !strings.Contains(strings.ToUpper(line), "METHOD=NONE") {
				return ""
			}
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			afterExtinf = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if afterExtinf {
			ref, err := url.Parse(line)
			if err != nil {
				return ""
			}
			abs := base.ResolveReference(ref)
			if abs.Scheme != "http" && abs.Scheme != "https" {
				return ""
			}
			return abs.String()
		}
	}
	return ""
}

// rewriteM3U8ToFMP4 rewrites an HLS media playlist so AVFoundation fetches
// init.mp4 via #EXT-X-MAP and per-segment remuxed fMP4 fragments via seg.m4s.
func (route *proxyRoute) rewriteM3U8ToFMP4(body string, base *url.URL, proxyAddr, token string) string {
	rewriteAuxURL := func(raw string) string {
		ref, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return raw
		}
		abs := base.ResolveReference(ref)
		if !route.allowSubTarget(abs) {
			return raw
		}
		absStr := abs.String()
		ext := urlExt(absStr, ".ts")
		enc := base64.RawURLEncoding.EncodeToString([]byte(absStr))
		sig := route.signTarget(absStr)
		return fmt.Sprintf("http://%s/s/%s/seg%s?u=%s&s=%s", proxyAddr, token, ext, enc, sig)
	}

	initURL := fmt.Sprintf("http://%s/s/%s/init.mp4", proxyAddr, token)
	var out strings.Builder
	out.Grow(len(body) + 512)

	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	wroteVersion := false
	wroteMap := false
	seq := 0
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			out.WriteByte('\n')
		case trimmed == "#EXTM3U":
			out.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
			wroteVersion = true
		case strings.HasPrefix(trimmed, "#EXT-X-VERSION:"):
			if !wroteVersion {
				out.WriteString("#EXT-X-VERSION:7\n")
				wroteVersion = true
			}
		case strings.HasPrefix(trimmed, "#EXTINF:"):
			if !wroteMap {
				fmt.Fprintf(&out, "#EXT-X-MAP:URI=%q\n", initURL)
				wroteMap = true
			}
			out.WriteString(line)
			out.WriteByte('\n')
		case strings.HasPrefix(trimmed, "#"):
			if strings.Contains(line, `URI="`) {
				line = m3u8URIAttr.ReplaceAllStringFunc(line, func(m string) string {
					inner := m[5 : len(m)-1]
					return `URI="` + rewriteAuxURL(inner) + `"`
				})
			}
			out.WriteString(line)
			out.WriteByte('\n')
		default:
			ref, err := url.Parse(trimmed)
			if err != nil {
				out.WriteString(trimmed)
				out.WriteByte('\n')
				continue
			}
			abs := base.ResolveReference(ref)
			if !route.allowSubTarget(abs) {
				out.WriteString(trimmed)
				out.WriteByte('\n')
				continue
			}
			absStr := abs.String()
			enc := base64.RawURLEncoding.EncodeToString([]byte(absStr))
			sig := route.signTarget(absStr)
			fmt.Fprintf(&out, "http://%s/s/%s/seg.m4s?u=%s&s=%s&seq=%d\n", proxyAddr, token, enc, sig, seq)
			seq++
		}
	}
	return out.String()
}

var hlsVariantCodecs = regexp.MustCompile(`(?:^|,)CODECS="([^"]+)"`)

func (route *proxyRoute) rememberAVCVariants(playlist string, base *url.URL) {
	variants := make(map[string]bool)
	pending, avc := false, false
	for line := range strings.Lines(playlist) {
		line = strings.TrimSpace(line)
		if attrs, ok := strings.CutPrefix(line, "#EXT-X-STREAM-INF:"); ok {
			pending, avc = true, false
			if codecs := hlsVariantCodecs.FindStringSubmatch(attrs); codecs != nil {
				avc = strings.HasPrefix(codecs[1], "avc1.") || strings.Contains(codecs[1], ",avc1.")
				avc = avc && !strings.Contains(codecs[1], "hvc1") && !strings.Contains(codecs[1], "hev1")
			}
		} else if pending && line != "" && !strings.HasPrefix(line, "#") {
			pending = false
			if ref, err := url.Parse(line); err == nil {
				key := base.ResolveReference(ref).String()
				if previous, ok := variants[key]; ok {
					avc = avc && previous
				}
				variants[key] = avc
			}
		}
	}
	route.mu.Lock()
	if route.avcVariants == nil {
		route.avcVariants = variants
	} else {
		for variant, avc := range variants {
			route.avcVariants[variant] = avc
		}
	}
	route.mu.Unlock()
}

// rewritePlaylist probes the first segment when the HLS variant's codec is unknown.
func (route *proxyRoute) rewritePlaylist(ctx context.Context, playlistText string, base *url.URL, proxyAddr, token string) string {
	if !enableHEVCToFMP4 || route.passthrough {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	if strings.Contains(playlistText, "#EXT-X-STREAM-INF:") {
		route.rememberAVCVariants(playlistText, base)
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	if !strings.Contains(playlistText, "#EXTINF:") || strings.Contains(playlistText, "#EXT-X-MAP:") {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	key := base.String()
	// A discontinuity can change codecs. Do not reuse or store a negative
	// probe across a discontinuity or while one is in the live window.
	var generation string
	if _, tail, ok := strings.Cut(playlistText, "#EXT-X-DISCONTINUITY-SEQUENCE:"); ok {
		generation, _, _ = strings.Cut(tail, "\n")
		generation = strings.TrimSpace(generation)
	}
	cacheable := !strings.Contains(playlistText, "#EXT-X-DISCONTINUITY\n") && !strings.Contains(playlistText, "#EXT-X-DISCONTINUITY\r")
	route.mu.Lock()
	existing := route.hevcRemux
	avc := route.avcVariants[key]
	previous, probed := route.avcProbeGeneration[key]
	route.mu.Unlock()
	if avc || (cacheable && probed && previous == generation) {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	if existing != nil {
		return route.rewriteM3U8ToFMP4(playlistText, base, proxyAddr, token)
	}

	segURL := firstMediaSegmentURL(playlistText, base)
	if segURL == "" {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	segParsed, err := url.Parse(segURL)
	if err != nil || !route.allowSubTarget(segParsed) {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}

	probeCtx, cancel := context.WithTimeout(ctx, tsProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, segURL, nil)
	if err != nil {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	route.applyHeaders(req.Header, req.URL)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", tsProbeMaxBytes-1))

	resp, err := fetch(route.client, req)
	if err != nil {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, tsProbeMaxBytes*2))
	if err != nil || len(head) < tsPacketSize {
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}

	plan, hasHEVC, err := probeTSHasHEVC(head)
	if err != nil || !hasHEVC || plan == nil {
		if err == nil && !hasHEVC && cacheable {
			// An incomplete probe can also return !hasHEVC. Require a complete
			// PMT identifying AVC before treating it as a negative result.
			var otherVideo bool
			_, foundAVC := tsStreams(head[findTSSync(head):], func(streamType byte) bool {
				otherVideo = otherVideo || (streamType != tsStreamAVC && isVideoStreamType(streamType))
				return streamType == tsStreamAVC
			})
			if foundAVC && !otherVideo {
				route.mu.Lock()
				if route.avcProbeGeneration == nil {
					route.avcProbeGeneration = make(map[string]string)
				}
				route.avcProbeGeneration[key] = generation
				route.mu.Unlock()
			}
		}
		return route.rewriteM3U8(playlistText, base, proxyAddr, token)
	}

	route.mu.Lock()
	delete(route.avcProbeGeneration, key)
	route.hevcRemux = plan
	route.mu.Unlock()
	return route.rewriteM3U8ToFMP4(playlistText, base, proxyAddr, token)
}

func serveBytesWithRange(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}
