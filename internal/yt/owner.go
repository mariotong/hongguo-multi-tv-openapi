package yt

import (
	"context"
	"strings"
	"sync"
	"time"
)

type owner struct {
	channelID string
	avatar    string
}

// FillOwners gives the videos of a signed-in feed their channel and avatar.
// The TV client those feeds come from sends neither, only the author's name,
// so each owner is asked of the video's TV watch-next (150 KB in 0.7 s; a
// page of nine takes 1.3 to 1.7 s, more than the page itself, measured
// 2026-11-30, which is why it runs after the page shows), and kept by name:
// the next page, or the next video of the same channel, has it straight
// away. A video whose owner does not come in time keeps its letter.
func (c *Client) FillOwners(ctx context.Context, items []Video) {
	if !c.hasOAuth() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range items {
		v := &items[i]
		if v.AuthorAvatar != "" || v.Author == "" {
			continue
		}
		c.mu.RLock()
		o, ok := c.owners[v.Author]
		c.mu.RUnlock()
		if ok {
			v.setOwner(o)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			doc, err := c.postTVInnerTube(ctx, "next", map[string]any{"videoId": v.ID})
			if err != nil {
				return
			}
			o := tvOwner(doc)
			if o.avatar == "" {
				return
			}
			v.setOwner(o)
			c.mu.Lock()
			c.owners[v.Author] = o
			c.mu.Unlock()
		}()
	}
	wg.Wait()
}

func (v *Video) setOwner(o owner) {
	v.AuthorAvatar = o.avatar
	if v.ChannelID == "" {
		v.ChannelID = o.channelID
	}
}

// tvOwner reads the channel of a TV watch-next response.
func tvOwner(doc map[string]any) owner {
	for _, sec := range asSlice(getPath(doc, "contents", "singleColumnWatchNextResults", "results", "results", "contents")) {
		for _, it := range asSlice(getPath(sec, "itemSectionRenderer", "contents")) {
			own := asMap(getPath(it, "videoMetadataRenderer", "owner", "videoOwnerRenderer"))
			if own == nil {
				continue
			}
			o := owner{avatar: bestThumbnail(own["thumbnail"])}
			if id := asString(getPath(own, "navigationEndpoint", "browseEndpoint", "browseId")); strings.HasPrefix(id, "UC") {
				o.channelID = id
			}
			return o
		}
	}
	return owner{}
}
