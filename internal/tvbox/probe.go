package tvbox

import (
	"context"
	"sync"
	"time"
)

const (
	probeWorkers = 6
	probeTimeout = 5 * time.Second
)

// ProbeSites loads each supported site's home page concurrently (at most 6 at
// a time, 5s each), calling onDone as each finishes. The returned probes
// follow the order of sites; unsupported sites (type 3 while the T3 engine is
// not ready) are left out.
func (c *Client) ProbeSites(ctx context.Context, sites []Site, onDone func(SiteProbe)) []SiteProbe {
	var targets []Site
	spiders := c.companionReady()
	for _, s := range sites {
		if (s.Type.Supported() || s.Type == SiteSpider && spiders) && s.API != "" {
			targets = append(targets, s)
		}
	}
	out := make([]SiteProbe, len(targets))
	sem := make(chan struct{}, probeWorkers)
	var wg sync.WaitGroup
	var cbMu sync.Mutex
	for i, s := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := SiteProbe{SiteKey: s.Key, SiteName: s.Name}
			if s.Type == SiteSpider {
				// JVM startup is not the site's latency.
				_, _ = c.StartCompanion(ctx)
			}
			select {
			case sem <- struct{}{}:
				sctx, cancel := context.WithTimeout(ctx, probeTimeout)
				start := time.Now()
				res, err := c.Home(sctx, s)
				p.LatencyMs = int(time.Since(start).Milliseconds())
				cancel()
				<-sem
				if err != nil {
					p.Err = err.Error()
				} else {
					p.OK, p.CategoryCount = true, len(res.Categories)
				}
			case <-ctx.Done():
				p.Err = ctx.Err().Error()
			}
			out[i] = p
			if onDone != nil {
				cbMu.Lock()
				onDone(p)
				cbMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}
