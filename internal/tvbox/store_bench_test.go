package tvbox

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkActiveSubtitle2000(b *testing.B) {
	cues := make([]SubtitleCue, 2000)
	for i := range cues {
		start := time.Duration(i) * time.Second
		cues[i] = SubtitleCue{Start: start, End: start + time.Second, Text: "subtitle"}
	}
	index := IndexSubtitles(cues)
	b.ReportAllocs()
	for b.Loop() {
		if got := index.Active(1999 * time.Second); got != "subtitle" {
			b.Fatal(got)
		}
	}
}

func BenchmarkSaveHistory(b *testing.B) {
	dir := b.TempDir()
	s := NewStore(dir)
	entry := HistoryEntry{SiteKey: "site", Title: "Playback checkpoint", UpdatedAt: time.Unix(1700000000, 0)}
	for i := range maxHistory {
		entry.VodID = fmt.Sprint(i)
		if err := s.SaveHistory(entry); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		entry.Position += time.Second
		if err := s.SaveHistory(entry); err != nil {
			b.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		b.Fatal(err)
	}
	got := NewStore(dir).History()
	if len(got) != maxHistory || got[0] != entry {
		b.Fatal("wrong saved history")
	}
}
