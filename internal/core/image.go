package core

import (
	"container/list"
	"context"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"douyin/internal/netproxy"
)

// imageReferer is the Referer each site's image CDN wants.
var imageReferer = map[Mode]string{
	ModeBili:   "https://www.bilibili.com/",
	ModeDouyin: "https://www.douyin.com/",
	ModeTikTok: "https://www.tiktok.com/",
}

const maxImageBytes = 12 << 20

var imageProxy netproxy.Resolver

// imageClient fetches covers the modes leave to the plain fetch, through
// the TV's overseas proxy for YouTube and TikTok.
var imageClient = &http.Client{Timeout: 20 * time.Second, Transport: netproxy.NewTransport(imageProxy.Proxy)}

// image is GET /api/v1/image: the mode fetches a cover it guards, else a
// plain GET with its site's Referer. Bytes pass through as they are (HEIC
// too: the TV decodes it); the TV's image loader caches them on disk, and
// covers keeps them here for the other TVs and the TV's next start.
func (c *Core) image(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	raw := q.Get("url")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		writeError(w, errBadRequest("图片地址无效"))
		return
	}
	m, _ := parseMode(q.Get("source"))
	img, err := covers.get(string(m)+" "+raw, func() (cachedImage, error) {
		// Shared by every request waiting on this cover, so not cancelled
		// with the first one.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
		defer cancel()
		return c.fetchImage(ctx, m, raw)
	})
	if err != nil {
		writeError(w, asError(err))
		return
	}
	writeImage(w, img.ct, img.data)
}

func (c *Core) fetchImage(ctx context.Context, m Mode, raw string) (cachedImage, error) {
	if m != "" {
		if a, err := c.mode(m); err == nil {
			data, ct, ok, err := a.Image(ctx, raw)
			if err != nil {
				return cachedImage{}, err
			}
			if ok {
				return cachedImage{ct: ct, data: data}, nil
			}
		}
	}
	_ = imageProxy.Set(c.env.settings.Get().ProxyURL)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 12) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if ref := imageReferer[m]; ref != "" {
		req.Header.Set("Referer", ref)
	}
	resp, err := imageClient.Do(req)
	if err != nil {
		return cachedImage{}, ErrUpstream(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cachedImage{}, &Error{Status: http.StatusBadGateway, Code: "upstream", Message: "图片加载失败：" + resp.Status, Action: ActionRetry}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes))
	if err != nil {
		return cachedImage{}, ErrUpstream(err)
	}
	return cachedImage{ct: resp.Header.Get("Content-Type"), data: data}, nil
}

type cachedImage struct {
	ct   string
	data []byte
}

// covers holds the covers fetched lately, up to coverCacheBytes. Every TV
// asks for the same rails' covers, each miss a CDN (often overseas) fetch.
var covers = newImageCache(coverCacheBytes)

const (
	coverCacheBytes = 24 << 20 // the OCI server has under 1 GB of memory
	coverTTL        = 12 * time.Hour
)

// imageCache is an LRU of images by size, where concurrent misses on one
// key share a single fetch.
type imageCache struct {
	mu     sync.Mutex
	max    int
	size   int
	lru    *list.List // of *imageEntry, newest first
	m      map[string]*list.Element
	flight map[string]*imageCall
}

type imageEntry struct {
	key string
	img cachedImage
	at  time.Time
}

type imageCall struct {
	done chan struct{}
	img  cachedImage
	err  error
}

func newImageCache(max int) *imageCache {
	return &imageCache{max: max, lru: list.New(), m: map[string]*list.Element{}, flight: map[string]*imageCall{}}
}

func (c *imageCache) get(key string, fetch func() (cachedImage, error)) (cachedImage, error) {
	c.mu.Lock()
	if el, ok := c.m[key]; ok {
		e := el.Value.(*imageEntry)
		if time.Since(e.at) < coverTTL {
			c.lru.MoveToFront(el)
			c.mu.Unlock()
			return e.img, nil
		}
		c.remove(el)
	}
	if call, ok := c.flight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.img, call.err
	}
	call := &imageCall{done: make(chan struct{})}
	c.flight[key] = call
	c.mu.Unlock()

	call.img, call.err = fetch()

	c.mu.Lock()
	delete(c.flight, key)
	// One image may take at most an eighth of the budget.
	if call.err == nil && len(call.img.data) > 0 && len(call.img.data) <= c.max/8 {
		c.m[key] = c.lru.PushFront(&imageEntry{key: key, img: call.img, at: time.Now()})
		c.size += len(call.img.data)
		for c.size > c.max {
			c.remove(c.lru.Back())
		}
	}
	c.mu.Unlock()
	close(call.done)
	return call.img, call.err
}

func (c *imageCache) remove(el *list.Element) {
	e := c.lru.Remove(el).(*imageEntry)
	delete(c.m, e.key)
	c.size -= len(e.img.data)
}

func writeImage(w http.ResponseWriter, ct string, data []byte) {
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = w.Write(data)
}
