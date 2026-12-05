package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A YouTube video saves as one MP4 that holds both tracks, says its
// duration, and has a fragment for each video segment (#58), in H.264 and in
// AV1, which 2K and 4K come in.
func TestDownloadSABR(t *testing.T) {
	t.Parallel()
	for _, codec := range []string{"avc1", "av01"} {
		t.Run(codec, func(t *testing.T) { testDownloadSABR(t, codec) })
	}
}

func testDownloadSABR(t *testing.T, codec string) {
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	vInit = bytes.Replace(vInit, []byte("avc1"), []byte(codec), 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var parts []umpPart
		parts = append(parts, buildSABRMediaParts(1, "vid-dl", 136, true, 0, 0, 0, vInit)...)
		parts = append(parts, buildSABRMediaParts(2, "vid-dl", 140, true, 0, 0, 0, aInit)...)
		for i := range 3 {
			parts = append(parts, buildSABRMediaParts(byte(10+i), "vid-dl", 136, false, i+1, int64(i*1000), 1000, vSegs[i])...)
			parts = append(parts, buildSABRMediaParts(byte(20+i), "vid-dl", 140, false, i+1, int64(i*1000), 1000, aSegs[i])...)
		}
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer srv.Close()
	src := SABRSource{
		VideoID: "vid-dl", StreamingURL: srv.URL, UstreamerConfig: []byte("cfg"), PoToken: []byte("pot"),
		Video: SABRTrack{Itag: 136, Width: 1280, Height: 720, FPS: 30, Codecs: codec + ".4D401F"},
		Audio: &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
	}
	dst := filepath.Join(t.TempDir(), "v.mp4")
	var last, whole time.Duration
	if err := DownloadSABR(context.Background(), srv.Client(), nil, src, dst, func(done, total time.Duration) { last, whole = done, total }); err != nil {
		t.Fatal(err)
	}
	if last != 3*time.Second || whole != 3*time.Second {
		t.Errorf("progress ended at %v of %v, want 3s of 3s", last, whole)
	}
	if _, err := os.Stat(dst + ".part"); !os.IsNotExist(err) {
		t.Errorf("the .part file is left: %v", err)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for o := 0; o+8 <= len(b); {
		size := int(binary.BigEndian.Uint32(b[o:]))
		counts[string(b[o+4:o+8])]++
		if size < 8 {
			t.Fatalf("bad box at %d", o)
		}
		o += size
	}
	if counts["ftyp"] != 1 || counts["moov"] != 1 || counts["moof"] != 3 || counts["mdat"] != 3 {
		t.Fatalf("top-level boxes %v, want ftyp, moov and 3 moof+mdat", counts)
	}
	if n := bytes.Count(b, []byte("trak")); n != 2 {
		t.Errorf("%d tracks, want video and audio", n)
	}
	if !bytes.Contains(b, []byte(codec)) {
		t.Errorf("no %s sample entry", codec)
	}
	if !bytes.Contains(b, []byte("mehd")) {
		t.Error("no mehd: Media Foundation would show no duration")
	}
}

// Windows plays AV1, which MPEG-TS cannot carry, as one fMP4 stream of both
// tracks: an init and a fragment for each video segment.
func TestSABRProxyMuxedFMP4(t *testing.T) {
	t.Parallel()
	vInit, aInit, vSegs, aSegs := makeSynthSABRMedia()
	vInit = bytes.Replace(vInit, []byte("avc1"), []byte("av01"), 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var parts []umpPart
		parts = append(parts, buildSABRMediaParts(1, "vid-mx", 399, true, 0, 0, 0, vInit)...)
		parts = append(parts, buildSABRMediaParts(2, "vid-mx", 140, true, 0, 0, 0, aInit)...)
		for i := range 3 {
			parts = append(parts, buildSABRMediaParts(byte(10+i), "vid-mx", 399, false, i+1, int64(i*1000), 1000, vSegs[i])...)
			parts = append(parts, buildSABRMediaParts(byte(20+i), "vid-mx", 140, false, i+1, int64(i*1000), 1000, aSegs[i])...)
		}
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		_, _ = w.Write(writeUMPParts(parts))
	}))
	defer srv.Close()
	src := &SABRSource{
		VideoID: "vid-mx", StreamingURL: srv.URL, UstreamerConfig: []byte("cfg"), PoToken: []byte("pot"),
		Video:          SABRTrack{Itag: 399, Width: 1920, Height: 1080, FPS: 30, Codecs: "av01.0.08M.08"},
		Audio:          &SABRTrack{Itag: 140, AudioChannels: 2, Codecs: "mp4a.40.2"},
		ForceMuxedFMP4: true,
	}
	u, release, err := localProxy.registerOptions(context.Background(), "", StreamOptions{SABR: src, Client: srv.Client()}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	base := strings.TrimSuffix(u, "stream.m3u8")
	get := func(leaf string) []byte {
		r, err := http.Get(base + leaf)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", leaf, r.StatusCode, b)
		}
		return b
	}
	pl := string(get("stream.m3u8"))
	if !strings.Contains(pl, `#EXT-X-MAP:URI="init.mp4"`) || !strings.Contains(pl, "seg_2.m4s") || strings.Contains(pl, "seg_3.m4s") {
		t.Fatalf("playlist:\n%s", pl)
	}
	if init := get("init.mp4"); bytes.Count(init, []byte("trak")) != 2 || !bytes.Contains(init, []byte("av01")) {
		t.Fatal("init.mp4 does not hold the AV1 and the audio track")
	}
	for i := range 3 {
		if seg := get(fmt.Sprintf("seg_%d.m4s", i)); string(seg[4:8]) != "moof" || bytes.Count(seg, []byte("traf")) != 2 {
			t.Fatalf("seg_%d.m4s is not one fragment of both tracks", i)
		}
	}
}
