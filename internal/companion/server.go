package companion

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"douyin/internal/hub"
)

// Handlers is the desktop's side of the work a TV asks for. A nil func
// leaves its capability out.
type Handlers struct {
	// Export gathers the parts asked for (PartConfig, PartSessions).
	Export func(ctx context.Context, parts []string) (Export, error)
	// History is the desktop's watch log, which TV syncs merge into.
	History *hub.Log
	// YTPrepare runs the desktop's YouTube signer.
	YTPrepare func(ctx context.Context, req YTPrepareRequest) (YTPrepareResult, error)
	// WebEval runs on the desktop's Douyin or TikTok page.
	WebEval func(ctx context.Context, req WebEvalRequest) (WebEvalResult, error)
	// EngineURL starts the desktop's TVBox T3 engine if needed and gives its
	// base URL.
	EngineURL func(ctx context.Context) (string, error)
}

// ServerConfig names the desktop and where it keeps its pairings.
type ServerConfig struct {
	StateDir string // companion.json goes here
	Name     string // shown on the TV
	Port     int    // 0 picks one
}

// CodeTTL is how long a pairing code is good for.
const CodeTTL = 5 * time.Minute

// maxCodeTries is how many wrong codes spend the current one.
const maxCodeTries = 5

// Device is a paired TV.
type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Key      string    `json:"key"` // hex pairing key
	PairedAt time.Time `json:"pairedAt"`
}

type serverState struct {
	PeerID  string            `json:"peerId"`
	Devices map[string]Device `json:"devices"`
}

// Server is the desktop's companion service.
type Server struct {
	cfg ServerConfig
	h   Handlers

	mu       sync.Mutex
	state    serverState
	code     string
	codeExp  time.Time
	codeMiss int
	nonces   map[string]time.Time
	streams  map[string]map[chan Event]context.CancelFunc // device id -> its open event streams

	ln   net.Listener
	srv  *http.Server
	resp *responder
}

// NewServer loads the pairings in cfg.StateDir.
func NewServer(cfg ServerConfig, h Handlers) *Server {
	s := &Server{cfg: cfg, h: h, nonces: map[string]time.Time{}, streams: map[string]map[chan Event]context.CancelFunc{}}
	if b, err := os.ReadFile(s.statePath()); err == nil {
		_ = json.Unmarshal(b, &s.state)
	}
	if s.state.PeerID == "" {
		s.state.PeerID = randomHex(8)
	}
	if s.state.Devices == nil {
		s.state.Devices = map[string]Device{}
	}
	return s
}

func (s *Server) statePath() string {
	if s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.StateDir, "companion.json")
}

func (s *Server) saveLocked() error {
	p := s.statePath()
	if p == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Start listens on the LAN and answers discovery.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(s.cfg.Port))
	if err != nil {
		return err
	}
	s.ln = ln
	s.srv = &http.Server{Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go s.srv.Serve(ln)
	s.resp = startResponder(s.peer)
	return nil
}

// Port is the port the server listens on.
func (s *Server) Port() int {
	if s.ln == nil {
		return 0
	}
	return s.ln.Addr().(*net.TCPAddr).Port
}

// Close stops listening; pairings stay.
func (s *Server) Close() {
	if s.resp != nil {
		s.resp.close()
	}
	if s.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
		s.srv.Close() // event streams are hijacked: Shutdown leaves them
	}
}

func (s *Server) peer() Peer {
	return Peer{ID: s.state.PeerID, Name: s.cfg.Name, Version: Version, Port: s.Port()}
}

// NewCode makes the 6-digit pairing code, good for CodeTTL; it replaces any
// earlier one.
func (s *Server) NewCode() (string, time.Time) {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code = fmt.Sprintf("%06d", n.Int64())
	s.codeExp = time.Now().Add(CodeTTL)
	s.codeMiss = 0
	return s.code, s.codeExp
}

// Devices are the paired TVs, the first paired first.
func (s *Server) Devices() []Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Device, 0, len(s.state.Devices))
	for _, d := range s.state.Devices {
		d.Key = ""
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PairedAt.Before(out[j].PairedAt) })
	return out
}

// Forget unpairs a TV.
func (s *Server) Forget(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.Devices, id)
	s.closeStreamsLocked(id)
	return s.saveLocked()
}

func (s *Server) closeStreamsLocked(id string) {
	for _, cancel := range s.streams[id] {
		cancel()
	}
	delete(s.streams, id)
}

// Online is how many TVs hold an event stream open.
func (s *Server) Online() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}

// Handoff sends h to every connected TV and says how many got it.
func (s *Server) Handoff(h Handoff) int {
	payload, _ := json.Marshal(h)
	ev := Event{Type: EvHandoff, Payload: payload}
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := 0
	for _, subs := range s.streams {
		for ch := range subs {
			select {
			case ch <- ev:
				sent++
			default:
			}
		}
	}
	return sent
}

func (s *Server) capabilities() []string {
	caps := []string{CapHandoff}
	if s.h.Export != nil {
		caps = append(caps, CapExport)
	}
	if s.h.History != nil {
		caps = append(caps, CapHistory)
	}
	if s.h.YTPrepare != nil {
		caps = append(caps, CapYTSign)
	}
	if s.h.WebEval != nil {
		caps = append(caps, CapWebEval)
	}
	if s.h.EngineURL != nil {
		caps = append(caps, CapTVEngine)
	}
	return caps
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /companion/v1/pair", s.pair)
	mux.HandleFunc("GET /companion/v1/ping", s.authed(func(r *http.Request, d Device, _ []byte) (any, error) {
		return PingInfo{PeerID: s.state.PeerID, PeerName: s.cfg.Name, Version: Version, Capabilities: s.capabilities()}, nil
	}))
	mux.HandleFunc("GET /companion/v1/export", s.authed(s.export))
	mux.HandleFunc("POST /companion/v1/history/sync", s.authed(s.historySync))
	mux.HandleFunc("POST /companion/v1/offload/yt/prepare-sabr", s.authed(s.ytPrepare))
	mux.HandleFunc("POST /companion/v1/offload/web/eval", s.authed(s.webEval))
	mux.HandleFunc("GET /companion/v1/events", s.events)
	mux.HandleFunc("/companion/v1/tvbox/engine/{key}/{rest...}", s.engine)
	return mux
}

var errUnpaired = errors.New("设备未配对或配对已失效")

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	var req PairRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || req.DeviceID == "" || len(req.Pub) != 32 {
		http.Error(w, "bad pairing request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	ok := s.code != "" && time.Now().Before(s.codeExp) &&
		subtle.ConstantTimeCompare([]byte(req.Code), []byte(s.code)) == 1
	if !ok {
		if s.code != "" {
			s.codeMiss++
			if s.codeMiss >= maxCodeTries {
				s.code = "" // too many guesses: the desktop shows a new one
			}
		}
		s.mu.Unlock()
		http.Error(w, "配对码不对或已过期", http.StatusForbidden)
		return
	}
	s.code = "" // spent
	s.mu.Unlock()

	priv, err := newKeyPair()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pub := priv.PublicKey().Bytes()
	key, err := deriveKey(priv, req.Pub, req.Pub, pub)
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.closeStreamsLocked(req.DeviceID)
	s.state.Devices[req.DeviceID] = Device{ID: req.DeviceID, Name: req.DeviceName, Key: hex.EncodeToString(key), PairedAt: time.Now()}
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, PairResponse{PeerID: s.state.PeerID, PeerName: s.cfg.Name, Version: Version, Pub: pub, Capabilities: s.capabilities()})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// verify checks a signed request and gives its device and body.
func (s *Server) verify(r *http.Request) (Device, []byte, error) {
	a, ok := parseAuth(r.Header.Get("Authorization"))
	if !ok {
		return Device{}, nil, errUnpaired
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return Device{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.state.Devices[a.deviceID]
	if !ok {
		return Device{}, nil, errUnpaired
	}
	key, _ := hex.DecodeString(d.Key)
	if skew := time.Since(a.at); skew > signSkew || skew < -signSkew {
		return Device{}, nil, errors.New("请求时间与电脑相差太大，请校准电视时间")
	}
	want := requestMAC(key, r.Method, r.URL.RequestURI(), a.ts, a.nonce, body)
	if !hmac.Equal([]byte(want), []byte(a.mac)) {
		return Device{}, nil, errUnpaired
	}
	now := time.Now()
	for n, at := range s.nonces {
		if now.Sub(at) > 2*signSkew {
			delete(s.nonces, n)
		}
	}
	if _, seen := s.nonces[a.nonce]; seen {
		return Device{}, nil, errors.New("重复的请求")
	}
	s.nonces[a.nonce] = now
	return d, body, nil
}

// authed runs fn on a verified request, its body opened and its answer
// sealed under the device's key.
func (s *Server) authed(fn func(r *http.Request, d Device, body []byte) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, body, err := s.verify(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		key, _ := hex.DecodeString(d.Key)
		if len(body) > 0 {
			var plain json.RawMessage
			if err := open(key, dirRequest, body, &plain); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body = plain
		}
		v, err := fn(r, d, body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out, err := seal(key, dirResponse, v)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}
}

func (s *Server) export(r *http.Request, _ Device, _ []byte) (any, error) {
	if s.h.Export == nil {
		return nil, errors.New("电脑端不提供配置导出")
	}
	parts := strings.Split(r.URL.Query().Get("parts"), ",")
	if r.URL.Query().Get("parts") == "" {
		parts = []string{PartConfig, PartSessions}
	}
	return s.h.Export(r.Context(), parts)
}

func (s *Server) historySync(_ *http.Request, _ Device, body []byte) (any, error) {
	if s.h.History == nil {
		return nil, errors.New("电脑端不提供历史同步")
	}
	var in HistorySync
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	items := slices.DeleteFunc(in.Items, func(it hub.Item) bool { return it.WatchedAt.IsZero() })
	s.h.History.RecordBatch(items)
	return HistorySync{Items: s.h.History.Recent(0)}, nil
}

func (s *Server) ytPrepare(r *http.Request, _ Device, body []byte) (any, error) {
	if s.h.YTPrepare == nil {
		return nil, errors.New("电脑端不提供 YouTube 签名")
	}
	var req YTPrepareRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	return s.h.YTPrepare(r.Context(), req)
}

func (s *Server) webEval(r *http.Request, _ Device, body []byte) (any, error) {
	if s.h.WebEval == nil {
		return nil, errors.New("电脑端不提供网页签名")
	}
	var req WebEvalRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Platform != "douyin" && req.Platform != "tiktok" {
		return nil, fmt.Errorf("未知平台 %q", req.Platform)
	}
	return s.h.WebEval(r.Context(), req)
}

// events streams the desktop's events to one TV, sealed, until it goes.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	d, _, err := s.verify(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	key, _ := hex.DecodeString(d.Key)
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ch := make(chan Event, 16)
	s.mu.Lock()
	// The device may have been forgotten or paired again during the upgrade.
	if current, ok := s.state.Devices[d.ID]; !ok || current.Key != d.Key {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if s.streams[d.ID] == nil {
		s.streams[d.ID] = map[chan Event]context.CancelFunc{}
	}
	s.streams[d.ID][ch] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams[d.ID], ch)
		if len(s.streams[d.ID]) == 0 {
			delete(s.streams, d.ID)
		}
		s.mu.Unlock()
	}()
	ctx = conn.CloseRead(ctx)
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			b, err := seal(key, dirResponse, ev)
			if err == nil {
				err = conn.Write(ctx, websocket.MessageText, b)
			}
			if err != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// engine forwards a TV's TVBox engine call to the desktop's engine. The
// tvbox package calls it as plain HTTP, so the device's engine key in the
// path is its credential.
func (s *Server) engine(w http.ResponseWriter, r *http.Request) {
	if s.h.EngineURL == nil {
		http.Error(w, "电脑端没有安卓源引擎", http.StatusNotFound)
		return
	}
	got := r.PathValue("key")
	s.mu.Lock()
	ok := false
	for _, d := range s.state.Devices {
		key, _ := hex.DecodeString(d.Key)
		if subtle.ConstantTimeCompare([]byte(engineKey(key)), []byte(got)) == 1 {
			ok = true
		}
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, errUnpaired.Error(), http.StatusUnauthorized)
		return
	}
	base, err := s.h.EngineURL(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	target, err := url.Parse(base)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	rest := "/" + r.PathValue("rest")
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + rest
		pr.Out.URL.RawPath = ""
		pr.Out.Host = target.Host
	}}
	rp.ServeHTTP(w, r)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
