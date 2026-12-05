package media

import (
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// writeToneWAV writes secs of a 440 Hz stereo tone, 16-bit 44.1 kHz.
func writeToneWAV(t *testing.T, path string, secs float64) {
	t.Helper()
	const rate = 44100
	n := int(secs * rate)
	data := make([]byte, 44+n*4)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(36+n*4))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 2)
	binary.LittleEndian.PutUint32(data[24:], rate)
	binary.LittleEndian.PutUint32(data[28:], rate*4)
	binary.LittleEndian.PutUint16(data[32:], 4)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(n*4))
	for i := range n {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate))
		binary.LittleEndian.PutUint16(data[44+i*4:], uint16(v))
		binary.LittleEndian.PutUint16(data[46+i*4:], uint16(v))
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// musicServer serves dir as Douyin's CDN serves music: by Range, and only
// with the page's Referer; an extensionless name goes as audio/mp4.
func musicServer(t *testing.T, dir string) *httptest.Server {
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.douyin.com/" {
			http.Error(w, "no referer", http.StatusForbidden)
			return
		}
		if filepath.Ext(r.URL.Path) == "" {
			w.Header().Set("Content-Type", "audio/mp4")
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

var musicOpts = StreamOptions{Headers: map[string]string{"Referer": "https://www.douyin.com/"}}

// watchLoop plays m for d and reports the furthest position seen and
// whether it went back to the loop's start at least once.
func watchLoop(m *Music, d time.Duration) (furthest time.Duration, wrapped bool) {
	var last time.Duration
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		at := m.Position()
		if at+150*time.Millisecond < last {
			wrapped = true
		}
		last, furthest = at, max(furthest, at)
	}
	return furthest, wrapped
}

// Music with no picture opens without waiting for a picture size, plays,
// loops over its part, and closes.
func TestMusicOpenLoopClose(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	dir := t.TempDir()
	writeToneWAV(t, filepath.Join(dir, "tone.wav"), 2)
	srv := musicServer(t, dir)

	start := time.Now()
	m, err := OpenMusic(t.Context(), srv.URL+"/tone.wav", musicOpts, 300*time.Millisecond, 900*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("opened in %v: it waited for a picture", took)
	}
	if m.Playing() {
		t.Fatal("playing before Play")
	}
	m.SetMuted(true)
	m.Play()
	if !m.Playing() {
		t.Fatal("not playing after Play")
	}
	furthest, wrapped := watchLoop(m, 2500*time.Millisecond)
	if !wrapped || furthest > 1100*time.Millisecond {
		t.Fatalf("loop over 0.3–0.9 s: furthest %v, went back %v", furthest, wrapped)
	}
	m.Pause()
	at := m.Position()
	time.Sleep(300 * time.Millisecond)
	if m.Playing() || m.Position()-at > 50*time.Millisecond {
		t.Fatalf("paused, it went from %v to %v", at, m.Position())
	}
	if err := m.Err(); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m.Close() // twice is once
	if m.Playing() {
		t.Fatal("playing after Close")
	}
}

// An extensionless AAC (audio/mp4), as half of Douyin's music is, plays to
// its end and loops from the start.
func TestMusicExtensionlessM4ALoops(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	if _, err := exec.LookPath("afconvert"); err != nil {
		t.Skip("afconvert not found")
	}
	dir := t.TempDir()
	wav := filepath.Join(dir, "tone.wav")
	writeToneWAV(t, wav, 1)
	if out, err := exec.Command("afconvert", "-f", "m4af", "-d", "aac", wav, filepath.Join(dir, "music")).CombinedOutput(); err != nil {
		t.Fatalf("afconvert: %v\n%s", err, out)
	}
	srv := musicServer(t, dir)
	m, err := OpenMusic(t.Context(), srv.URL+"/music", musicOpts, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if d := m.Duration(); d < 900*time.Millisecond || d > 1200*time.Millisecond {
		t.Fatalf("duration %v, want about 1 s", d)
	}
	m.SetMuted(true)
	m.Play()
	if _, wrapped := watchLoop(m, 2500*time.Millisecond); !wrapped {
		t.Fatal("it did not loop at its end")
	}
}

// Without the Referer the CDN refuses it: OpenMusic says so rather than
// waiting the whole of its bound.
func TestMusicRefusedFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeToneWAV(t, filepath.Join(dir, "tone.wav"), 1)
	srv := musicServer(t, dir)
	start := time.Now()
	if m, err := OpenMusic(t.Context(), srv.URL+"/tone.wav", StreamOptions{}, 0, 0); err == nil {
		m.Close()
		t.Fatal("opened music the server refused")
	}
	if took := time.Since(start); took >= musicReadyWait {
		t.Fatalf("failed after %v", took)
	}
}
