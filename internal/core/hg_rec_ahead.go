package core

import (
	"context"
	"sync"
	"time"
)

// Hongguo's recommendation pages hold 6 series and take the upstream 2-4 s
// each (measured 2026-12-05, p90 9.7 s), and one page is one row of the TV's
// grid, so a fresh feed filled a row at a time. hgRecAhead fetches the pages
// before the TV asks: a fresh first page with the pages after it, kept for
// the next opening of the feed, and recAheadPages past every page served.

const (
	// recAheadPages is how many pages past the one served are fetched.
	recAheadPages = 2
	// recAheadTTL bounds how old a page may be served, so the TV opened hours
	// later still finds its first page ready. A session's cursor still
	// pages on an hour later (tried 2026-12-05); one that does not any more
	// is answered from a new session (recommendations).
	recAheadTTL = 3 * time.Hour
	// recAheadMax bounds the pages kept.
	recAheadMax = 48
)

type hgRecAhead struct {
	mu sync.Mutex
	// pages are fetched pages by recKey(personalized, cursor).
	pages map[string]*hgRecFetch
	// heads are first pages of new feed sessions no TV has been served, by
	// personalized.
	heads map[bool]*hgRecFetch
	// gen changes when the account does; fetches of an older one are dropped.
	gen int
}

type hgRecFetch struct {
	done chan struct{}
	page FeedPage
	err  error
	at   time.Time // when started
	// ahead is how many pages past this one to fetch once it is done.
	ahead int
}

func recKey(personalized bool, cursor string) string {
	if personalized {
		return "a:" + cursor
	}
	return "r:" + cursor
}

func (f *hgRecFetch) fresh() bool { return time.Since(f.at) < recAheadTTL }

// wait is f's page, or an error if ctx ends first or the fetch failed.
func (f *hgRecFetch) wait(ctx context.Context) (FeedPage, error) {
	select {
	case <-f.done:
		return f.page, f.err
	case <-ctx.Done():
		return FeedPage{}, ctx.Err()
	}
}

// recommendations is the feed page at cursor: one fetched ahead when there
// is one, else fetched now. Either way the pages after it start loading.
func (h *hongguoMode) recommendations(ctx context.Context, cursor string, personalized bool) (FeedPage, error) {
	r := &h.recAhead
	r.mu.Lock()
	var f *hgRecFetch
	if cursor == "" {
		if hd := r.heads[personalized]; hd != nil && hd.fresh() {
			f = hd
		}
		delete(r.heads, personalized)
	} else if p := r.pages[recKey(personalized, cursor)]; p != nil && p.fresh() {
		f = p
	}
	r.mu.Unlock()
	if f != nil {
		if page, err := f.wait(ctx); err == nil {
			if cursor == "" {
				h.warmRecHead(personalized)
			}
			h.readAhead(personalized, page.NextCursor, recAheadPages)
			return page, nil
		} else if ctx.Err() != nil {
			return FeedPage{}, err
		}
	}
	page, err := h.fetchRecommendations(ctx, cursor, personalized)
	if err != nil && cursor != "" && ctx.Err() == nil {
		// The session may have ended: go on in a new one, skipping what the
		// TV was shown.
		_, _, shown := decodeRecCursor(cursor)
		page, err = h.fetchRecommendations(ctx, encodeRecCursor(0, "", shown), personalized)
	}
	if err != nil {
		return FeedPage{}, err
	}
	if cursor == "" {
		h.warmRecHead(personalized)
	}
	h.readAhead(personalized, page.NextCursor, recAheadPages)
	return page, nil
}

// warmRecHead starts a first page, and the pages after it, for the next time
// a TV opens the feed, unless one is kept already.
func (h *hongguoMode) warmRecHead(personalized bool) {
	r := &h.recAhead
	r.mu.Lock()
	defer r.mu.Unlock()
	if hd := r.heads[personalized]; hd != nil && hd.fresh() {
		return
	}
	if r.heads == nil {
		r.heads = map[bool]*hgRecFetch{}
	}
	r.heads[personalized] = h.startRecFetchLocked(personalized, "", recAheadPages)
}

// readAhead fetches up to n pages from cursor on, reusing those fetched or
// on their way.
func (h *hongguoMode) readAhead(personalized bool, cursor string, n int) {
	if cursor == "" || n <= 0 {
		return
	}
	r := &h.recAhead
	r.mu.Lock()
	f := r.pages[recKey(personalized, cursor)]
	if f == nil || !f.fresh() {
		r.pages[recKey(personalized, cursor)] = h.startRecFetchLocked(personalized, cursor, n-1)
		r.mu.Unlock()
		return
	}
	select {
	case <-f.done:
		r.mu.Unlock()
		if f.err == nil {
			h.readAhead(personalized, f.page.NextCursor, n-1)
		}
	default:
		f.ahead = max(f.ahead, n-1)
		r.mu.Unlock()
	}
}

// startRecFetchLocked starts fetching the page at cursor; when it is done the
// ahead pages after it follow. r.mu is held.
func (h *hongguoMode) startRecFetchLocked(personalized bool, cursor string, ahead int) *hgRecFetch {
	r := &h.recAhead
	if r.pages == nil {
		r.pages = map[string]*hgRecFetch{}
	}
	r.pruneLocked()
	f := &hgRecFetch{done: make(chan struct{}), at: time.Now(), ahead: ahead}
	gen := r.gen
	go func() {
		// Fetched ahead: TV requests for the account go first.
		ctx, cancel := context.WithTimeout(hgBackground(context.Background()), 30*time.Second)
		f.page, f.err = h.fetchRecommendations(ctx, cursor, personalized)
		cancel()
		r.mu.Lock()
		close(f.done)
		stale := r.gen != gen
		if f.err != nil || stale {
			// A failed page is fetched again when asked for.
			if r.pages[recKey(personalized, cursor)] == f {
				delete(r.pages, recKey(personalized, cursor))
			}
			if r.heads[personalized] == f {
				delete(r.heads, personalized)
			}
		}
		ahead := f.ahead
		r.mu.Unlock()
		if f.err == nil && !stale {
			h.readAhead(personalized, f.page.NextCursor, ahead)
		}
	}()
	return f
}

// pruneLocked drops pages past their time, then the oldest while over
// recAheadMax. r.mu is held.
func (r *hgRecAhead) pruneLocked() {
	var oldest string
	for k, f := range r.pages {
		if !f.fresh() {
			delete(r.pages, k)
		} else if oldest == "" || f.at.Before(r.pages[oldest].at) {
			oldest = k
		}
	}
	if len(r.pages) >= recAheadMax && oldest != "" {
		delete(r.pages, oldest)
	}
}

// reset drops every page: they belong to the account being replaced.
func (r *hgRecAhead) reset() {
	r.mu.Lock()
	r.pages = nil
	r.heads = nil
	r.gen++
	r.mu.Unlock()
}
