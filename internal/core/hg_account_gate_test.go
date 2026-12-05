package core

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"douyin/internal/hgopenapi"
)

// lockedAccountHGOpenAPI answers like the OpenAPI's account runtime: a call
// that finds another one running gets 429 at once.
type lockedAccountHGOpenAPI struct {
	fakeHGOpenAPI
	running atomic.Bool
	mu      sync.Mutex
	order   []string
}

func (f *lockedAccountHGOpenAPI) hold(name string) error {
	if !f.running.CompareAndSwap(false, true) {
		return &hgopenapi.APIError{Status: http.StatusTooManyRequests}
	}
	defer f.running.Store(false)
	f.mu.Lock()
	f.order = append(f.order, name)
	f.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	return nil
}

func (f *lockedAccountHGOpenAPI) AccountFavoriteState(context.Context, string) (bool, error) {
	return true, f.hold("tv")
}

func (f *lockedAccountHGOpenAPI) Recommendations(_ context.Context, offset int, _ string, _ []string, _ bool) (hgopenapi.RecommendationPage, error) {
	return hgopenapi.RecommendationPage{Items: []hgopenapi.Series{f.series()}, NextOffset: offset + 6, SessionID: "s", HasMore: true}, f.hold("ahead")
}

// Concurrent account calls queue instead of failing busy, and a TV's call
// goes before the pages fetched ahead.
func TestAccountGateQueuesCallsAndPutsTheTVFirst(t *testing.T) {
	fake := &lockedAccountHGOpenAPI{}
	g := gateAccount(fake)
	var wg sync.WaitGroup
	bg := hgBackground(context.Background())
	for range 3 {
		wg.Go(func() {
			if _, err := g.Recommendations(bg, 0, "", nil, true); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(10 * time.Millisecond) // one fetch ahead holds the account
	for range 3 {
		wg.Go(func() {
			if _, err := g.AccountFavoriteState(context.Background(), "700001"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	want := []string{"ahead", "tv", "tv", "tv", "ahead", "ahead"}
	if len(fake.order) != len(want) {
		t.Fatalf("calls %v, want %v", fake.order, want)
	}
	for i := range want {
		if fake.order[i] != want[i] {
			t.Fatalf("calls %v, want %v", fake.order, want)
		}
	}
}
