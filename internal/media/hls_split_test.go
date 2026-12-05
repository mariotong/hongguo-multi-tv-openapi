package media

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// splitCDN serves testdata/ts/avc_aac.ts as each segment of a VOD playlist,
// behind a master playlist of two variants of it.
func splitCDN(t *testing.T, media string) *httptest.Server {
	t.Helper()
	seg, err := os.ReadFile("../../testdata/ts/avc_aac.ts")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2400000\nhigh.m3u8\n")
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, media)
		default:
			w.Write(seg)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func splitProxy(t *testing.T, cdn *httptest.Server) (string, func()) {
	t.Helper()
	old := splitAudioSupported
	splitAudioSupported = true
	t.Cleanup(func() { splitAudioSupported = old })
	proxy := &streamProxy{routes: map[string]*proxyRoute{}, client: cdn.Client()}
	u, release, err := proxy.registerOptions(context.Background(), cdn.URL+"/master.m3u8", StreamOptions{SplitAudio: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return u, release
}

var playlistURL = regexp.MustCompile(`(?m)^http\S+`)

// pidsWithPayload returns the PIDs of a TS's packets that carry payload.
func pidsWithPayload(ts []byte) map[uint16]bool {
	pids := map[uint16]bool{}
	for i := 0; i+tsPacketSize <= len(ts); i += tsPacketSize {
		if _, ok := tsPayload(ts[i : i+tsPacketSize]); ok {
			pids[binary.BigEndian.Uint16(ts[i+1:i+3])&0x1FFF] = true
		}
	}
	return pids
}

// The player gets the segments of a split stream without their sound, and
// the sound alone, every segment of it, from audio.ts (#26).
func TestSplitServesPictureAndSoundApart(t *testing.T) {
	cdn := splitCDN(t, "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\na.ts\n#EXTINF:2.0,\nb.ts\n#EXTINF:2.0,\nc.ts\n#EXT-X-ENDLIST\n")
	u, _ := splitProxy(t, cdn)

	master := string(get(t, u))
	variants := playlistURL.FindAllString(master, -1)
	if len(variants) != 1 {
		t.Fatalf("master keeps %d variants, want the one of most bits:\n%s", len(variants), master)
	}
	segs := playlistURL.FindAllString(string(get(t, variants[0])), -1)
	if len(segs) != 3 {
		t.Fatalf("%d segments, want 3", len(segs))
	}

	orig, _ := os.ReadFile("../../testdata/ts/avc_aac.ts")
	video, _ := tsStreams(orig, isVideoStreamType)
	sound, _ := tsStreams(orig, isSplitSoundType)
	if len(video) != 1 || len(sound) != 1 {
		t.Fatalf("sample streams: video %v, sound %v", video, sound)
	}

	pic := get(t, segs[0])
	if s, _ := tsStreams(pic, isSplitSoundType); len(s) != 0 {
		t.Fatalf("picture segment's PMT lists sound %v", s)
	}
	if p := pidsWithPayload(pic); !p[video[0]] || p[sound[0]] {
		t.Fatalf("picture segment carries %v, want video %d and no sound %d", p, video[0], sound[0])
	}

	snd := get(t, u[:strings.LastIndexByte(u, '/')+1]+"audio.ts?from=0")
	if v, _ := tsStreams(snd, isVideoStreamType); len(v) != 0 {
		t.Fatalf("audio.ts's PMT lists video %v", v)
	}
	if p := pidsWithPayload(snd); p[video[0]] || !p[sound[0]] {
		t.Fatalf("audio.ts carries %v, want sound %d and no video %d", p, sound[0], video[0])
	}
	want := 0
	for i := 0; i+tsPacketSize <= len(orig); i += tsPacketSize {
		if binary.BigEndian.Uint16(orig[i+1:i+3])&0x1FFF == sound[0] {
			want++
		}
	}
	got := 0
	for i := 0; i+tsPacketSize <= len(snd); i += tsPacketSize {
		if binary.BigEndian.Uint16(snd[i+1:i+3])&0x1FFF == sound[0] {
			got++
		}
	}
	if got != 3*want {
		t.Fatalf("audio.ts has %d sound packets, want all 3 segments' %d", got, 3*want)
	}
}

// A stream the player must decrypt or demux itself is not split: its
// segments keep their sound.
func TestSplitLeavesOtherStreams(t *testing.T) {
	for name, media := range map[string]string{
		"encrypted": "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXTINF:2.0,\na.ts\n#EXT-X-ENDLIST\n",
		"fMP4":      "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.0,\na.ts\n#EXT-X-ENDLIST\n",
		"live":      "#EXTM3U\n#EXTINF:2.0,\na.ts\n",
	} {
		t.Run(name, func(t *testing.T) {
			u, _ := splitProxy(t, splitCDN(t, media))
			variant := playlistURL.FindString(string(get(t, u)))
			seg := playlistURL.FindAllString(string(get(t, variant)), -1)
			pic := get(t, seg[len(seg)-1])
			if s, _ := tsStreams(pic, isSplitSoundType); len(s) != 1 {
				t.Fatalf("segment lost its sound: %v", s)
			}
		})
	}
}
