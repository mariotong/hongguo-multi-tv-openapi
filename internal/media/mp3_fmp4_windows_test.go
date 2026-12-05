//go:build windows

package media

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// muxFramesToFMP4 drives fragCutter over d and concatenates the active init.mp4
// and its matching moof+mdat fragments into a single playable fragmented MP4.
func muxFramesToFMP4(t *testing.T, d frameReader) []byte {
	t.Helper()
	p := &flvPlan{grew: make(chan struct{}), live: true, frag: true, keySeq: -1, startSeq: 0}
	c := newFragCutter(p)
	for {
		f, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if _, err := c.add(f, d); err != nil {
			t.Fatalf("fragCutter.add: %v", err)
		}
	}
	c.broke()
	if len(p.inits) == 0 || len(p.segs) == 0 {
		t.Fatalf("no fMP4 output: %d inits, %d segs", len(p.inits), len(p.segs))
	}
	initIdx := len(p.inits) - 1
	var out bytes.Buffer
	out.Write(p.inits[initIdx])
	nSegs := 0
	for _, s := range p.segs {
		if s.init == initIdx {
			out.Write(s.data)
			nSegs++
		}
	}
	if nSegs == 0 {
		t.Fatalf("no segments matched init %d", initIdx)
	}
	return out.Bytes()
}

// muxFLVToTSFMP4 converts an HEVC+MP3 FLV into MPEG-TS via flvChunk.mux and
// then remuxes that MPEG-TS into fMP4 via probeTSHasHEVC + remuxTSToFMP4.
func muxFLVToTSFMP4(t *testing.T, flvData []byte) []byte {
	t.Helper()
	d, err := openFLVReader(bytes.NewReader(flvData))
	if err != nil {
		t.Fatalf("openFLVReader: %v", err)
	}
	ch := &flvChunk{}
	for {
		f, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("flv next: %v", err)
		}
		ch.video, ch.audio = d.tracks()
		ch.add(f)
	}
	tsData, err := ch.mux()
	if err != nil {
		t.Fatalf("flvChunk.mux: %v", err)
	}
	plan, hasHEVC, err := probeTSHasHEVC(tsData)
	if err != nil || !hasHEVC {
		t.Fatalf("probeTSHasHEVC: hasHEVC=%v err=%v", hasHEVC, err)
	}
	if !plan.hasAudio || plan.sampleRate == 0 {
		t.Fatalf("probeTSHasHEVC missed MP3 audio: %+v", plan)
	}
	frag, err := remuxTSToFMP4(tsData, 1, plan)
	if err != nil {
		t.Fatalf("remuxTSToFMP4: %v", err)
	}
	var out bytes.Buffer
	out.Write(plan.initMP4)
	out.Write(frag)
	return out.Bytes()
}

// TestMP3FMP4MediaFoundationDecode verifies with real Windows Media Foundation
// (IMFSourceReader) that our generated MP3 fMP4 files decode both non-zero
// float32 PCM audio and real video frames across FLV and MPEG-TS pipelines.
func TestMP3FMP4MediaFoundationDecode(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	hevcMP3FLV := mixFLVVideoAudio(readFLVFixture(t, "hevc_aac.flv"), readFLVFixture(t, "avc_mp3.flv"))
	hasHEVCDecoder := mfDecoderInstalled(mfVideoFormatHEVC)

	cases := []struct {
		name     string
		fileName string
		isHEVC   bool
		build    func(t *testing.T) []byte
	}{
		{
			name:     "flv_avc_mp3",
			fileName: "avc_mp3.mp4",
			build: func(t *testing.T) []byte {
				d, err := openFLVReader(bytes.NewReader(readFLVFixture(t, "avc_mp3.flv")))
				if err != nil {
					t.Fatalf("openFLVReader: %v", err)
				}
				return muxFramesToFMP4(t, d)
			},
		},
		{
			name:     "flv_hevc_mp3",
			fileName: "hevc_mp3.mp4",
			isHEVC:   true,
			build: func(t *testing.T) []byte {
				d, err := openFLVReader(bytes.NewReader(hevcMP3FLV))
				if err != nil {
					t.Fatalf("openFLVReader: %v", err)
				}
				return muxFramesToFMP4(t, d)
			},
		},
		{
			name:     "ts_avc_mp3",
			fileName: "ts_avc_mp3.mp4",
			build: func(t *testing.T) []byte {
				d := &tsReader{r: bytes.NewReader(readTSFixture(t, "avc_mp3.ts"))}
				return muxFramesToFMP4(t, d)
			},
		},
		{
			name:     "ts_fmp4_hevc_mp3",
			fileName: "ts_hevc_mp3.mp4",
			isHEVC:   true,
			build: func(t *testing.T) []byte {
				return muxFLVToTSFMP4(t, hevcMP3FLV)
			},
		},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mp4Data := tc.build(t)
			mp4Path := filepath.Join(dir, tc.fileName)
			if err := os.WriteFile(mp4Path, mp4Data, 0o600); err != nil {
				t.Fatalf("write %s: %v", mp4Path, err)
			}

			f, err := Open(mp4Path)
			if err != nil {
				t.Fatalf("Open(%s): %v", tc.fileName, err)
			}
			defer f.Close()
			if !f.hasAudio {
				t.Fatalf("Open(%s): hasAudio=false, want true", tc.fileName)
			}
			if f.W <= 0 || f.H <= 0 {
				t.Fatalf("Open(%s): invalid video dimensions %dx%d", tc.fileName, f.W, f.H)
			}

			// Decode real float32 stereo PCM audio via IMFSourceReader.
			ad, err := f.Audio()
			if err != nil {
				t.Fatalf("f.Audio(): %v", err)
			}
			defer ad.Close()

			buf := make([]float32, 4096)
			var totalSamples int64
			var peak float64
			var sumSq float64
			for {
				n, err := ad.Read(buf)
				for i := range n {
					v := math.Abs(float64(buf[i]))
					if v > peak {
						peak = v
					}
					sumSq += float64(buf[i]) * float64(buf[i])
				}
				totalSamples += int64(n)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("AudioDecoder.Read after %d samples: %v", totalSamples, err)
				}
			}
			if totalSamples == 0 {
				t.Fatalf("decoded 0 PCM audio samples from %s", tc.fileName)
			}
			rms := math.Sqrt(sumSq / float64(totalSamples))
			frames := totalSamples / int64(ad.Channels())
			durSec := float64(frames) / float64(ad.SampleRate())
			t.Logf("%s: Media Foundation audio decoded %d samples (%d stereo frames, %.3fs @ %dHz), peak=%.4f rms=%.4f",
				tc.name, totalSamples, frames, durSec, ad.SampleRate(), peak, rms)
			if peak <= 0.001 {
				t.Fatalf("expected non-silent decoded MP3 audio, got peak=%.6f rms=%.6f", peak, rms)
			}

			// Decode at least 1 real video frame alongside the MP3 audio track.
			vd, err := f.Video()
			if err != nil {
				t.Fatalf("f.Video(): %v", err)
			}
			defer vd.Close()

			vf, err := vd.Next()
			if err != nil {
				if tc.isHEVC && !hasHEVCDecoder {
					t.Logf("%s: HEVC Video Extension not installed on this host, skipping video pixel check (%v)", tc.name, err)
					return
				}
				t.Fatalf("VideoDecoder.Next(): %v", err)
			}
			if vf.Image == nil || vf.Image.Bounds().Dx() <= 0 || vf.Image.Bounds().Dy() <= 0 {
				t.Fatalf("decoded empty video frame: %+v", vf)
			}
			t.Logf("%s: Media Foundation video decoded frame %dx%d (duration=%v)",
				tc.name, vf.Image.Bounds().Dx(), vf.Image.Bounds().Dy(), vf.Duration)
		})
	}
}
