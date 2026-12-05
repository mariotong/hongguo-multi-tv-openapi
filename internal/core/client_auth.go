package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	headerClientID   = "X-Client-Id"
	headerClientAuth = "X-Client-Auth"
	headerModeAuth   = "X-Mode-Auth"

	maxClientAdapters = 48
	qrSessionTTL      = 10 * time.Minute
)

// sessionFileForMode returns the per-mode session file name stored inside profileDir
// for modes that authenticate via client-supplied cookies/sessions.
func sessionFileForMode(m Mode) string {
	switch m {
	case ModeBili:
		return "bilibili-session.json"
	case ModeRenren:
		return "renren-session.json"
	case ModeDouyin:
		return "cookies.json"
	default:
		return ""
	}
}

func decodeBase64Flexible(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, true
		}
	}
	return nil, false
}

func decodeCredentialValue(raw string) []byte {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		return []byte(s)
	}
	if b, ok := decodeBase64Flexible(s); ok {
		return b
	}
	return []byte(s)
}

type requestAuth struct {
	clientID string
	creds    map[Mode][]byte
	modeRaw  []byte
}

func parseRequestAuth(r *http.Request) requestAuth {
	out := requestAuth{
		clientID: "anon",
		creds:    map[Mode][]byte{},
	}
	if r == nil {
		return out
	}
	if id := strings.TrimSpace(r.Header.Get(headerClientID)); id != "" {
		out.clientID = id
	} else if qid := strings.TrimSpace(r.URL.Query().Get("clientId")); qid != "" {
		out.clientID = qid
	}
	if hdr := strings.TrimSpace(r.Header.Get(headerClientAuth)); hdr != "" {
		raw := decodeCredentialValue(hdr)
		var m map[string]string
		if json.Unmarshal(raw, &m) == nil {
			for k, v := range m {
				if mode, ok := parseMode(k); ok {
					if b := decodeCredentialValue(v); len(b) > 0 {
						out.creds[mode] = b
					}
				}
			}
		}
	}
	if single := strings.TrimSpace(r.Header.Get(headerModeAuth)); single != "" {
		out.modeRaw = decodeCredentialValue(single)
	}
	return out
}

func (a requestAuth) credentialFor(m Mode) []byte {
	if len(a.modeRaw) > 0 {
		return a.modeRaw
	}
	return a.creds[m]
}

type clientAdapterEntry struct {
	key      string
	clientID string
	mode     Mode
	dir      string
	adapter  adapter
	lastUsed time.Time
}

type qrTenantEntry struct {
	mode      Mode
	dir       string
	adapter   adapter
	createdAt time.Time
}

// clientPool manages ephemeral, per-client isolated adapters and QR sessions
// when StatelessClientAuth is enabled so the OpenAPI server never stores or
// shares user logins across clients.
type clientPool struct {
	mu      sync.Mutex
	entries map[string]*clientAdapterEntry
	qr      map[string]*qrTenantEntry
	bridges map[string]*bridge
}

func newClientPool() *clientPool {
	return &clientPool{
		entries: map[string]*clientAdapterEntry{},
		qr:      map[string]*qrTenantEntry{},
		bridges: map[string]*bridge{},
	}
}

func (p *clientPool) bridgeFor(clientID string, fallback *bridge) *bridge {
	if clientID == "" || clientID == "anon" {
		return fallback
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := p.bridges[clientID]; ok {
		return b
	}
	b := &bridge{}
	p.bridges[clientID] = b
	return b
}

func (p *clientPool) adapterFor(c *Core, m Mode, ra requestAuth) (adapter, error) {
	sessFile := sessionFileForMode(m)
	if sessFile == "" {
		return c.modeLocked(m)
	}
	cred := ra.credentialFor(m)
	sum := sha256.Sum256(append([]byte(string(m)+"|"+ra.clientID+"|"), cred...))
	key := hex.EncodeToString(sum[:])

	p.mu.Lock()
	if e, ok := p.entries[key]; ok {
		e.lastUsed = time.Now()
		p.mu.Unlock()
		return e.adapter, nil
	}
	p.mu.Unlock()

	dir, err := os.MkdirTemp("", "multi-tv-client-*")
	if err != nil {
		return nil, err
	}
	if len(cred) > 0 {
		if err := os.WriteFile(filepath.Join(dir, sessFile), cred, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	childEnv := *c.env
	childEnv.profileDir = dir
	childEnv.bridge = p.bridgeFor(ra.clientID, c.env.bridge)

	ctor := constructors[m]
	if ctor == nil {
		_ = os.RemoveAll(dir)
		return nil, errNotFound("未知模式：" + string(m))
	}
	a, err := ctor(&childEnv)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	p.mu.Lock()
	if existing, ok := p.entries[key]; ok {
		existing.lastUsed = time.Now()
		p.mu.Unlock()
		a.Close()
		_ = os.RemoveAll(dir)
		return existing.adapter, nil
	}
	p.entries[key] = &clientAdapterEntry{
		key:      key,
		clientID: ra.clientID,
		mode:     m,
		dir:      dir,
		adapter:  a,
		lastUsed: time.Now(),
	}
	evicted := p.evictOverflowLocked()
	p.mu.Unlock()

	for _, e := range evicted {
		e.adapter.Close()
		_ = os.RemoveAll(e.dir)
	}
	return a, nil
}

func (p *clientPool) evictOverflowLocked() []*clientAdapterEntry {
	var evicted []*clientAdapterEntry
	for len(p.entries) > maxClientAdapters {
		var oldest *clientAdapterEntry
		for _, e := range p.entries {
			if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
				oldest = e
			}
		}
		if oldest == nil {
			break
		}
		delete(p.entries, oldest.key)
		evicted = append(evicted, oldest)
	}
	return evicted
}

func (p *clientPool) evictClientMode(clientID string, m Mode) {
	p.mu.Lock()
	var drop []*clientAdapterEntry
	for k, e := range p.entries {
		if e.clientID == clientID && e.mode == m {
			delete(p.entries, k)
			drop = append(drop, e)
		}
	}
	p.mu.Unlock()
	for _, e := range drop {
		e.adapter.Close()
		_ = os.RemoveAll(e.dir)
	}
}

func (p *clientPool) startQR(ctx context.Context, c *Core, m Mode, ra requestAuth) (QRStart, error) {
	sessFile := sessionFileForMode(m)
	if sessFile == "" {
		a, err := c.modeLocked(m)
		if err != nil {
			return QRStart{}, err
		}
		return a.QRStart(ctx)
	}
	p.pruneExpiredQR()
	dir, err := os.MkdirTemp("", "multi-tv-qr-*")
	if err != nil {
		return QRStart{}, err
	}
	childEnv := *c.env
	childEnv.profileDir = dir
	childEnv.bridge = p.bridgeFor(ra.clientID, c.env.bridge)
	ctor := constructors[m]
	if ctor == nil {
		_ = os.RemoveAll(dir)
		return QRStart{}, errNotFound("未知模式：" + string(m))
	}
	a, err := ctor(&childEnv)
	if err != nil {
		_ = os.RemoveAll(dir)
		return QRStart{}, err
	}
	start, err := a.QRStart(ctx)
	if err != nil {
		a.Close()
		_ = os.RemoveAll(dir)
		return QRStart{}, err
	}
	p.mu.Lock()
	p.qr[start.SessionID] = &qrTenantEntry{
		mode:      m,
		dir:       dir,
		adapter:   a,
		createdAt: time.Now(),
	}
	p.mu.Unlock()
	return start, nil
}

func (p *clientPool) pollQR(ctx context.Context, m Mode, sessionID string) (QRPoll, error) {
	p.mu.Lock()
	entry := p.qr[sessionID]
	p.mu.Unlock()
	if entry == nil || entry.mode != m {
		return QRPoll{Status: QRExpired, Message: "二维码已过期，请刷新"}, nil
	}
	res, err := entry.adapter.QRPoll(ctx, sessionID)
	if err != nil {
		return res, err
	}
	if res.Status == QRConfirmed {
		sessFile := sessionFileForMode(m)
		if raw, rerr := os.ReadFile(filepath.Join(entry.dir, sessFile)); rerr == nil && len(raw) > 0 {
			res.Credential = base64.StdEncoding.EncodeToString(raw)
		}
		p.removeQR(sessionID)
	} else if res.Status == QRExpired || res.Status == QRFailed {
		p.removeQR(sessionID)
	}
	return res, nil
}

func (p *clientPool) importAuth(ctx context.Context, c *Core, m Mode, ra requestAuth, raw []byte) (AuthState, error) {
	sessFile := sessionFileForMode(m)
	if sessFile == "" {
		a, err := c.modeLocked(m)
		if err != nil {
			return AuthState{}, err
		}
		return a.ImportAuth(ctx, raw)
	}
	dir, err := os.MkdirTemp("", "multi-tv-import-*")
	if err != nil {
		return AuthState{}, err
	}
	defer os.RemoveAll(dir)

	childEnv := *c.env
	childEnv.profileDir = dir
	childEnv.bridge = p.bridgeFor(ra.clientID, c.env.bridge)
	ctor := constructors[m]
	if ctor == nil {
		return AuthState{}, errNotFound("未知模式：" + string(m))
	}
	a, err := ctor(&childEnv)
	if err != nil {
		return AuthState{}, err
	}
	defer a.Close()

	st, err := a.ImportAuth(ctx, raw)
	if err != nil {
		return st, err
	}
	if saved, rerr := os.ReadFile(filepath.Join(dir, sessFile)); rerr == nil && len(saved) > 0 {
		st.Credential = base64.StdEncoding.EncodeToString(saved)
	}
	p.evictClientMode(ra.clientID, m)
	return st, nil
}

func (p *clientPool) removeQR(sessionID string) {
	p.mu.Lock()
	entry := p.qr[sessionID]
	delete(p.qr, sessionID)
	p.mu.Unlock()
	if entry != nil {
		entry.adapter.Close()
		_ = os.RemoveAll(entry.dir)
	}
}

func (p *clientPool) pruneExpiredQR() {
	cutoff := time.Now().Add(-qrSessionTTL)
	p.mu.Lock()
	var drop []*qrTenantEntry
	for id, e := range p.qr {
		if e.createdAt.Before(cutoff) {
			delete(p.qr, id)
			drop = append(drop, e)
		}
	}
	p.mu.Unlock()
	for _, e := range drop {
		e.adapter.Close()
		_ = os.RemoveAll(e.dir)
	}
}

func (p *clientPool) closeAll() {
	p.mu.Lock()
	entries := make([]*clientAdapterEntry, 0, len(p.entries))
	for _, e := range p.entries {
		entries = append(entries, e)
	}
	qrs := make([]*qrTenantEntry, 0, len(p.qr))
	for _, e := range p.qr {
		qrs = append(qrs, e)
	}
	clear(p.entries)
	clear(p.qr)
	p.mu.Unlock()

	for _, e := range entries {
		e.adapter.Close()
		_ = os.RemoveAll(e.dir)
	}
	for _, e := range qrs {
		e.adapter.Close()
		_ = os.RemoveAll(e.dir)
	}
}
