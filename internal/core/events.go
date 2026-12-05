package core

import (
	"context"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// events is WS /api/v1/events: every connected TV screen gets every event.
// A subscriber that falls 64 events behind loses the oldest.
type events struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
}

// Emit sends an event of typ to every subscriber.
func (ev *events) Emit(typ string, payload any) {
	e := Event{Type: typ, Payload: payload}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	for ch := range ev.subs {
		select {
		case ch <- e:
		default:
			select { // full: drop the oldest for the newest
			case <-ch:
			default:
			}
			select {
			case ch <- e:
			default:
			}
		}
	}
}

func (ev *events) subscribe() (chan Event, func()) {
	ch := make(chan Event, 64)
	ev.mu.Lock()
	if ev.subs == nil {
		ev.subs = map[chan Event]struct{}{}
	}
	ev.subs[ch] = struct{}{}
	ev.mu.Unlock()
	return ch, func() {
		ev.mu.Lock()
		delete(ev.subs, ch)
		ev.mu.Unlock()
	}
}

// serve writes events to c until it closes, with a ping every 25 s so a
// dead TV connection ends.
func (ev *events) serve(ctx context.Context, c *websocket.Conn) {
	ch, unsub := ev.subscribe()
	defer unsub()
	ctx = c.CloseRead(ctx)
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			c.Close(websocket.StatusNormalClosure, "")
			return
		case e := <-ch:
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := wsjson.Write(wctx, c, e)
			cancel()
			if err != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// Event types (contract §6).
const (
	EvRemoteSearch      = "remote.search"
	EvRemoteOpen        = "remote.open"
	EvRemoteSourceAdded = "remote.source_added"
	EvRemoteProxy       = "remote.proxy_updated"
	EvRemoteKey         = "remote.key"
	EvHandoff           = "companion.handoff"
	EvCompanionStatus   = "companion.status"
	EvAuthUpdated       = "auth.updated"
	EvToast             = "toast"
)
