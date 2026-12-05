package core

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"douyin/internal/hgopenapi"
)

// BenchmarkHGRecordProgress is one progress report (every 5 s per playing TV)
// against a history of 300 series.
func BenchmarkHGRecordProgress(b *testing.B) {
	h := openHGLocalHistory(filepath.Join(b.TempDir(), "hist.json"))
	for i := range 300 {
		h.RecordProgress(hgopenapi.Series{ID: fmt.Sprint(7000000 + i), Title: "红果短剧标题", CoverURL: "https://p3-novel.byteimg.com/novel-pic/p2o0123456789abcdef~tplv-shrink:640:0.jpeg", EpisodeCount: 80}, "7400000000000000001", 3, 42, false)
	}
	s := hgopenapi.Series{ID: "7000001", Title: "红果短剧标题"}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		h.RecordProgress(s, "7400000000000000001", 3, i, false)
	}
	b.StopTimer()
	_ = h.Flush()
}

// Reports from several TVs at once, each written out, leave one valid file
// with all of them: writes neither interleave nor land a stale snapshot last.
func TestHGHistoryConcurrentReportsPersist(t *testing.T) {
	for range 10 {
		path := filepath.Join(t.TempDir(), "hist.json")
		h := openHGLocalHistory(path)
		for i := range 300 {
			h.RecordProgress(hgopenapi.Series{ID: fmt.Sprint(8000000 + i), Title: "红果短剧标题", CoverURL: "https://p3-novel.byteimg.com/novel-pic/p2o0123456789abcdef~tplv-shrink:640:0.jpeg"}, "9001", 1, i, false)
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				h.RecordProgress(hgopenapi.Series{ID: fmt.Sprint(7000000 + i)}, "9001", 1, i, false)
				_ = h.Flush()
			})
		}
		wg.Wait()
		if got := len(openHGLocalHistory(path).Recent()); got != 308 {
			t.Fatalf("reopened history has %d entries, want 308", got)
		}
	}
}
