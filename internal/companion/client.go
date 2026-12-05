package companion

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"douyin/internal/hub"
)

// Pairing is what the TV keeps of a pairing.
type Pairing struct {
	Peer     Peer   `json:"peer"`
	DeviceID string `json:"deviceId"`
	Key      string `json:"key"` // hex
}

// Client is the TV's side: one paired desktop at a time.
type Client struct {
	path       string // where the pairing is kept
	deviceID   string
	deviceName string
	http       *http.Client

	mu      sync.Mutex
	pairing *Pairing
	streams map[context.Context]context.CancelFunc
	online  atomic.Bool
	wake    chan struct{} // a pairing change wakes Run from its backoff
}

// NewClient loads the pairing kept at path.
func NewClient(path, deviceID, deviceName string) *Client {
	c := &Client{
		path: path, deviceID: deviceID, deviceName: deviceName,
		http:    &http.Client{Timeout: 30 * time.Second},
		streams: make(map[context.Context]context.CancelFunc),
		wake:    make(chan struct{}, 1),
	}
	if b, err := os.ReadFile(path); err == nil {
		var p Pairing
		if json.Unmarshal(b, &p) == nil && p.Key != "" {
			c.pairing = &p
		}
	}
	return c
}

// Paired is the desktop paired with, if any.
func (c *Client) Paired() (Peer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pairing == nil {
		return Peer{}, false
	}
	return c.pairing.Peer, true
}

// Online tells whether the paired desktop's event stream is up: Run keeps
// it so while the desktop answers.
func (c *Client) Online() bool { return c.online.Load() }

func (c *Client) setOnline(on bool) bool { return c.online.Swap(on) != on }

// Pair pairs with the desktop at host:port by the code it shows.
func (c *Client) Pair(ctx context.Context, host string, port int, code string) (Peer, error) {
	priv, err := newKeyPair()
	if err != nil {
		return Peer{}, err
	}
	pub := priv.PublicKey().Bytes()
	body, _ := json.Marshal(PairRequest{DeviceID: c.deviceID, DeviceName: c.deviceName, Code: code, Pub: pub})
	base := "http://" + net.JoinHostPort(host, strconv.Itoa(port))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/companion/v1/pair", bytes.NewReader(body))
	if err != nil {
		return Peer{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Peer{}, fmt.Errorf("连不上电脑：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Peer{}, fmt.Errorf("配对失败：%s", bytes.TrimSpace(msg))
	}
	var pr PairResponse
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return Peer{}, err
	}
	key, err := deriveKey(priv, pr.Pub, pub, pr.Pub)
	if err != nil {
		return Peer{}, err
	}
	p := &Pairing{
		Peer:     Peer{ID: pr.PeerID, Name: pr.PeerName, Version: pr.Version, Host: host, Port: port},
		DeviceID: c.deviceID,
		Key:      hex.EncodeToString(key),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.saveLocked(p); err != nil {
		return Peer{}, err
	}
	c.pairing = p
	c.pairingChangedLocked()
	return p.Peer, nil
}

// Unpair forgets the desktop.
func (c *Client) Unpair() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pairing = nil
	c.pairingChangedLocked()
	c.online.Store(false)
	if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Rehost points the pairing at the desktop's new address, as discovery
// found it after a DHCP change.
func (c *Client) Rehost(p Peer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pairing == nil || c.pairing.Peer.ID != p.ID {
		return
	}
	if c.pairing.Peer.Host == p.Host && c.pairing.Peer.Port == p.Port {
		return
	}
	c.pairing.Peer.Host, c.pairing.Peer.Port = p.Host, p.Port
	c.pairingChangedLocked()
	_ = c.saveLocked(c.pairing)
}

func (c *Client) pairingChangedLocked() {
	for _, cancel := range c.streams {
		cancel()
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Client) saveLocked(p *Pairing) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

var ErrNotPaired = errors.New("还没有配对电脑")

func (c *Client) current() (Pairing, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentLocked()
}

func (c *Client) currentLocked() (Pairing, []byte, error) {
	if c.pairing == nil {
		return Pairing{}, nil, ErrNotPaired
	}
	key, err := hex.DecodeString(c.pairing.Key)
	return *c.pairing, key, err
}

// call sends a signed request with in sealed (nil for none) and opens the
// answer into out.
func (c *Client) call(ctx context.Context, method, pathQuery string, in, out any) error {
	p, key, err := c.current()
	if err != nil {
		return err
	}
	var body []byte
	if in != nil {
		if body, err = seal(key, dirRequest, in); err != nil {
			return err
		}
	}
	base := "http://" + net.JoinHostPort(p.Peer.Host, strconv.Itoa(p.Peer.Port))
	req, err := http.NewRequestWithContext(ctx, method, base+pathQuery, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authHeader(key, p.DeviceID, method, pathQuery, body, time.Now()))
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("电脑伴侣不在线：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("电脑伴侣：%s", bytes.TrimSpace(raw))
	}
	return open(key, dirResponse, raw, out)
}

// Ping asks the desktop what it offers.
func (c *Client) Ping(ctx context.Context) (PingInfo, error) {
	var out PingInfo
	err := c.call(ctx, http.MethodGet, "/companion/v1/ping", nil, &out)
	return out, err
}

// Export fetches the parts of the desktop's config and sessions.
func (c *Client) Export(ctx context.Context, parts ...string) (Export, error) {
	var out Export
	q := url.Values{}
	for _, p := range parts {
		if q.Get("parts") != "" {
			q.Set("parts", q.Get("parts")+","+p)
		} else {
			q.Set("parts", p)
		}
	}
	err := c.call(ctx, http.MethodGet, "/companion/v1/export?"+q.Encode(), nil, &out)
	return out, err
}

// SyncHistory sends the TV's timeline and returns the desktop's merged one.
func (c *Client) SyncHistory(ctx context.Context, items []hub.Item) ([]hub.Item, error) {
	var out HistorySync
	err := c.call(ctx, http.MethodPost, "/companion/v1/history/sync", HistorySync{Items: items}, &out)
	return out.Items, err
}

// YTPrepare has the desktop sign a YouTube stream.
func (c *Client) YTPrepare(ctx context.Context, req YTPrepareRequest) (YTPrepareResult, error) {
	var out YTPrepareResult
	err := c.call(ctx, http.MethodPost, "/companion/v1/offload/yt/prepare-sabr", req, &out)
	return out, err
}

// WebEval runs on the desktop's Douyin or TikTok page.
func (c *Client) WebEval(ctx context.Context, req WebEvalRequest) (WebEvalResult, error) {
	var out WebEvalResult
	err := c.call(ctx, http.MethodPost, "/companion/v1/offload/web/eval", req, &out)
	return out, err
}

// EngineURL is the base URL of the desktop's TVBox engine for this TV, ""
// when not paired.
func (c *Client) EngineURL() string {
	p, key, err := c.current()
	if err != nil {
		return ""
	}
	return "http://" + net.JoinHostPort(p.Peer.Host, strconv.Itoa(p.Peer.Port)) + "/companion/v1/tvbox/engine/" + engineKey(key)
}

// Run holds the desktop's event stream open while paired, reconnecting
// with backoff, and hands each event to onEvent and each change of being
// online to onStatus. It returns when ctx ends.
func (c *Client) Run(ctx context.Context, onEvent func(Event), onStatus func(online bool)) {
	backoff := time.Second
	for ctx.Err() == nil {
		announced, err := c.stream(ctx, onEvent, onStatus)
		c.setOnline(false)
		if announced && onStatus != nil {
			onStatus(false)
		}
		if errors.Is(err, ErrNotPaired) {
			backoff = 5 * time.Second
		} else if err == nil {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
			backoff = time.Second
			continue
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// stream reports whether it announced being online, so Run announces the
// end even when Unpair has already cleared the online flag.
func (c *Client) stream(ctx context.Context, onEvent func(Event), onStatus func(bool)) (bool, error) {
	c.mu.Lock()
	p, key, err := c.currentLocked()
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	ctx, cancelStream := context.WithCancel(ctx)
	c.streams[ctx] = cancelStream
	c.mu.Unlock()
	defer func() {
		cancelStream()
		c.mu.Lock()
		delete(c.streams, ctx)
		c.mu.Unlock()
	}()
	const path = "/companion/v1/events"
	u := "ws://" + net.JoinHostPort(p.Peer.Host, strconv.Itoa(p.Peer.Port)) + path
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dctx, u, &websocket.DialOptions{
		HTTPClient: c.http,
		HTTPHeader: http.Header{"Authorization": {authHeader(key, p.DeviceID, http.MethodGet, path, nil, time.Now())}},
	})
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	// Cancellation must also close the socket while a callback is running.
	stopClose := context.AfterFunc(ctx, func() { conn.CloseNow() })
	defer stopClose()
	conn.SetReadLimit(4 << 20)
	c.mu.Lock()
	wentOnline := ctx.Err() == nil && c.setOnline(true)
	c.mu.Unlock()
	if wentOnline && onStatus != nil {
		onStatus(true)
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return wentOnline, nil
		}
		var ev Event
		if onEvent != nil && open(key, dirResponse, data, &ev) == nil && ctx.Err() == nil {
			onEvent(ev)
		}
	}
}
