package media

import (
	"bytes"
	"encoding/binary"
	"math"
	"time"
)

func subtitleTSAudio(data []byte) ([]byte, time.Duration, error) {
	res, err := demuxTSMode(data, false, true)
	if err != nil || len(res.audioSamps) == 0 {
		return nil, 0, errSubtitleCodec
	}
	cfg := res.aacCfg.fmp4Config()
	if cfg == nil {
		cfg = res.mp3Cfg.fmp4Config()
	}
	if cfg == nil {
		return nil, 0, errSubtitleCodec
	}
	first := res.audioSamps[0].pts90k
	unwrapAudioTimestamps(res.audioSamps, first)
	var offset time.Duration
	for i := 0; res.videoPID != 0 && i+tsPacketSize <= len(data); i += tsPacketSize {
		pkt := data[i : i+tsPacketSize]
		if pkt[0] != 0x47 || pkt[1]&0x40 == 0 || uint16(pkt[1]&31)<<8|uint16(pkt[2]) != res.videoPID || pkt[3]&0x10 == 0 {
			continue
		}
		pos := 4
		if pkt[3]&0x20 != 0 {
			pos += 1 + int(pkt[4])
		}
		if pos < len(pkt) {
			if pts, _, _, ok := parsePES(pkt[pos:]); ok {
				delta := (first - pts) % ts33BitMod
				if delta > ts33BitMod/2 {
					delta -= ts33BitMod
				} else if delta < -ts33BitMod/2 {
					delta += ts33BitMod
				}
				offset = scaleSubtitleTime(delta, hevcTimescale)
				break
			}
		}
	}
	samples := make([]fMP4Sample, 0, len(res.audioSamps))
	var at int64
	for _, sample := range res.audioSamps {
		dur := sample.dur
		if dur == 0 {
			dur = cfg.samplesPerFrame
		}
		pts := (sample.pts90k - first) * int64(cfg.sampleRate) / hevcTimescale
		if pts > at+int64(cfg.sampleRate)/100 {
			at = pts
		}
		samples = append(samples, fMP4Sample{DTS: at, Dur: dur, Data: sample.data})
		at += int64(dur)
	}
	return subtitleAudioFile(buildAudioTrak(2, cfg), cfg.sampleRate, samples), offset, nil
}

func subtitleADTSAudio(data []byte) ([]byte, error) {
	var cfg aacConfigInfo
	var samples []fMP4Sample
	var at int64
	for len(data) >= 7 {
		current, hdr, size, ok := parseADTSHeader(data)
		if !ok || size > len(data) {
			break
		}
		if len(samples) == 0 {
			cfg = current
		}
		duration := uint32(aacFrameSamples * (1 + int(data[6]&3)))
		samples = append(samples, fMP4Sample{DTS: at, Dur: duration, Data: data[hdr:size]})
		at += int64(duration)
		data = data[size:]
	}
	if len(samples) == 0 {
		return nil, errSubtitleCodec
	}
	return subtitleAudioFile(buildAudioTrak(2, cfg.fmp4Config()), cfg.sampleRate, samples), nil
}

func subtitleFragmentAudio(init, segment []byte) ([]byte, time.Duration, error) {
	moov := subtitleBox(init, 0, "moov")
	if moov.size == 0 {
		return nil, 0, errSubtitleCodec
	}
	children, err := parseBoxes(moov.payload(init, 0), moov.payloadOffset())
	if err != nil {
		return nil, 0, errSubtitleCodec
	}
	var audioInit, videoInit []byte
	for _, box := range children {
		if box.typ != fourCC("trak") {
			continue
		}
		trak := init[box.offset:box.end()]
		mdia := subtitleBox(box.payload(init, 0), box.payloadOffset(), "mdia")
		if mdia.size == 0 {
			continue
		}
		hdlr := subtitleBox(mdia.payload(init, 0), mdia.payloadOffset(), "hdlr")
		if hdlr.size < hdlr.headerSize+12 {
			continue
		}
		handler := string(hdlr.payload(init, 0)[8:12])
		if (handler != "soun" || audioInit != nil) && (handler != "vide" || videoInit != nil) {
			continue
		}
		var body bytes.Buffer
		for _, shared := range children {
			if shared.typ == fourCC("mvhd") || shared.typ == fourCC("mvex") {
				body.Write(init[shared.offset:shared.end()])
			}
		}
		body.Write(trak)
		if handler == "soun" {
			audioInit = buildMP4Box("moov", body.Bytes())
		} else {
			videoInit = buildMP4Box("moov", body.Bytes())
		}
	}
	meta, err := parseInitTrack(audioInit, false)
	if err != nil {
		return nil, 0, errSubtitleCodec
	}
	entries, raw := findInitStsdEntries(audioInit)
	if len(entries) == 0 || entries[0].typ == fourCC("enca") {
		return nil, 0, errSubtitleCodec
	}
	samples, err := ParseMoofSegment(segment, meta)
	if err != nil || len(samples) == 0 {
		return nil, 0, errSubtitleCodec
	}
	var offset time.Duration
	if video, err := parseInitTrack(videoInit, false); err == nil {
		if picture, err := ParseMoofSegment(segment, video); err == nil && len(picture) > 0 {
			first := picture[0].PTS
			for _, sample := range picture {
				first = min(first, sample.PTS)
			}
			audioTime := scaleSubtitleTime(samples[0].PTS-meta.MediaTimeOffset+meta.EditDelayTicks, meta.Timescale)
			videoTime := scaleSubtitleTime(first-video.MediaTimeOffset+video.EditDelayTicks, video.Timescale)
			offset = audioTime - videoTime
		}
	}
	for len(samples) > 0 && samples[0].PTS+int64(samples[0].Dur) <= meta.MediaTimeOffset-meta.EditDelayTicks {
		offset += scaleSubtitleTime(int64(samples[0].Dur), meta.Timescale)
		samples = samples[1:]
	}
	if len(samples) == 0 {
		return nil, 0, errSubtitleCodec
	}
	first := samples[0].DTS
	for i := range samples {
		samples[i].DTS -= first
		if samples[i].Dur == 0 {
			samples[i].Dur = max(1, meta.DefaultSampleDuration)
		}
	}
	entry := entries[0]
	var minf, mdia, trak bytes.Buffer
	minf.Write(buildMP4FullBox("smhd", 0, 0, make([]byte, 4)))
	minf.Write(buildDINF())
	minf.Write(buildEmptySampleTables(raw[entry.offset:entry.end()]))
	mdia.Write(buildMDHD(meta.Timescale))
	mdia.Write(buildHDLR("soun", "SoundHandler"))
	mdia.Write(buildMP4Box("minf", minf.Bytes()))
	trak.Write(buildTKHD(2, 0x0100, 0, 0))
	trak.Write(buildMP4Box("mdia", mdia.Bytes()))
	return subtitleAudioFile(buildMP4Box("trak", trak.Bytes()), meta.Timescale, samples), offset, nil
}

func subtitleBox(data []byte, start uint64, name string) mp4Box {
	boxes, _ := parseBoxes(data, start)
	for _, box := range boxes {
		if box.typ == fourCC(name) {
			return box
		}
	}
	return mp4Box{}
}

func subtitleAudioFile(trak []byte, rate uint32, samples []fMP4Sample) []byte {
	last := samples[len(samples)-1]
	duration := uint32(min(int64(math.MaxUint32), last.DTS+int64(last.Dur)))
	mvhd := buildMVHD(rate, 3)
	binary.BigEndian.PutUint32(mvhd[24:], duration)
	mehd := buildMP4FullBox("mehd", 0, 0, uint32Bytes(duration))
	mvex := buildMP4Box("mvex", append(mehd, buildTREX(2, 0, 0, 0x02000000)...))
	moov := buildMP4Box("moov", bytes.Join([][]byte{mvhd, trak, mvex}, nil))
	file := append(buildMP4Box("ftyp", []byte("isom\x00\x00\x00\x01isomiso6mp41")), moov...)
	start := 0
	seq := uint32(1)
	for i := 1; i < len(samples); i++ {
		if samples[i].DTS > samples[i-1].DTS+int64(samples[i-1].Dur) {
			file = append(file, muxFMP4Fragment(seq, nil, samples[start:i])...)
			start, seq = i, seq+1
		}
	}
	return append(file, muxFMP4Fragment(seq, nil, samples[start:])...)
}

func scaleSubtitleTime(ticks int64, rate uint32) time.Duration {
	return time.Duration(ticks/int64(rate))*time.Second + time.Duration(ticks%int64(rate))*time.Second/time.Duration(rate)
}

func stripSubtitleID3(data []byte) []byte {
	for len(data) >= 10 && string(data[:3]) == "ID3" {
		n := 10
		for _, b := range data[6:10] {
			if b&0x80 != 0 {
				return data
			}
		}
		n += int(data[6])<<21 | int(data[7])<<14 | int(data[8])<<7 | int(data[9])
		if data[3] == 4 && data[5]&0x10 != 0 {
			n += 10
		}
		if n > len(data) {
			return data
		}
		data = data[n:]
	}
	return data
}
