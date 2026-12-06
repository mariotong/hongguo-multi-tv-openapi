package core

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"douyin/internal/hgopenapi"
)

// The Hongguo OpenAPI runs every call on the shared account (/v1/account/*,
// a series' favorite state, episode comments) under one lock, and answers a
// call that finds it taken with 429 account_runtime_busy at once. Such a call
// holds it 1.5-2.5 s (measured 2026-12-05). hgAccountGate queues this
// server's account calls instead of letting them collide, lets a TV's
// request go before work fetched ahead (hgBackground), and waits out the
// lock when another client of the OpenAPI holds it.
type hgAccountGate struct {
	hgOpenAPIService
	tok chan struct{}
	// fg counts the TV requests waiting for or making an account call.
	fg atomic.Int32
}

func gateAccount(s hgOpenAPIService) hgOpenAPIService {
	return &hgAccountGate{hgOpenAPIService: s, tok: make(chan struct{}, 1)}
}

type hgBackgroundKey struct{}

// hgBackground marks ctx as work no TV is waiting for.
func hgBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, hgBackgroundKey{}, true)
}

// hgAccountBusyRetry is how long a busy account is waited out.
const (
	hgAccountBusyRetry = 400 * time.Millisecond
	hgAccountBusyTries = 8
)

func gated[T any](g *hgAccountGate, ctx context.Context, call func() (T, error)) (T, error) {
	var zero T
	if ctx.Value(hgBackgroundKey{}) == nil {
		g.fg.Add(1)
		defer g.fg.Add(-1)
		select {
		case g.tok <- struct{}{}:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	} else if err := g.acquireBackground(ctx); err != nil {
		return zero, err
	}
	defer func() { <-g.tok }()
	for try := 1; ; try++ {
		v, err := call()
		var apiErr *hgopenapi.APIError
		if try == hgAccountBusyTries || !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests {
			return v, err
		}
		select {
		case <-time.After(hgAccountBusyRetry):
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
}

// acquireBackground takes the gate when no TV request wants it.
func (g *hgAccountGate) acquireBackground(ctx context.Context) error {
	for {
		if g.fg.Load() == 0 {
			select {
			case g.tok <- struct{}{}:
				if g.fg.Load() == 0 {
					return nil
				}
				<-g.tok
			default:
			}
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *hgAccountGate) Recommendations(ctx context.Context, offset int, sessionID string, shownIDs []string, personalized bool) (hgopenapi.RecommendationPage, error) {
	if !personalized {
		return g.hgOpenAPIService.Recommendations(ctx, offset, sessionID, shownIDs, false)
	}
	return gated(g, ctx, func() (hgopenapi.RecommendationPage, error) {
		return g.hgOpenAPIService.Recommendations(ctx, offset, sessionID, shownIDs, true)
	})
}

func (g *hgAccountGate) EpisodeComments(ctx context.Context, seriesID, videoID, cursor string, count int) (hgopenapi.EpisodeCommentsPage, error) {
	return gated(g, ctx, func() (hgopenapi.EpisodeCommentsPage, error) {
		return g.hgOpenAPIService.EpisodeComments(ctx, seriesID, videoID, cursor, count)
	})
}

func (g *hgAccountGate) Danmaku(ctx context.Context, seriesID, videoID string, durationMs, startMs int64) (hgopenapi.DanmakuWindow, error) {
	return gated(g, hgBackground(ctx), func() (hgopenapi.DanmakuWindow, error) {
		return g.hgOpenAPIService.Danmaku(ctx, seriesID, videoID, durationMs, startMs)
	})
}

func (g *hgAccountGate) AccountStatus(ctx context.Context) (hgopenapi.AccountStatus, error) {
	return gated(g, ctx, func() (hgopenapi.AccountStatus, error) {
		return g.hgOpenAPIService.AccountStatus(ctx)
	})
}

func (g *hgAccountGate) AccountFavoriteIDs(ctx context.Context) ([]string, error) {
	return gated(g, ctx, func() ([]string, error) {
		return g.hgOpenAPIService.AccountFavoriteIDs(ctx)
	})
}

func (g *hgAccountGate) AccountFavoriteState(ctx context.Context, seriesID string) (bool, error) {
	return gated(g, ctx, func() (bool, error) {
		return g.hgOpenAPIService.AccountFavoriteState(ctx, seriesID)
	})
}

func (g *hgAccountGate) SetAccountFavorite(ctx context.Context, seriesID string, favorited bool) (bool, error) {
	return gated(g, ctx, func() (bool, error) {
		return g.hgOpenAPIService.SetAccountFavorite(ctx, seriesID, favorited)
	})
}

func (g *hgAccountGate) AccountLikes(ctx context.Context, offset, count int) (hgopenapi.AccountLikesPage, error) {
	return gated(g, ctx, func() (hgopenapi.AccountLikesPage, error) {
		return g.hgOpenAPIService.AccountLikes(ctx, offset, count)
	})
}

func (g *hgAccountGate) AccountHistory(ctx context.Context, offset, limit int) (hgopenapi.AccountHistoryPage, error) {
	return gated(g, ctx, func() (hgopenapi.AccountHistoryPage, error) {
		return g.hgOpenAPIService.AccountHistory(ctx, offset, limit)
	})
}
