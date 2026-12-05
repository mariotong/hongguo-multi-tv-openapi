package hub

import (
	"strconv"
	"testing"
	"time"
)

func BenchmarkLog(b *testing.B) {
	items := make([]Item, maxWatched*2)
	for i := range items {
		items[i] = Item{Source: Douyin, ID: strconv.Itoa(i), WatchedAt: at(0).Add(time.Duration(i) * time.Second)}
	}
	b.Run("Sync2000", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l, _ := OpenLog("")
			b.StopTimer()
			for _, it := range items[:maxWatched] {
				l.Record(it)
			}
			b.StartTimer()
			l.RecordBatch(items[maxWatched:])
			b.StopTimer()
			got := l.Recent(0)
			if len(got) != maxWatched || got[0].ID != items[len(items)-1].ID || got[len(got)-1].ID != items[maxWatched].ID {
				b.Fatal("wrong synced timeline")
			}
			b.StartTimer()
		}
	})
	l, _ := OpenLog("")
	for _, it := range items[:maxWatched] {
		l.Record(it)
	}
	b.Run("Resume2000", func(b *testing.B) {
		want := items[1]
		b.ReportAllocs()
		for b.Loop() {
			if got, ok := l.Get(want.Source, want.ID); !ok || got != want {
				b.Fatal("wrong resume item")
			}
		}
	})
	for i := range maxSearches {
		l.RecordSearch(strconv.Itoa(i), Douyin)
	}
	b.Run("Searches60Limit12", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := l.Searches(12); len(got) != 12 || got[0].Text != "59" {
				b.Fatal("wrong recent searches")
			}
		}
	})
}
