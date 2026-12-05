package media

import (
	"image"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"
)

// A live stream gives pictures as they come, about as often as its frame
// rate says, with something on them; closed, it gives no more. Skipped
// unless DY_TEST_HLS names a stream on air.
func TestLive(t *testing.T) {
	t.Parallel()
	url := os.Getenv("DY_TEST_HLS")
	if url == "" {
		t.Skip("DY_TEST_HLS not set")
	}
	l, err := OpenLiveWithOptions(t.Context(), url, StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now() // it plays, silent, from the start
	var first time.Time
	bright := 0
	const n = 60
	for i := range n {
		f, err := l.Next()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = time.Now()
			t.Logf("first picture after %v: %v", first.Sub(start).Round(time.Millisecond), f.Image.Bounds())
		}
		if i == n/2 {
			for _, p := range f.Image.(*image.RGBA).Pix {
				bright += int(p)
			}
		}
	}
	per := time.Since(first) / (n - 1)
	t.Logf("%d pictures, one every %v", n, per.Round(time.Millisecond))
	if per < 10*time.Millisecond || per > 120*time.Millisecond || bright < 1000000 {
		t.Fatalf("one every %v, brightness %d", per, bright)
	}
	// Paused for longer than the 20 s it waits for a picture, it does not give up.
	l.Pause()
	got := make(chan error, 1)
	go func() { _, err := l.Next(); got <- err }()
	select {
	case err := <-got:
		t.Fatalf("paused, Next returned %v", err)
	case <-time.After(22 * time.Second):
	}
	l.Play()
	if err := <-got; err != nil {
		t.Fatalf("played again: %v", err)
	}
	l.Close()
	if _, err := l.Next(); err != io.EOF {
		t.Fatalf("after Close: %v", err)
	}
}

// A short video keeps the quick start a feed wants; a long or 4K one gets
// the longer buffer and lets AVPlayer wait to fill it rather than stall.
func TestLiveBuffersLongAndLargeVideos(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	for name, src := range map[string][]string{
		"long": {"testsrc=size=64x64:rate=1", "-t", "360"},
		"4k":   {"testsrc=size=3840x2160:rate=1", "-t", "2"},
	} {
		args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", src[0], src[1], src[2],
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-movflags", "+faststart", filepath.Join(dir, name+".mp4")}
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %s: %v\n%s", name, err, out)
		}
	}
	short, err := filepath.Abs("../../testdata/silent.mp4")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path   string
		waits  bool
		buffer float64
	}{
		{short, false, quickForwardBuffer},
		{filepath.Join(dir, "long.mp4"), true, longForwardBuffer},
		{filepath.Join(dir, "4k.mp4"), true, longForwardBuffer},
	} {
		l, err := OpenNative(t.Context(), "file://"+c.path, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := l.WaitReady(); err != nil {
			t.Fatal(err)
		}
		l.Play()
		if _, err := l.Frame(); err != nil {
			t.Fatal(err)
		}
		var waits bool
		var buffer float64
		func() {
			defer autorelease()()
			l.mu.Lock()
			defer l.mu.Unlock()
			waits = objc.Send[bool](l.player, sel("automaticallyWaitsToMinimizeStalling"))
			buffer = objc.Send[float64](l.item, sel("preferredForwardBufferDuration"))
		}()
		l.Close()
		if waits != c.waits || buffer != c.buffer {
			t.Errorf("%s: waits to minimize stalling %v, forward buffer %g s; want %v, %g s", filepath.Base(c.path), waits, buffer, c.waits, c.buffer)
		}
	}
}
