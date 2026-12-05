package media

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The fixtures are flv's, copied into MPEG-TS:
//
//	ffmpeg -i ../flv/avc_aac.flv -c copy -f mpegts avc_aac.ts
//
// avc_recovery_mp2.ts instead has H.264 open GOPs with recovery points and no
// IDR, matching an IPTV stream joined after its encoder started:
//
//	ffmpeg -f lavfi -i testsrc2=size=128x72:rate=25 -f lavfi -i sine=frequency=440:sample_rate=48000 -t 4 \
//	  -c:v libx264 -preset fast -crf 32 -x264-params keyint=25:min-keyint=25:scenecut=0:open-gop=1:repeat-headers=1 \
//	  -c:a mp2 -b:a 64k -bsf:v filter_units=remove_types=5 -f mpegts avc_recovery_mp2.ts
func readTSFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "ts", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A live MPEG-TS, as IPTV panels serve their channels, with no extension or
// with .ts, plays as live HLS; where it breaks, it is opened again and its
// timeline goes on after a discontinuity (#30).
func TestTSLivePlaysAsHLS(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	withHEVCToFMP4(t, false)
	for _, tc := range []struct {
		name, path, file string
		types            []byte
	}{
		{"no extension", "/live/user/pass/88", "avc_aac.ts", []byte{tsStreamAVC, tsStreamAAC}},
		{".ts", "/live/88.ts", "avc_aac.ts", []byte{tsStreamAVC, tsStreamAAC}},
		{"hevc", "/live/89", "hevc_aac.ts", []byte{tsStreamHEVC, tsStreamAAC}},
		{"mp3", "/live/90", "avc_mp3.ts", []byte{tsStreamAVC, tsStreamMP3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := readTSFixture(t, tc.file)
			var conns atomic.Int32
			serve := func(w http.ResponseWriter, r *http.Request) {
				conns.Add(1)
				w.Header().Set("Content-Type", "video/mp2t")
				http.ServeContent(w, r, "channel.ts", time.Time{}, bytes.NewReader(file)) // then the stream breaks
			}
			playlist, video, audio, types := playFLV(t, tc.path, serve, false, func(p string) bool {
				return strings.Contains(p, "#EXT-X-DISCONTINUITY\n")
			})
			if ended(playlist) || strings.Contains(playlist, "PLAYLIST-TYPE") {
				t.Fatalf("not live:\n%s", playlist)
			}
			if conns.Load() < 2 || video == 0 || audio == 0 || !bytes.Equal(types, tc.types) {
				t.Fatalf("%d connections, %d video and %d audio PES, types % x (want % x)", conns.Load(), video, audio, types, tc.types)
			}
		})
	}
}

func TestTSLiveRecoveryRenditions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	for _, tc := range []struct {
		name     string
		mfRawMP2 bool
	}{
		{"MPEG-TS", false},
		{"Media Foundation", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testTSLiveRecoveryRenditions(t, tc.mfRawMP2) })
	}
}

func testTSLiveRecoveryRenditions(t *testing.T, mfRawMP2 bool) {
	t.Helper()
	file := readTSFixture(t, "avc_recovery_mp2.ts")
	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conns.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(file)
	}))
	defer srv.Close()
	stream, release, err := localProxy.registerOptions(t.Context(), srv.URL+"/live", StreamOptions{mfRawMP2: mfRawMP2}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	base, _ := strings.CutSuffix(stream, "stream.m3u8")
	master := string(get(t, stream))
	if !strings.Contains(master, `URI="audio.m3u8"`) || !strings.Contains(master, "\nvideo.m3u8\n") {
		t.Fatalf("missing audio or video rendition:\n%s", master)
	}
	video := string(get(t, base+"video.m3u8"))
	audio := string(get(t, base+"audio.m3u8"))
	// This fixture yields one segment per connection, and the live playlists
	// wait for two segments. Both should contain the reconnected segment.
	const videoLeaf = "flv/1.m4s"
	wantDiscontinuity := !mfRawMP2
	if conns.Load() < 2 || !strings.Contains(video, videoLeaf+"\n") ||
		!strings.Contains(video, "#EXT-X-MAP:") ||
		strings.Contains(video, "#EXT-X-DISCONTINUITY\n") != wantDiscontinuity ||
		strings.Contains(audio, "#EXT-X-DISCONTINUITY\n") != wantDiscontinuity {
		t.Fatalf("unexpected reconnect in playlists:\nvideo:\n%s\naudio:\n%s", video, audio)
	}
	if fragment := get(t, base+videoLeaf); !bytes.Contains(fragment, []byte("moof")) {
		t.Fatalf("video segment %q has no MP4 fragment", videoLeaf)
	}
	audioLeaf := "flv/1.audio.ts"
	if mfRawMP2 {
		audioLeaf = "flv/1.audio.mp2"
	}
	if !strings.Contains(audio, audioLeaf+"\n") {
		t.Fatalf("missing matching audio segment %q", audioLeaf)
	}
	data := get(t, base+audioLeaf)
	if mfRawMP2 {
		// The fixture's MPEG-1 Layer II frames are 192 bytes at 64 kb/s, 48 kHz.
		if len(data) < 2*192 || len(data)%192 != 0 ||
			data[0] != 0xff || data[1] != 0xfd || data[192] != 0xff || data[193] != 0xfd {
			t.Fatalf("audio segment %q does not contain complete MP2 frames (%d bytes)", audioLeaf, len(data))
		}
		return
	}
	_, a, types := tsCounts(t, data)
	if a == 0 || !bytes.Equal(types, []byte{tsStreamMP3}) {
		t.Fatalf("audio segment %q has %d audio packets, types %x", audioLeaf, a, types)
	}
}
