package media_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"douyin/internal/dy"
	"douyin/internal/media"
	"github.com/egoist/mygo/ui"
)

// Opt-in: reads a public recommendation, compares full download with AVPlayer
// time to first picture, and leaves a reusable fixture in DY_PERF_DIR.
func TestCDNStart(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("DY_PERF_DIR")
	if dir == "" {
		t.Skip("DY_PERF_DIR not set")
	}
	c, err := dy.New()
	if err != nil {
		t.Fatal(err)
	}
	vs, err := c.Picks(0)()
	if err != nil {
		t.Fatal(err)
	}
	var v dy.Video
	for _, candidate := range vs {
		if candidate.Live == nil && candidate.PlayURL != "" {
			v = candidate
			break
		}
	}
	if v.PlayURL == "" {
		t.Fatal("no video")
	}
	start := time.Now()
	l, err := media.OpenVideo(t.Context(), v.PlayURL, map[string]string{"Referer": "https://www.douyin.com/", "User-Agent": "Mozilla/5.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	vp, err := ui.NewVideoPlayer(l)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Since(start)
	w, h := vp.Size()
	l.Close()
	vp.Close()
	start = time.Now()
	dst := filepath.Join(dir, "cdn.mp4")
	if err := c.Download(v.PlayURL, dst, nil); err != nil {
		t.Fatal(err)
	}
	full := time.Since(start)
	stat, _ := os.Stat(dst)
	t.Logf("%dx%d, duration=%v, bytes=%d, streamed first frame=%v, full download=%v", w, h, v.Duration, stat.Size(), first.Round(time.Millisecond), full.Round(time.Millisecond))
}
