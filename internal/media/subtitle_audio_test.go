//go:build darwin || windows || (linux && !android)

package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

type subtitleTestPlayback struct{ address string }

func (s subtitleTestPlayback) subtitleSource() subtitleLocation {
	return subtitleLocation{url: s.address}
}

func TestSubtitleAudioReadsHLSAndFLVThroughPlaybackProxy(t *testing.T) {
	requireSubtitleDecoder(t)
	ts := readSubtitleFixture(t, "../../testdata/ts/avc_aac.ts")
	flv := readSubtitleFixture(t, "../../testdata/flv/avc_aac.flv")
	for _, filename := range []string{"fixture.m3u8", "fixture.flv"} {
		t.Run(filename, func(t *testing.T) {
			var served atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Referer") != "https://fixture.invalid/" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/fixture.m3u8":
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:8\n#EXTINF:8.0,\na.ts\n#EXT-X-ENDLIST\n")
				case "/fixture.flv", "/a.ts":
					served.Add(1)
					data := ts
					if r.URL.Path == "/fixture.flv" {
						data = flv
					}
					http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			proxy, release, err := localProxy.registerOptions(ctx, upstream.URL+"/"+filename, StreamOptions{Headers: map[string]string{"Referer": "https://fixture.invalid/"}}, true)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			reader, err := OpenSubtitleAudio(ctx, subtitleTestPlayback{proxy}, "http://unused.invalid", StreamOptions{}, false)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			for _, at := range []time.Duration{time.Second, 3 * time.Second, 2 * time.Second} {
				assertSubtitlePCM(t, reader, ctx, at)
			}
			if served.Load() == 0 {
				t.Fatal("audio never came from the active route")
			}
		})
	}
}

func TestSubtitleAudioReadsLiveFLVAndTS(t *testing.T) {
	requireSubtitleDecoder(t)
	for _, ext := range []string{"flv", "ts"} {
		t.Run(ext, func(t *testing.T) {
			fixture := readSubtitleFixture(t, "../../testdata/"+ext+"/avc_aac."+ext)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(fixture)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			audio, err := OpenSubtitleAudio(ctx, nil, upstream.URL+"/live."+ext, StreamOptions{}, true)
			if err != nil {
				t.Fatal(err)
			}
			defer audio.Close()
			assertSubtitlePCM(t, audio, ctx, 15*time.Second)
			assertSubtitlePCM(t, audio, ctx, 15500*time.Millisecond)
		})
	}
}

func TestSubtitleAudioDecodesADTSAndRangedFMP4(t *testing.T) {
	requireSubtitleDecoder(t)
	ts := readSubtitleFixture(t, "../../testdata/ts/avc_aac.ts")
	track, err := demuxTSMode(ts, false, true)
	if err != nil || track.aacCfg == nil {
		t.Fatalf("fixture AAC: %v", err)
	}
	cfg := track.aacCfg
	meta := &InitTrackMeta{AudioObjectType: cfg.audioObjectType, SampleRateIndex: cfg.freqIdx, ChannelConfig: cfg.asc[1] >> 3 & 15}
	var adts []byte
	for _, frame := range track.audioSamps {
		adts = append(adts, wrapAACWithADTS(frame.data, meta)...)
	}
	mp4, _, err := subtitleTSAudio(ts)
	if err != nil {
		t.Fatal(err)
	}
	fragment := subtitleBox(mp4, 0, "moof").offset
	for _, tc := range []struct {
		name, playlist string
	}{
		{"adts", "#EXTINF:8.0,\nsound.aac\n"},
		{"fmp4", fmt.Sprintf("#EXT-X-MAP:URI=\"sound.mp4\",BYTERANGE=\"%d@0\"\n#EXTINF:8.0,\n#EXT-X-BYTERANGE:%d@%d\nsound.mp4\n", fragment, uint64(len(mp4))-fragment, fragment)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/audio.m3u8":
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:8\n"+tc.playlist+"#EXT-X-ENDLIST\n")
				case "/sound.aac":
					http.ServeContent(w, r, "sound.aac", time.Time{}, bytes.NewReader(adts))
				case "/sound.mp4":
					if r.Header.Get("Range") == "" {
						t.Error("fMP4 reader downloaded the complete resource")
					}
					http.ServeContent(w, r, "sound.mp4", time.Time{}, bytes.NewReader(mp4))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			audio, err := OpenSubtitleAudio(ctx, nil, server.URL+"/audio.m3u8", StreamOptions{}, false)
			if err != nil {
				t.Fatal(err)
			}
			defer audio.Close()
			assertSubtitlePCM(t, audio, ctx, time.Second)
		})
	}
}

func TestSubtitleAudioReadsIndependentDASHAndSABRTracks(t *testing.T) {
	requireSubtitleDecoder(t)
	ts := readSubtitleFixture(t, "../../testdata/ts/avc_aac.ts")
	mp4, _, err := subtitleTSAudio(ts)
	if err != nil {
		t.Fatal(err)
	}
	start := subtitleBox(mp4, 0, "moof").offset
	init, fragment := mp4[:start], mp4[start:]
	t.Run("DASH", func(t *testing.T) {
		video, _, vi, vx, _, _ := buildSynthDASHFiles()
		meta, err := ParseInitTrack(init)
		if err != nil {
			t.Fatal(err)
		}
		index := makeSynthSIDX(0, meta.Timescale, 0, 0, []struct{ size, dur uint32 }{{uint32(len(fragment)), 8 * meta.Timescale}})
		audio := bytes.Join([][]byte{init, index, fragment}, nil)
		var videoReads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/audio.mp4" {
				http.ServeContent(w, r, "audio.mp4", time.Time{}, bytes.NewReader(audio))
			} else {
				videoReads.Add(1)
				http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(video))
			}
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		opts := StreamOptions{DASH: &DASHSource{
			ForceMuxedFMP4: true,
			Video:          DASHTrack{URLs: []string{srv.URL + "/video.mp4"}, InitRange: vi, IndexRange: vx},
			Audio:          &DASHTrack{URLs: []string{srv.URL + "/audio.mp4"}, InitRange: fmt.Sprintf("0-%d", len(init)-1), IndexRange: fmt.Sprintf("%d-%d", len(init), len(init)+len(index)-1)},
		}}
		proxy, release, err := localProxy.registerOptions(ctx, "", opts, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		before := videoReads.Load()
		reader, err := OpenSubtitleAudio(ctx, subtitleTestPlayback{proxy}, "", StreamOptions{}, false)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		assertSubtitlePCM(t, reader, ctx, time.Second)
		if videoReads.Load() != before {
			t.Fatal("subtitle audio fetched the DASH video track")
		}
	})
	t.Run("SABR", func(t *testing.T) {
		video, _, vidSegments, _ := makeSynthSABRMedia()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			parts := []umpPart{
				buildSABRFormatInitMetaPart("clip", 136, 1, 8000, `video/mp4; codecs="avc1.4D401F"`),
				buildSABRFormatInitMetaPart("clip", 140, 1, 8000, `audio/mp4; codecs="mp4a.40.2"`),
			}
			parts = append(parts, buildSABRMediaParts(1, "clip", 136, true, 0, 0, 0, video)...)
			parts = append(parts, buildSABRMediaParts(2, "clip", 140, true, 0, 0, 0, init)...)
			parts = append(parts, buildSABRMediaParts(3, "clip", 136, false, 1, 0, 8000, vidSegments[0])...)
			parts = append(parts, buildSABRMediaParts(4, "clip", 140, false, 1, 0, 8000, fragment)...)
			w.Header().Set("Content-Type", "application/vnd.yt-ump")
			_, _ = w.Write(writeUMPParts(parts))
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		proxy, release, err := localProxy.registerOptions(ctx, "", StreamOptions{Client: srv.Client(), SABR: &SABRSource{
			VideoID: "clip", StreamingURL: srv.URL + "/edge", UstreamerConfig: []byte("test"), Duration: 8 * time.Second, ForceMuxedFMP4: true,
			Video: SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Codecs: "avc1.4D401F"},
			Audio: &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		}}, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		before := calls.Load()
		reader, err := OpenSubtitleAudio(ctx, subtitleTestPlayback{proxy}, "", StreamOptions{}, false)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		assertSubtitlePCM(t, reader, ctx, time.Second)
		if calls.Load() != before {
			t.Fatal("subtitle audio missed the active SABR cache")
		}
	})
}

func TestSubtitleAudioProgressiveSeek(t *testing.T) {
	requireSubtitleDecoder(t)
	ts := readSubtitleFixture(t, "../../testdata/ts/avc_aac.ts")
	mp4, _, err := subtitleTSAudio(ts)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "sound.mp4", time.Time{}, bytes.NewReader(mp4))
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	reader, err := OpenSubtitleAudio(ctx, nil, upstream.URL+"/sound.mp4", StreamOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, at := range []time.Duration{0, 3 * time.Second, time.Second} {
		assertSubtitlePCM(t, reader, ctx, at)
	}
}

func TestSubtitleAudioReportsMissingTrack(t *testing.T) {
	requireSubtitleDecoder(t)
	reader, err := OpenSubtitleAudio(t.Context(), nil, "../../testdata/silent.mp4", StreamOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := reader.Read(ctx, 0, time.Second); err == nil || errors.Is(err, io.EOF) || ctx.Err() != nil {
		t.Fatalf("expected an immediate audio-track error, got %v", err)
	}
}

func assertSubtitlePCM(t *testing.T, reader *SubtitleAudio, ctx context.Context, at time.Duration) {
	t.Helper()
	const length = 500 * time.Millisecond
	chunk, err := reader.Read(ctx, at, length)
	if err != nil || chunk.Start != at || chunk.End != at+length || len(chunk.Samples) != SubtitleSampleRate/2 {
		t.Fatalf("read %v returned %v-%v, %d samples, error %v", at, chunk.Start, chunk.End, len(chunk.Samples), err)
	}
	var nonzero int
	for _, sample := range chunk.Samples {
		if sample < -100 || sample > 100 {
			nonzero++
		}
	}
	if nonzero < SubtitleSampleRate/20 {
		t.Fatalf("read %v contained only %d audible samples", at, nonzero)
	}
}

func readSubtitleFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
