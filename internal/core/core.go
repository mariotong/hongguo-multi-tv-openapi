// Package core is MyDouyin's headless core for the Android TV app: the seven
// modes' pure-Go clients behind an authenticated HTTP/WebSocket API on
// 127.0.0.1, the loopback media proxy, the phone's web remote on the LAN,
// and the paired desktop companion. docs/tv-core-contract.md is its API.
package core

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hub"
	"douyin/internal/media"
	"douyin/internal/netproxy"
)

// Config is startCore's configJson and server-mode configuration.
type Config struct {
	DeviceID        string `json:"deviceId"`
	DeviceName      string `json:"deviceName"`
	AppVersion      string `json:"appVersion"`
	SystemProxy     string `json:"systemProxy"`
	EnableRemoteWeb bool   `json:"enableRemoteWeb"`
	ListenHost      string `json:"listenHost"`
	APIPort         int    `json:"apiPort"`
	RemotePort      int    `json:"remotePort"`

	// OpenAPI server & Hongguo upstream integration.
	ExternalBaseURL  string `json:"externalBaseUrl"`
	ExposeMediaOnAPI bool   `json:"exposeMediaOnApi"`
	StaticToken      string `json:"staticToken"`
	HongguoAPIBase   string `json:"hongguoApiBase"`
	HongguoAPIKey    string `json:"hongguoApiKey"`
	// DisabledModes excludes modes (e.g. youtube, tiktok) from this core instance
	// so clients handle them directly instead of proxying through OpenAPI.
	DisabledModes []Mode `json:"disabledModes,omitempty"`
	// StatelessClientAuth disables server-side shared user sessions and builds
	// ephemeral per-client adapters strictly from X-Client-Auth / X-Mode-Auth headers.
	StatelessClientAuth bool `json:"statelessClientAuth,omitempty"`

	// AuthCheck optionally validates Bearer API keys (e.g. against keys.json).
	AuthCheck func(token string) bool `json:"-"`
}

// Info is what startCore returns.
type Info struct {
	APIBaseURL   string `json:"apiBaseUrl"`
	MediaBaseURL string `json:"mediaBaseUrl"`
	RemoteWebURL string `json:"remoteWebUrl"`
	Token        string `json:"token"`
	Error        string `json:"error"`
}

// Core is one running core.
type Core struct {
	cfg      Config
	env      *env
	modes    map[Mode]*lazyMode
	disabled map[Mode]bool
	pool     *clientPool
	info     Info

	// profileMu keeps users of an adapter's profile files out of a companion
	// import, from the old adapters' final flush through the last file write.
	profileMu sync.RWMutex

	api    *http.Server
	remote *http.Server
	// remoteKey is the phone remote's secret, in the URL its QR code holds.
	remoteKey string
	comp      *companionState
	hidden    *hiddenStore
	logs      *clientLogs

	mu       sync.Mutex
	sessions []*PlayScope // newest last; the oldest beyond keepSessions are released
}

// keepSessions is how many play sessions keep their streams: the one
// playing, the one before (a quick back), and what the TV prepares ahead,
// with generous headroom so prefetching never evicts an active stream.
const keepSessions = 16

// maxPlaySessions bounds the sessions kept across all clients.
const maxPlaySessions = keepSessions * maxClientAdapters

// Start starts a core over dataDir and cacheDir. It points the process's
// config, cache and temp directories there, as the packages find their
// files through os.UserConfigDir (Douyin's and TikTok's cookies).
func Start(dataDir, cacheDir string, cfg Config) (*Core, error) {
	if dataDir == "" || cacheDir == "" {
		return nil, errors.New("core: dataDir and cacheDir are required")
	}
	for _, d := range []string{dataDir, cacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	for k, v := range map[string]string{"HOME": dataDir, "XDG_CONFIG_HOME": dataDir, "XDG_CACHE_HOME": cacheDir} {
		os.Setenv(k, v)
	}
	if runtime.GOOS == "android" { // its default, /data/local/tmp, is not the app's to write
		os.Setenv("TMPDIR", cacheDir)
	}
	if err := netproxy.SetRuntimeSystemProxy(cfg.SystemProxy); err != nil {
		return nil, err
	}
	profile, err := os.UserConfigDir()
	if err != nil {
		profile = dataDir
	}
	log, err := hub.OpenLog(filepath.Join(dataDir, "hub.json"))
	if err != nil {
		return nil, err
	}
	disabled := map[Mode]bool{}
	for _, m := range cfg.DisabledModes {
		if parsed, ok := parseMode(string(m)); ok {
			disabled[parsed] = true
		}
	}
	c := &Core{
		cfg:       cfg,
		modes:     map[Mode]*lazyMode{},
		disabled:  disabled,
		pool:      newClientPool(),
		remoteKey: randHex(16),
		hidden:    openHidden(filepath.Join(dataDir, "hub-hidden.json")),
	}
	token := strings.TrimSpace(cfg.StaticToken)
	if token == "" {
		token = randHex(32)
	}
	exposeMediaHTTP := cfg.ExposeMediaOnAPI || strings.TrimSpace(cfg.ExternalBaseURL) != ""
	profileDir := filepath.Join(profile, "Douyin")
	if exposeMediaHTTP {
		if _, err := os.Stat(filepath.Join(profileDir, "cookies.json")); err != nil {
			profileDir = filepath.Join(dataDir, "Douyin")
		}
	}
	c.env = &env{
		dataDir:         dataDir,
		cacheDir:        cacheDir,
		profileDir:      profileDir,
		externalBase:    strings.TrimRight(strings.TrimSpace(cfg.ExternalBaseURL), "/"),
		exposeMediaHTTP: exposeMediaHTTP,
		token:           token,
		settings:        openSettings(filepath.Join(dataDir, "tv-settings.json"), cfg.HongguoAPIBase, cfg.HongguoAPIKey),
		hub:             log,
		events:          &events{},
		bridge:          &bridge{},
		shared:          &envShared{},
	}
	for _, m := range modes {
		c.modes[m] = &lazyMode{mode: m}
	}
	c.logs = openClientLogs(filepath.Join(dataDir, "client-logs"))
	if err := c.listen(); err != nil {
		c.Stop()
		return nil, err
	}
	c.comp = newCompanionState(c)
	return c, nil
}

func (c *Core) listen() error {
	listenHost := strings.TrimSpace(c.cfg.ListenHost)
	if listenHost == "" {
		listenHost = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(listenHost, strconv.Itoa(c.cfg.APIPort)))
	if err != nil {
		return err
	}
	c.env.apiBase = "http://" + ln.Addr().String()
	c.api = &http.Server{Handler: c.routes(), ReadHeaderTimeout: 10 * time.Second}
	go c.api.Serve(ln)

	mediaAddr, err := media.LoopbackAddr()
	if err != nil {
		return err
	}
	c.env.mediaLoopback = mediaAddr
	mediaBase := "http://" + mediaAddr
	if c.env.exposeMediaHTTP {
		mediaBase = c.env.publicBase() + "/v1/media"
	}
	c.info = Info{APIBaseURL: c.env.publicBase(), MediaBaseURL: mediaBase, Token: c.env.token}

	if c.cfg.EnableRemoteWeb {
		rl, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(c.cfg.RemotePort)))
		if err != nil {
			return err
		}
		_, port, _ := net.SplitHostPort(rl.Addr().String())
		c.info.RemoteWebURL = "http://" + net.JoinHostPort(lanIP(), port) + "/remote?k=" + c.remoteKey
		c.remote = &http.Server{Handler: c.remoteRoutes(), ReadHeaderTimeout: 10 * time.Second}
		go c.remote.Serve(rl)
	} else if c.env.exposeMediaHTTP {
		c.info.RemoteWebURL = c.env.publicBase() + "/remote?k=" + c.remoteKey
	}
	return nil
}

type lanIface struct {
	name  string
	flags net.Flags
	addrs []net.Addr
}

// lanIP finds the IPv4 address to advertise in the phone remote's QR code.
func lanIP() string {
	var routeIP net.IP
	if conn, err := net.Dial("udp4", "223.5.5.5:53"); err == nil {
		routeIP = conn.LocalAddr().(*net.UDPAddr).IP // dialing UDP sends nothing
		conn.Close()
	}
	all, _ := net.Interfaces()
	var ifaces []lanIface
	for _, iface := range all {
		addrs, _ := iface.Addrs()
		ifaces = append(ifaces, lanIface{iface.Name, iface.Flags, addrs})
	}
	return pickLANIP(routeIP, ifaces)
}

func (iface lanIface) up() bool {
	return iface.flags&net.FlagUp != 0 && iface.flags&(net.FlagLoopback|net.FlagPointToPoint) == 0
}

func (iface lanIface) virtualName() bool {
	name := strings.ToLower(iface.name)
	if strings.TrimRight(name, "0123456789") == "lo" { // lo, lo0, etc.
		return true
	}
	for _, prefix := range []string{
		"tun", "utun", "tap", "wg", "wintun", "wireguard", "tailscale", "ppp", "zt",
		"docker", "veth", "bridge", "loopback", "clash", "mihomo", "surge", "sing-box", "singbox",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

var (
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	homeLANPrefix   = netip.MustParsePrefix("192.168.0.0/16")
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
)

func pickLANIP(routeIP net.IP, ifaces []lanIface) string {
	best, bestRank := "127.0.0.1", -1
	for _, iface := range ifaces {
		if !iface.up() {
			continue
		}
		virtual := iface.virtualName()
		for _, addr := range iface.addrs {
			n, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(n.IP.To4())
			if !ok || !ip.IsGlobalUnicast() || benchmarkPrefix.Contains(ip) {
				continue
			}
			onRoute := ip.IsPrivate() && n.IP.Equal(routeIP)
			if virtual && !onRoute {
				continue
			}
			rank := 1
			switch {
			case virtual:
				rank = 0
			case onRoute:
				return ip.String()
			case homeLANPrefix.Contains(ip):
				rank = 4
			case ip.IsPrivate():
				rank = 3
			case cgnatPrefix.Contains(ip):
				rank = 2
			}
			if rank > bestRank {
				best, bestRank = ip.String(), rank
			}
		}
	}
	return best
}

// Info is the running core's addresses and token.
func (c *Core) Info() Info { return c.info }

// Stop saves state and closes the listeners and every mode.
func (c *Core) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c.comp != nil {
		c.comp.close()
	}
	if c.logs != nil {
		c.logs.close()
	}
	for _, s := range []*http.Server{c.api, c.remote} {
		if s != nil {
			_ = s.Shutdown(ctx)
		}
	}
	c.mu.Lock()
	sessions := c.sessions
	c.sessions = nil
	c.mu.Unlock()
	for _, s := range sessions {
		s.release()
	}
	c.profileMu.Lock()
	c.resetModes()
	c.profileMu.Unlock()
	if c.pool != nil {
		c.pool.closeAll()
	}
	if hp := c.env.headlessPool(); hp != nil {
		hp.closeAll()
	}
	if c.env.hub != nil {
		_ = c.env.hub.Flush()
	}
}

// Trim answers Android's onTrimMemory: the modes drop their caches, and the
// heap goes back to the OS.
func (c *Core) Trim(level int) {
	c.profileMu.RLock()
	for _, l := range c.modes {
		if a := l.loaded(); a != nil {
			a.Trim()
		}
	}
	c.profileMu.RUnlock()
	debug.FreeOSMemory()
}

// mode builds m for callers that only read its profile state.
func (c *Core) mode(m Mode) (adapter, error) {
	c.profileMu.RLock()
	defer c.profileMu.RUnlock()
	return c.modeLocked(m)
}

func (c *Core) isModeDisabled(m Mode) bool {
	return c.disabled != nil && c.disabled[m]
}

func (c *Core) enabledModes() []Mode {
	out := make([]Mode, 0, len(modes))
	for _, m := range modes {
		if !c.isModeDisabled(m) {
			out = append(out, m)
		}
	}
	return out
}

// modeForRequest resolves m for r: when StatelessClientAuth is enabled, modes
// with user cookies/sessions use an isolated per-client ephemeral adapter built
// strictly from the caller's X-Client-Auth / X-Mode-Auth headers.
func (c *Core) modeForRequest(r *http.Request, m Mode) (adapter, error) {
	if c.isModeDisabled(m) {
		return nil, ErrUnsupported("模式 " + string(m) + " 由客户端直连，不经由 OpenAPI 代理")
	}
	if c.cfg.StatelessClientAuth && sessionFileForMode(m) != "" {
		return c.pool.adapterFor(c, m, parseRequestAuth(r))
	}
	return c.modeLocked(m)
}

// modeLocked builds m on first use. The caller holds profileMu for as
// long as the operation can write through the adapter.
func (c *Core) modeLocked(m Mode) (adapter, error) {
	if c.isModeDisabled(m) {
		return nil, ErrUnsupported("模式 " + string(m) + " 由客户端直连，不经由 OpenAPI 代理")
	}
	l := c.modes[m]
	if l == nil {
		return nil, errNotFound("未知模式：" + string(m))
	}
	return l.get(c.env)
}

// resetModes closes all loaded adapters while the caller holds profileMu for writing.
func (c *Core) resetModes() {
	for _, l := range c.modes {
		l.reset()
	}
}

// signInMode is m's adapter for reporting its login: the built one, else
// one built now if m has a login saved, else nil. After a restart only the
// mode opened is built, and the others still show their logins.
func (c *Core) signInMode(m Mode) adapter {
	if a := c.modes[m].loaded(); a != nil {
		return a
	}
	if m == ModeHongguo {
		if _, key := c.env.settings.EffectiveHongguo(); key != "" {
			a, _ := c.modeLocked(m)
			return a
		}
		return nil
	}
	f, ok := sessionFiles[m]
	if !ok {
		return nil
	}
	hasSaved := false
	if _, err := os.Stat(filepath.Join(filepath.Dir(c.env.profileDir), filepath.FromSlash(f))); err == nil {
		hasSaved = true
	}
	if !hasSaved && c.env.exposeMediaHTTP {
		switch m {
		case ModeTikTok:
			if _, err := os.Stat(filepath.Join(c.env.profileDirFor("tiktok"), "cookies.json")); err == nil {
				hasSaved = true
			}
		case ModeYouTube:
			ytDir := c.env.profileDirFor("youtube")
			for _, fn := range []string{"youtube-cookies.txt", "youtube-session.json"} {
				if _, err := os.Stat(filepath.Join(ytDir, fn)); err == nil {
					hasSaved = true
					break
				}
			}
		}
	}
	if !hasSaved {
		return nil
	}
	a, _ := c.modeLocked(m)
	return a
}

// addSession keeps s and releases the sessions it pushes out. The count is
// per client (X-Client-Id): on a shared OpenAPI server one TV's plays and
// preloads must not release the stream another TV is watching.
func (c *Core) addSession(s *PlayScope) {
	c.mu.Lock()
	c.sessions = append(c.sessions, s)
	var drop []*PlayScope
	perClient := map[string]int{}
	kept := 0
	// Walk newest first; keep each client's newest keepSessions, at most
	// maxPlaySessions in all.
	for i := len(c.sessions) - 1; i >= 0; i-- {
		ps := c.sessions[i]
		if perClient[ps.client] >= keepSessions || kept >= maxPlaySessions {
			drop = append(drop, ps)
			continue
		}
		perClient[ps.client]++
		kept++
	}
	if len(drop) > 0 {
		live := make([]*PlayScope, 0, kept)
		for _, ps := range c.sessions {
			if !slices.Contains(drop, ps) {
				live = append(live, ps)
			}
		}
		c.sessions = live
	}
	c.mu.Unlock()
	for _, s := range drop {
		s.release()
	}
}

// touchSessionByID marks an active session as most-recently-used so subsequent
// prefetches cannot evict a stream that was prefetched earlier and is now playing.
func (c *Core) touchSessionByID(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, ps := range c.sessions {
		if ps.id == sessionID {
			if i < len(c.sessions)-1 {
				c.sessions = append(append(c.sessions[:i], c.sessions[i+1:]...), ps)
			}
			return
		}
	}
}

// touchSessionByMediaPath marks the session owning /s/<token>/... as most-recently-used.
func (c *Core) touchSessionByMediaPath(targetPath string) {
	rest, ok := strings.CutPrefix(targetPath, "s/")
	if !ok {
		return
	}
	tok, _, _ := strings.Cut(rest, "/")
	if tok == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, ps := range c.sessions {
		if ps.hasMediaToken(tok) {
			if i < len(c.sessions)-1 {
				c.sessions = append(append(c.sessions[:i], c.sessions[i+1:]...), ps)
			}
			return
		}
	}
}

// authorized checks the Bearer token, or the token query a WebSocket, an
// image loader, a media proxy or a subtitle fetch carries.
func (c *Core) authorized(r *http.Request) bool {
	got := r.URL.Query().Get("token")
	if h := r.Header.Get("Authorization"); len(h) > 7 && h[:7] == "Bearer " {
		got = h[7:]
	}
	if got == "" {
		return false
	}
	if c.cfg.AuthCheck != nil && c.cfg.AuthCheck(got) {
		return true
	}
	return c.env.token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(c.env.token)) == 1
}

// Handler returns the HTTP handler for the unified OpenAPI / TV Core API.
func (c *Core) Handler() http.Handler { return c.api.Handler }
