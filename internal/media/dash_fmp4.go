package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// buildDASHMuxedInit is the init of one fMP4 holding both tracks. A file,
// unlike a stream, says its duration, when dur is given: Media Foundation
// reads none from its fragments.
func buildDASHMuxedInit(vInit []byte, vMeta *InitTrackMeta, aInit []byte, aMeta *InitTrackMeta, fallbackW, fallbackH int, dur time.Duration) ([]byte, error) {
	if vMeta == nil || vMeta.Timescale == 0 || len(vInit) == 0 {
		return nil, errors.New("media: missing video init data for muxed fMP4")
	}
	vEntries, vRaw := findInitStsdEntries(vInit)
	if len(vEntries) == 0 {
		return nil, errors.New("media: video init missing stsd sample entry")
	}
	ve := vEntries[0]
	vEntry := bytes.Clone(vRaw[ve.offset:ve.end()])
	if len(vEntry) < 8 {
		return nil, errors.New("media: truncated video sample entry")
	}
	switch ve.typ {
	case fourCC("hev1"):
		if len(vMeta.SPS) > 0 && len(vMeta.PPS) > 0 {
			copy(vEntry[4:8], "hvc1")
		}
	case fourCC("dvhe"):
		copy(vEntry[4:8], "dvh1")
	}

	var width, height uint16
	if ep := ve.payload(vRaw, 0); len(ep) >= 28 {
		width = binary.BigEndian.Uint16(ep[24:26])
		height = binary.BigEndian.Uint16(ep[26:28])
	}
	if width == 0 && fallbackW > 0 && fallbackW <= math.MaxUint16 {
		width = uint16(fallbackW)
	}
	if height == 0 && fallbackH > 0 && fallbackH <= math.MaxUint16 {
		height = uint16(fallbackH)
	}

	var vMinf bytes.Buffer
	vMinf.Write(buildMP4FullBox("vmhd", 0, 1, make([]byte, 8)))
	vMinf.Write(buildDINF())
	vMinf.Write(buildEmptySampleTables(vEntry))

	var vMdia bytes.Buffer
	vMdia.Write(buildMDHD(vMeta.Timescale))
	vMdia.Write(buildHDLR("vide", "VideoHandler"))
	vMdia.Write(buildMP4Box("minf", vMinf.Bytes()))

	var vTrak bytes.Buffer
	vTrak.Write(buildTKHD(1, 0, width, height))
	vTrak.Write(buildMP4Box("mdia", vMdia.Bytes()))
	videoTrak := buildMP4Box("trak", vTrak.Bytes())

	hasAudio := aMeta != nil && len(aInit) > 0
	var audioTrak []byte
	if hasAudio {
		if aMeta.Timescale == 0 {
			return nil, errors.New("media: invalid audio timescale for muxed fMP4")
		}
		aEntries, aRaw := findInitStsdEntries(aInit)
		if len(aEntries) == 0 {
			return nil, errors.New("media: audio init missing stsd sample entry")
		}
		ae := aEntries[0]
		aEntry := bytes.Clone(aRaw[ae.offset:ae.end()])

		var aMinf bytes.Buffer
		aMinf.Write(buildMP4FullBox("smhd", 0, 0, make([]byte, 4)))
		aMinf.Write(buildDINF())
		aMinf.Write(buildEmptySampleTables(aEntry))

		var aMdia bytes.Buffer
		aMdia.Write(buildMDHD(aMeta.Timescale))
		aMdia.Write(buildHDLR("soun", "SoundHandler"))
		aMdia.Write(buildMP4Box("minf", aMinf.Bytes()))

		var aTrak bytes.Buffer
		aTrak.Write(buildTKHD(2, 0x0100, 0, 0))
		aTrak.Write(buildMP4Box("mdia", aMdia.Bytes()))
		audioTrak = buildMP4Box("trak", aTrak.Bytes())
	}

	var ftypBody bytes.Buffer
	ftypBody.WriteString("isom")
	_ = binary.Write(&ftypBody, binary.BigEndian, uint32(1))
	ftypBody.WriteString("isomiso5iso6mp41cmfc")
	ftyp := buildMP4Box("ftyp", ftypBody.Bytes())

	nextTrackID := uint32(2)
	if hasAudio {
		nextTrackID = 3
	}
	mvhd := buildMVHD(vMeta.Timescale, nextTrackID)

	var mvexBody bytes.Buffer
	if dur > 0 {
		ticks := uint32(min(dur.Seconds()*float64(vMeta.Timescale), math.MaxUint32))
		binary.BigEndian.PutUint32(mvhd[24:], ticks) // after mvhd's header, version, creation, modification and timescale
		mvexBody.Write(buildMP4FullBox("mehd", 0, 0, binary.BigEndian.AppendUint32(nil, ticks)))
	}
	mvexBody.Write(buildTREX(1, 0, 0, 0))
	if hasAudio {
		mvexBody.Write(buildTREX(2, 0, 0, 0x02000000))
	}

	var moovBody bytes.Buffer
	moovBody.Write(mvhd)
	moovBody.Write(videoTrak)
	if hasAudio {
		moovBody.Write(audioTrak)
	}
	moovBody.Write(buildMP4Box("mvex", mvexBody.Bytes()))
	moov := buildMP4Box("moov", moovBody.Bytes())

	out := make([]byte, 0, len(ftyp)+len(moov))
	out = append(out, ftyp...)
	out = append(out, moov...)
	return out, nil
}

func muxDASHSegmentToFMP4(seqNum uint32, vMeta *InitTrackMeta, vSamples []fMP4Sample, aMeta *InitTrackMeta, aSamples []fMP4Sample) ([]byte, error) {
	if vMeta == nil || vMeta.Timescale == 0 {
		return nil, errors.New("media: missing video metadata for fMP4 mux")
	}
	if len(vSamples) == 0 {
		return nil, errors.New("media: empty video subsegment")
	}

	outV := make([]fMP4Sample, len(vSamples))
	for i, s := range vSamples {
		dts := max(s.DTS+vMeta.EditDelayTicks, 0)
		adjPTS := s.PTS - vMeta.MediaTimeOffset + vMeta.EditDelayTicks
		dur := s.Dur
		if dur == 0 {
			dur = vMeta.DefaultSampleDuration
		}
		if dur == 0 {
			dur = 1
		}
		outV[i] = fMP4Sample{
			DTS:    dts,
			PTS:    adjPTS,
			Dur:    dur,
			IsSync: s.IsSync,
			Data:   s.Data,
		}
	}

	var outA []fMP4Sample
	if aMeta != nil && len(aSamples) > 0 {
		outA = make([]fMP4Sample, 0, len(aSamples))
		for _, s := range aSamples {
			if len(s.Data) == 0 {
				continue
			}
			dur := s.Dur
			if dur == 0 {
				dur = aMeta.DefaultSampleDuration
			}
			if dur == 0 {
				dur = aacFrameSamples
			}
			adjPTS := s.PTS - aMeta.MediaTimeOffset + aMeta.EditDelayTicks
			if len(outA) == 0 && adjPTS+int64(dur) <= 0 {
				continue
			}
			ts := max(adjPTS, 0)
			outA = append(outA, fMP4Sample{
				DTS:    ts,
				PTS:    ts,
				Dur:    dur,
				IsSync: true,
				Data:   s.Data,
			})
		}
	}

	return muxFMP4Fragment(seqNum, outV, outA), nil
}

func buildMuxedFMP4Playlist(v *dashTrackState) string {
	targetDur := maxSegmentDurationCeil(v.sidx)
	var b strings.Builder
	b.Grow(256 + len(v.sidx.Refs)*32)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")

	scale := float64(v.sidx.Timescale)
	for i, ref := range v.sidx.Refs {
		dur := float64(ref.Duration) / scale
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n", dur)
		fmt.Fprintf(&b, "seg_%d.m4s\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}
