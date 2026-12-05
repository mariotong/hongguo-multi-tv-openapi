package core

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// bridge is WS /api/v1/native/bridge: Android apps connect, and the core asks
// them for what only Android has (its WebView), each request answered by the
// reply of the same id. Multiple devices stay connected simultaneously; only a
// reconnect with the exact same non-empty clientID replaces its older socket.
type bridge struct {
	mu      sync.Mutex
	conns   map[string]*bridgeConn
	order   []string // newest-last list of active keys
	pending map[string]bridgePending
	seq     atomic.Int64
}

type bridgeConn struct {
	key  string
	conn *websocket.Conn
}

type bridgePending struct {
	connKey string
	ch      chan bridgeReply
}

var errNoBridge = errors.New("电视端原生能力未连接")

// Connected tells whether at least one app bridge is up.
func (b *bridge) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.conns) > 0
}

// serve runs one connection until it closes (anonymous client key).
func (b *bridge) serve(ctx context.Context, c *websocket.Conn) {
	b.serveClient(ctx, "", c)
}

// serveClient runs one connection keyed by clientID (when non-empty). Only a
// previous connection for the same clientID is replaced, preventing multi-TV
// deployments from kicking each other in a reconnect storm.
func (b *bridge) serveClient(ctx context.Context, clientID string, c *websocket.Conn) {
	c.SetReadLimit(16 << 20)
	key := strings.TrimSpace(clientID)
	if key == "" {
		key = "anon-" + strconv.FormatInt(b.seq.Add(1), 10)
	}
	entry := &bridgeConn{key: key, conn: c}

	b.mu.Lock()
	if b.conns == nil {
		b.conns = map[string]*bridgeConn{}
	}
	if b.pending == nil {
		b.pending = map[string]bridgePending{}
	}
	var old *websocket.Conn
	if prev := b.conns[key]; prev != nil {
		old = prev.conn
	} else {
		b.order = append(b.order, key)
	}
	b.conns[key] = entry
	b.mu.Unlock()

	if old != nil {
		old.Close(websocket.StatusGoingAway, "replaced")
	}

	defer func() {
		b.mu.Lock()
		if cur := b.conns[key]; cur == entry {
			delete(b.conns, key)
			for i, k := range b.order {
				if k == key {
					b.order = append(b.order[:i], b.order[i+1:]...)
					break
				}
			}
			for id, p := range b.pending {
				if p.connKey == key {
					p.ch <- bridgeReply{ID: id, Error: errNoBridge.Error()}
					delete(b.pending, id)
				}
			}
		}
		b.mu.Unlock()
		c.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		var r bridgeReply
		if err := wsjson.Read(ctx, c, &r); err != nil {
			return
		}
		b.mu.Lock()
		p, ok := b.pending[r.ID]
		if ok {
			delete(b.pending, r.ID)
		}
		b.mu.Unlock()
		if ok && p.ch != nil {
			p.ch <- r
		}
	}
}

// Call sends method with params and waits for its reply's result.
func (b *bridge) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := "req-" + strconv.FormatInt(b.seq.Add(1), 10)
	ch := make(chan bridgeReply, 1)

	b.mu.Lock()
	var target *bridgeConn
	if len(b.order) > 0 {
		// Prefer the most recently connected active client.
		for i := len(b.order) - 1; i >= 0; i-- {
			if c := b.conns[b.order[i]]; c != nil {
				target = c
				break
			}
		}
	}
	if target == nil {
		b.mu.Unlock()
		return nil, errNoBridge
	}
	b.pending[id] = bridgePending{connKey: target.key, ch: ch}
	b.mu.Unlock()

	drop := func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}
	if err := wsjson.Write(ctx, target.conn, bridgeRequest{ID: id, Method: method, Params: params}); err != nil {
		drop()
		return nil, err
	}
	select {
	case r := <-ch:
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		return r.Result, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}
