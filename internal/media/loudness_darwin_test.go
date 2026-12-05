package media

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"
)

// The tests play at volume 0.0001, unmuted: the tap only runs on audio
// AVPlayer renders, and the speakers stay silent.
const testVolume = 0.0001

func raceEnabled() bool {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "-race" {
				return s.Value == "true"
			}
		}
	}
	return false
}

// toneLUFS is the loudness of a 997 Hz tone of peak amp in both channels.
func toneLUFS(amp float64) float64 { return 20 * math.Log10(amp) }

// makeTone writes a 12 s video with a stereo 997 Hz tone of peak amp, as an
// MP4 at dir/name.mp4 or, with hls, an MPEG-TS playlist at dir/name/index.m3u8.
func makeTone(t *testing.T, dir, name string, amp float64, hls bool) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	tone := fmt.Sprintf("%g*sin(2*PI*997*t)", amp)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=64x64:rate=15",
		"-f", "lavfi", "-i", "aevalsrc=" + tone + "|" + tone + ":s=48000",
		"-t", "12", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "15",
		"-c:a", "aac", "-b:a", "128k"}
	if hls {
		out := filepath.Join(dir, name)
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod",
			"-hls_segment_filename", filepath.Join(out, "seg%03d.ts"), filepath.Join(out, "index.m3u8"))
	} else {
		args = append(args, "-movflags", "+faststart", filepath.Join(dir, name+".mp4"))
	}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
}

func openLevelled(t *testing.T, url string) *Live {
	t.Helper()
	l, err := OpenNativeWithOptions(t.Context(), url, StreamOptions{LoudnessNorm: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	l.SetVolume(testVolume)
	l.SetMuted(false)
	l.Play()
	return l
}

// playerGainDB is how far the player's volume is from the user's, in dB.
func playerGainDB(l *Live) float64 {
	defer autorelease()()
	l.mu.Lock()
	defer l.mu.Unlock()
	return 20 * math.Log10(float64(objc.Send[float32](l.player, sel("volume")))/testVolume)
}

func tapOf(l *Live) *tapState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tap
}

// tapGain reads the gain the tap's processor reached: it stops the
// levelling, then waits for two process calls, the second of which starts
// after the store and so leaves the processor alone.
func tapGain(t *testing.T, st *tapState) float64 {
	st.enabled.Store(false)
	c := st.callbacks.Load()
	for end := time.Now().Add(2 * time.Second); st.callbacks.Load() < c+2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the tap stopped processing")
		}
	}
	return st.proc.CurrentGain()
}

// A progressive MP4's tap levels a loud and a quiet tone to the target,
// while the player keeps the user's volume.
func TestLoudnessTapLevelsMP4(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	dir := t.TempDir()
	makeTone(t, dir, "loud", 0.5, false)
	makeTone(t, dir, "quiet", 0.0631, false)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	streams := map[string]float64{"loud": toneLUFS(0.5), "quiet": toneLUFS(0.0631)}
	lives := map[string]*Live{}
	for name := range streams {
		l := openLevelled(t, srv.URL+"/"+name+".mp4")
		defer l.Close()
		lives[name] = l
	}
	start := time.Now()
	for time.Since(start) < 7*time.Second { // the app's frame loop
		for _, l := range lives {
			if _, err := l.Frame(); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(33 * time.Millisecond)
	}
	var durs []int64
	for name, in := range streams {
		l := lives[name]
		st := tapOf(l)
		if st == nil || !st.active.Load() {
			t.Fatalf("%s: the tap never had audio (tap %v)", name, st != nil)
		}
		if g := playerGainDB(l); math.Abs(g) > 0.01 {
			t.Errorf("%s: the player's volume is %.2f dB off the user's with the tap levelling", name, g)
		}
		for i := range st.durations {
			if d := st.durations[i].Load(); d > 0 {
				durs = append(durs, d)
			}
		}
		g := 20 * math.Log10(tapGain(t, st))
		out := in + g
		t.Logf("%s: %.1f LUFS in, tap gain %+.2f dB, %.1f LUFS out, %d process calls", name, in, g, out, st.callbacks.Load())
		if math.Abs(out-LoudnessTargetLUFS) > 2.5 {
			t.Errorf("%s: %.1f LUFS out, want %.1f ± 2.5", name, out, LoudnessTargetLUFS)
		}
	}
	slices.Sort(durs)
	if len(durs) > 0 {
		p50, p99 := durs[len(durs)/2], durs[len(durs)*99/100]
		t.Logf("process: %d calls sampled, p50 %v, p99 %v, max %v", len(durs), time.Duration(p50), time.Duration(p99), time.Duration(durs[len(durs)-1]))
		// The race detector slows the per-sample loop some 50 times: its
		// timing is not the audio thread's.
		if p99 > int64(1500*time.Microsecond) && !raceEnabled() {
			t.Errorf("process p99 %v, want under 1.5 ms", time.Duration(p99))
		}
	}
}

// Opening, toggling and closing levelled players leaves no tap behind.
func TestLoudnessTapCyclesLeakNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	dir := t.TempDir()
	makeTone(t, dir, "tone", 0.25, false)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	before := tapsAlive()
	attached := 0
	for range 20 {
		l := openLevelled(t, srv.URL+"/tone.mp4")
		for end := time.Now().Add(3 * time.Second); tapOf(l) == nil && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := l.Frame(); err != nil {
				t.Fatal(err)
			}
		}
		if tapOf(l) != nil {
			attached++
		}
		l.SetLoudnessNorm(false)
		l.SetLoudnessNorm(true)
		l.Close()
	}
	end := time.Now().Add(5 * time.Second)
	for tapsAlive() > before && time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("20 cycles, %d taps attached, %d alive after close (%d before)", attached, tapsAlive(), before)
	if attached < 20 {
		t.Errorf("%d of 20 players attached a tap", attached)
	}
	if n := tapsAlive(); n != before {
		t.Errorf("%d taps alive after closing every player, want %d", n, before)
	}
}

// On HLS, where AVPlayer runs no tap, the proxy's segments set the player's
// volume: a loud and a quiet tone end up far apart, soon after they start.
func TestLoudnessHLSProbeLevelsVolume(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	dir := t.TempDir()
	makeTone(t, dir, "loud", 0.5, true)
	makeTone(t, dir, "quiet", 0.0631, true)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	loud := openLevelled(t, srv.URL+"/loud/index.m3u8")
	defer loud.Close()
	quiet := openLevelled(t, srv.URL+"/quiet/index.m3u8")
	defer quiet.Close()
	start := time.Now()
	headroom := -LoudnessScalarHeadroomDB
	var gl, gq float64
	for time.Since(start) < 3*time.Second {
		for _, l := range []*Live{loud, quiet} {
			if _, err := l.Frame(); err != nil {
				t.Fatal(err)
			}
		}
		gl, gq = playerGainDB(loud), playerGainDB(quiet)
		if math.Abs(gl-headroom) > 0.1 && math.Abs(gq-headroom) > 0.1 && gq-gl >= 8 {
			break
		}
		time.Sleep(33 * time.Millisecond)
	}
	t.Logf("after %v: loud at %+.1f dB, quiet at %+.1f dB, %.1f dB apart", time.Since(start).Round(time.Millisecond), gl, gq, gq-gl)
	if tapOf(loud) != nil || tapOf(quiet) != nil {
		t.Error("a tap was attached to HLS")
	}
	if math.Abs(gl-headroom) <= 0.1 || math.Abs(gq-headroom) <= 0.1 {
		t.Fatal("a stream was never measured within 3 s")
	}
	if gq-gl < 8 {
		t.Errorf("%.1f dB apart, want at least 8", gq-gl)
	}
}

// segmentLoudness measures the AAC in the head of a TS segment as
// BS.1770 measures the tone.
func TestSegmentLoudnessMeasuresTS(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	dir := t.TempDir()
	for _, amp := range []float64{0.5, 0.0631} {
		name := fmt.Sprintf("a%g", amp)
		makeTone(t, dir, name, amp, true)
		data, err := os.ReadFile(filepath.Join(dir, name, "seg001.ts"))
		if err != nil {
			t.Fatal(err)
		}
		head := data[:min(len(data), segmentAudioMax)]
		start := time.Now()
		lufs, ok := segmentLoudness(head, "ts")
		took := time.Since(start)
		t.Logf("peak %g: %.2f LUFS from %d KiB in %v (want %.2f)", amp, lufs, len(head)>>10, took, toneLUFS(amp))
		if !ok || math.Abs(lufs-toneLUFS(amp)) > 1 {
			t.Errorf("peak %g: %.2f LUFS (ok %v), want %.2f ± 1", amp, lufs, ok, toneLUFS(amp))
		}
	}
	if _, ok := segmentLoudness([]byte(strings.Repeat("x", 4096)), "ts"); ok {
		t.Error("measured loudness in data that is not TS")
	}
}

// What sampling segments for loudness costs the proxy's throughput.
func TestSegmentAudioProxyThroughput(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	seg := make([]byte, 2<<20)
	for i := 0; i+tsPacketSize <= len(seg); i += tsPacketSize {
		seg[i] = 0x47
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(seg)
	}))
	defer up.Close()
	segURL := up.URL + "/a.ts"
	measure := func(tap func([]byte, string)) (float64, int) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pu, rel, err := localProxy.registerOptions(ctx, segURL, StreamOptions{onSegmentAudio: tap}, true)
		if err != nil {
			t.Fatal(err)
		}
		defer rel()
		base := pu[:strings.LastIndex(pu, "/")]
		tok := base[strings.LastIndex(base, "/")+1:]
		localProxy.mu.RLock()
		sig := localProxy.routes[tok].signTarget(segURL)
		localProxy.mu.RUnlock()
		u := base + "/seg.ts?u=" + base64.RawURLEncoding.EncodeToString([]byte(segURL)) + "&s=" + sig
		const n = 150
		start := time.Now()
		for range n {
			resp, err := http.Get(u)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := io.Copy(io.Discard, resp.Body); got != int64(len(seg)) {
				t.Fatalf("got %d bytes", got)
			}
			resp.Body.Close()
		}
		return float64(n*len(seg)) / (1 << 20) / time.Since(start).Seconds(), n
	}
	sampled := make(chan int, 64)
	without, _ := measure(nil)
	with, n := measure(func(b []byte, _ string) { sampled <- len(b) })
	without2, _ := measure(nil)
	t.Logf("%d × 2 MiB segments: %.0f MiB/s without, %.0f MiB/s with sampling (%.0f MiB/s without, again); %d segments sampled",
		n, without, with, without2, len(sampled))
}

// Dolby (E-)AC-3 and surround audio play without a tap, which would decode
// them to PCM ahead of the spatial renderer: the player's volume levels them,
// while a stereo AAC track still gets its tap.
func TestLoudnessSkipsTapOnDolbyAndSurround(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	streams := []struct {
		name  string
		audio []string
		tap   bool
	}{
		{"eac3", []string{"-c:a", "eac3", "-ac", "2", "-b:a", "192k"}, false},
		{"surround", []string{"-c:a", "aac", "-ac", "6", "-b:a", "384k"}, false},
		{"stereo", []string{"-c:a", "aac", "-ac", "2", "-b:a", "128k"}, true},
	}
	for _, s := range streams {
		args := append([]string{"-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc=size=64x64:rate=15",
			"-f", "lavfi", "-i", "sine=f=997:r=48000",
			"-t", "6", "-c:v", "libx264", "-pix_fmt", "yuv420p"}, s.audio...)
		args = append(args, "-movflags", "+faststart", filepath.Join(dir, s.name+".mp4"))
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %s: %v\n%s", s.name, err, out)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	for _, s := range streams {
		l := openLevelled(t, srv.URL+"/"+s.name+".mp4")
		decided := func() bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			return l.tapDone
		}
		for end := time.Now().Add(5 * time.Second); !decided(); time.Sleep(20 * time.Millisecond) {
			if _, err := l.Frame(); err != nil {
				t.Fatal(err)
			}
			if time.Now().After(end) {
				t.Fatalf("%s: never ready to level", s.name)
			}
		}
		g := playerGainDB(l)
		t.Logf("%s: tap %v, player %+.1f dB from the user's volume", s.name, tapOf(l) != nil, g)
		if (tapOf(l) != nil) != s.tap {
			t.Errorf("%s: tap attached %v, want %v", s.name, tapOf(l) != nil, s.tap)
		}
		if !s.tap && math.Abs(g+LoudnessScalarHeadroomDB) > 0.1 {
			t.Errorf("%s: the player's volume is %+.1f dB from the user's, want the leveller's %+.1f", s.name, g, -LoudnessScalarHeadroomDB)
		}
		l.Close()
	}
}
