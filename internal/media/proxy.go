package media

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const (
	maxPlaylistBytes = 4 << 20
	vodHeadCacheSize = 256 << 10 // 256 KiB preflight head cache for instant VOD startup
)

var m3u8URIAttr = regexp.MustCompile(`URI="([^"]+)"`)

// ErrNoCompatibleDisplayVideo means the native player rejected all video variants for the current display.
var ErrNoCompatibleDisplayVideo = errors.New("media: no compatible video for the current display")

// StreamOptions configures custom HTTP headers and optional ISO-BMFF CENC
// (AES-128-CTR) streaming decryption for a media stream. Client, when set,
// fetches the stream instead of the loopback proxy's own (which follows the
// environment's proxy), as TikTok's goes through its proxy and nothing else
// does; a stream with one always goes through the loopback proxy.
type StreamOptions struct {
	Headers    map[string]string
	DecryptKey []byte // optional 16-byte AES-128-CTR (cenc) key
	Client     *http.Client
	DASH       *DASHSource // optional split-track DASH stream bridged to HLS
	SABR       *SABRSource // optional YouTube SABR stream bridged to HLS
	FilterAds  bool        // strip short inserted HLS ad bursts on VOD playlists
	// SplitAudio plays a VOD HLS stream's sound apart from its picture,
	// where splitAudioSupported, so that a change of speed does not stall
	// the picture (#26).
	SplitAudio bool
	// SplitMP4Audio opts Windows Douyin VOD into separate audio playback
	// for small, recognized progressive AAC MP4s (#33).
	SplitMP4Audio bool
	// SourceReader uses the Windows file decoder for a VOD that Media Engine rejects.
	SourceReader bool

	// Loudness is what the service says of the stream's loudness; with
	// LoudnessNorm the player levels the stream toward LoudnessTargetLUFS.
	Loudness     LoudnessMeta
	LoudnessNorm bool

	// SkipPreflight registers a progressive VOD passthrough route immediately
	// without making a synchronous upstream preflight read during /play.
	SkipPreflight bool

	// onSegmentAudio receives, now and then, the head of an HLS segment the
	// proxy served (kind "ts" or "adts"), on a goroutine of its own, for the
	// macOS player to measure loudness AVPlayer gives no access to.
	onSegmentAudio func(data []byte, kind string)

	// mfRawMP2 serves recovery-point MP2 audio as elementary streams for
	// the local Windows Media Foundation player.
	mfRawMP2 bool

	// passthrough serves the source's bytes as they are, for a player that
	// is not ours (an external player, a LAN renderer): no MKV or HEVC-TS
	// remux and no hev1 rename, which only the built-in players need and
	// which would drop what such a player can play (Dolby Vision, TrueHD,
	// DTS, ASS/PGS subtitles).
	passthrough bool
}

const (
	segmentAudioEvery = 2 * time.Second
	segmentAudioMax   = 192 << 10
)

type proxyRoute struct {
	addr          string // host:port the route's player reaches the proxy at
	source        string
	sourceHost    string
	sourcePrivate bool
	signKey       [32]byte
	headers       map[string]string
	client        *http.Client // fetches source upstream
	filterAds     bool
	split         *hlsSplit // see StreamOptions.SplitAudio; nil for none
	mp4           *mp4Split
	// passthrough: see StreamOptions.passthrough.
	passthrough bool
	plan        *cencPlan
	dash        *dashPlan
	sabr        *sabrPlan
	mkvPlan     *mkvPlan
	flv         *flvPlan
	ctx         context.Context
	cancel      context.CancelFunc

	segmentAudio   func(data []byte, kind string)
	segmentAudioAt atomic.Int64 // UnixNano of the last segment handed to segmentAudio

	// Optional one-shot cached playlist from preflight probe so the first
	// Media Foundation request does not fetch the .m3u8 a second time.
	mu                 sync.Mutex
	hevcRemux          *tsFMP4Plan
	avcVariants        map[string]bool
	avcProbeGeneration map[string]string
	cachedBody         []byte
	cachedType         string
	cachedAt           time.Time

	// Optional cached head bytes from VOD preflight so HEAD and initial Range
	// reads respond immediately from RAM instead of paying another network RTT.
	headData   []byte
	headTotal  int64
	headType   string
	headETag   string
	headMod    string
	headRanges bool
	// headRest is the preflight's body past headData, which the first read
	// past the head continues instead of waiting on the upstream again (#28).
	// It waits as long as the route lives: a preloaded video's turn may come
	// minutes later. Guarded by mu; whoever takes it closes it.
	headRest io.ReadCloser
}

func (r *proxyRoute) logMFPlaybackFailure(message string) {
	diag := " general_level_idc=unobserved rewrite=unobserved"
	switch {
	case r.plan != nil && r.plan.hevcDiag.Len() > 0:
		diag = r.plan.hevcDiag.String()
	case r.dash != nil && r.dash.video.hevcDiag != "":
		diag = r.dash.video.hevcDiag
	}
	line := fmt.Sprintf("MF playback failure:%s decoder_input_subtype=unobserved (IMFMediaEngine) error=%s", diag, message)
	VideoDiagf("%s", line)
	// Once a failure, so always: the app's log, which 复制诊断信息 brings,
	// has it without MYDOUYIN_VIDEO_DIAG (#52).
	log.Print(line)
}

func (r *proxyRoute) takeHeadRest() io.ReadCloser {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.headRest
	r.headRest = nil
	return b
}

func (r *proxyRoute) dropHeadRest() {
	if b := r.takeHeadRest(); b != nil {
		b.Close()
	}
}

type streamProxy struct {
	listen string // listen address; "" is loopback only
	once   sync.Once
	addr   string
	err    error
	client *http.Client

	mu     sync.RWMutex
	routes map[string]*proxyRoute
}

var localProxy = &streamProxy{
	routes: make(map[string]*proxyRoute),
	client: &http.Client{
		Transport: &http.Transport{
			Proxy: func(r *http.Request) (*url.URL, error) {
				return httpproxy.FromEnvironment().ProxyFunc()(r.URL)
			},
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
		},
	},
}

// lanProxy serves streams to LAN players (DLNA renderers). It keeps routes
// of its own, so a loopback route never becomes reachable from the network.
var lanProxy = &streamProxy{
	listen: ":0",
	routes: make(map[string]*proxyRoute),
	client: localProxy.client,
}

// upstreamIdle is how long a read of a stream's body waits for its next
// bytes. A connection that goes quiet without closing would hold the
// player's read for good: Media Foundation then neither plays on nor
// reports buffering, and its seeks wait behind that read. Past it the
// request fails, the player sees its connection close, and asks again from
// where it got to.
var upstreamIdle = 15 * time.Second

var errUpstreamIdle = errors.New("media: the stream stopped sending")

// fetch sends req through client; a read of the response's body fails
// once it waited upstreamIdle for bytes.
func fetch(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	b := &idleBody{body: resp.Body, cancel: cancel}
	b.timer = time.AfterFunc(upstreamIdle, b.expire)
	b.timer.Stop()
	resp.Body = b
	return resp, nil
}

type idleBody struct {
	body    io.ReadCloser
	cancel  context.CancelFunc
	timer   *time.Timer
	expired atomic.Bool
}

func (b *idleBody) expire() {
	b.expired.Store(true)
	b.cancel()
}

// Read times only its wait for the stream, not the time between reads,
// which is the player's: Media Foundation stops reading while its buffer is
// full.
func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(upstreamIdle)
	n, err := b.body.Read(p)
	b.timer.Stop()
	if err != nil && b.expired.Load() {
		err = errUpstreamIdle
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.body.Close()
	b.cancel()
	return err
}

func validateHTTPHeaders(headers map[string]string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if k == "" || strings.ContainsAny(k, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("media: invalid HTTP header")
		}
		out[k] = v
	}
	return out, nil
}

func normalizeLocalSource(source string) (string, bool, error) {
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		return source, false, nil
	}
	if strings.HasPrefix(source, "file://") {
		raw := strings.ReplaceAll(strings.TrimPrefix(source, "file://"), `\`, "/")
		if len(raw) >= 2 && raw[1] == ':' {
			return filepath.FromSlash(raw), true, nil
		}
		u, err := url.Parse("file://" + raw)
		if err != nil {
			return "", false, err
		}
		p := u.Path
		if runtime.GOOS == "windows" {
			p = strings.TrimPrefix(p, "/")
		}
		if u.Host != "" {
			p = "//" + u.Host + u.Path
		}
		return filepath.FromSlash(p), true, nil
	}
	return source, true, nil
}

func (p *streamProxy) ensureStarted() error {
	p.once.Do(func() {
		listen := p.listen
		if listen == "" {
			listen = "127.0.0.1:0"
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			p.err = err
			return
		}
		p.addr = ln.Addr().String()
		srv := &http.Server{Handler: p}
		go func() { _ = srv.Serve(ln) }()
	})
	return p.err
}

func newRouteToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// queryNamesMP3 reports whether rawURL says in its query that it is MP3:
// TikTok's music addresses carry mime_type=audio_mpeg while their server
// answers Content-Type video/mp4.
func queryNamesMP3(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	mt := strings.ToLower(u.Query().Get("mime_type"))
	return mt == "audio_mpeg" || mt == "audio/mpeg"
}

func urlExt(rawURL, fallback string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fallback
	}
	return pathExt(u.Path, fallback)
}

// pathExt is urlExt of a URL already parsed, given its Path.
func pathExt(p, fallback string) string {
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case ".mp4", ".m4v", ".m4a", ".mov", ".m3u8", ".mpd", ".ts", ".m4s", ".aac", ".mp3", ".webm", ".mkv", ".key":
		return ext
	default:
		return fallback
	}
}

func isPlaylistResponse(rawURL, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "x-mpegurl") {
		return true
	}
	return urlExt(rawURL, "") == ".m3u8"
}

func isDASHManifestResponse(rawURL, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "dash+xml") {
		return true
	}
	return urlExt(rawURL, "") == ".mpd"
}

func isNonMediaTextHead(contentType string, head []byte) bool {
	if len(head) == 0 {
		return false
	}
	ct := strings.ToLower(contentType)
	if !strings.Contains(ct, "text/plain") && !strings.Contains(ct, "text/html") {
		return false
	}
	s := strings.TrimSpace(string(head[:min(256, len(head))]))
	lower := strings.ToLower(s)
	return strings.HasPrefix(s, "@Headers=") ||
		strings.HasPrefix(lower, "<!doctype html") ||
		strings.HasPrefix(lower, "<html")
}

// singleLineHTTPURL returns s when a spider proxy answers a playlist request
// with a single plain-text http(s) URL instead of a 302 redirect.
func singleLineHTTPURL(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return s
}

// ExposeProxy exposes an HTTP(S) media stream through the local loopback proxy
// so external players (IINA, mpv, PotPlayer, VLC) can play header-protected
// streams without needing player-specific header CLI flags. The stream's
// bytes go through as they are: only its headers are added and Range passed
// on. Call release when the route is no longer needed.
func ExposeProxy(ctx context.Context, source string, opts StreamOptions, vod bool) (string, func(), error) {
	opts.passthrough = true
	return localProxy.registerOptions(ctx, source, opts, vod)
}

// ExposeLANProxy works like ExposeProxy but binds a LAN-reachable listener and
// rewrites playlist URLs using the local IP facing targetHost so LAN DLNA
// renderers can fetch the stream.
func ExposeLANProxy(ctx context.Context, source string, opts StreamOptions, vod bool, targetHost string) (string, func(), error) {
	ip, err := lanIPFor(targetHost)
	if err != nil {
		return "", nil, err
	}
	opts.passthrough = true
	return lanProxy.registerAt(ctx, ip, source, opts, vod)
}

// lanIPFor returns this machine's IPv4 address on the route to targetHost (a
// host or host:port; "" means the SSDP multicast group). Dialing UDP sends
// nothing, it only picks the route.
func lanIPFor(targetHost string) (string, error) {
	host := strings.TrimSpace(targetHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		host = "239.255.255.250"
	}
	conn, err := net.Dial("udp", net.JoinHostPort(host, "1900"))
	if err != nil {
		return "", fmt.Errorf("media: no route to %s: %w", host, err)
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).IP.To4()
	if ip == nil {
		return "", fmt.Errorf("media: no IPv4 address on the route to %s", host)
	}
	return ip.String(), nil
}

// register exposes an HTTP(S) media stream through a loopback URL that injects
// the required headers and rewrites HLS playlists without touching disk.
// A lightweight preflight check validates reachability and fails fast on 4xx/5xx.
func (p *streamProxy) register(ctx context.Context, source string, headers map[string]string, vod bool) (string, func(), error) {
	return p.registerOptions(ctx, source, StreamOptions{Headers: headers}, vod)
}

func (p *streamProxy) registerOptions(ctx context.Context, source string, opts StreamOptions, vod bool) (string, func(), error) {
	return p.registerAt(ctx, "", source, opts, vod)
}

// registerAt registers a route whose URLs, its playlists' included, name the
// proxy as host (an IP the player reaches it at) instead of its listen
// address; "" keeps the listen address.
func (p *streamProxy) registerAt(ctx context.Context, host, source string, opts StreamOptions, vod bool) (string, func(), error) {
	if len(opts.DecryptKey) != 0 && len(opts.DecryptKey) != 16 {
		return "", nil, errors.New("media: decrypt key must be 16 bytes")
	}
	hdrs, err := validateHTTPHeaders(opts.Headers)
	if err != nil {
		return "", nil, err
	}
	var sourceHost string
	var sourcePrivate bool
	if opts.DASH == nil && opts.SABR == nil {
		u, err := url.Parse(source)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", nil, errors.New("media: unsupported stream URL")
		}
		sourceHost = strings.ToLower(u.Hostname())
		sourcePrivate = isPrivateOrLocalHost(sourceHost)
	}
	if err := p.ensureStarted(); err != nil {
		return "", nil, err
	}
	addr := p.addr
	if host != "" {
		_, port, _ := net.SplitHostPort(p.addr)
		addr = net.JoinHostPort(host, port)
	}
	token, err := newRouteToken()
	if err != nil {
		return "", nil, err
	}
	var signKey [32]byte
	if _, err := rand.Read(signKey[:]); err != nil {
		return "", nil, err
	}

	client := p.client
	if opts.Client != nil {
		client = opts.Client
	}
	routeCtx, routeCancel := context.WithCancel(context.Background())
	route := &proxyRoute{
		addr:          addr,
		source:        source,
		sourceHost:    sourceHost,
		sourcePrivate: sourcePrivate,
		signKey:       signKey,
		headers:       hdrs,
		client:        client,
		filterAds:     opts.FilterAds && vod,
		passthrough:   opts.passthrough,
		ctx:           routeCtx,
		cancel:        routeCancel,

		segmentAudio: opts.onSegmentAudio,
	}
	if opts.SplitAudio && vod && splitAudioSupported && !opts.passthrough && len(opts.DecryptKey) == 0 {
		route.split = &hlsSplit{ctx: routeCtx}
	}

	if opts.DASH != nil {
		probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
		defer probeCancel()
		dp, derr := newDASHPlan(probeCtx, client, opts.DASH, hdrs)
		if derr != nil {
			routeCancel()
			return "", nil, derr
		}
		route.dash = dp
		p.mu.Lock()
		p.routes[token] = route
		p.mu.Unlock()

		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				delete(p.routes, token)
				p.mu.Unlock()
				routeCancel()
			})
		}
		return fmt.Sprintf("http://%s/s/%s/stream.m3u8", addr, token), release, nil
	}

	if opts.SABR != nil {
		// No deadline over the whole: before a video starts YouTube may hold it
		// back as long as the ad it would have shown, 24 s and more (measured
		// 2026-11-30), and each request has its own timeouts.
		sp, serr := newSABRPlan(ctx, routeCtx, client, opts.SABR, hdrs)
		if serr != nil {
			routeCancel()
			return "", nil, serr
		}
		route.sabr = sp
		if opts.SABR.Live {
			go sp.followLive(routeCtx)
		}
		p.mu.Lock()
		p.routes[token] = route
		p.mu.Unlock()

		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				delete(p.routes, token)
				p.mu.Unlock()
				routeCancel()
			})
		}
		return fmt.Sprintf("http://%s/s/%s/stream.m3u8", addr, token), release, nil
	}

	fallbackExt := ".mp4"
	if !vod {
		fallbackExt = ".m3u8"
	}
	ext := urlExt(source, fallbackExt)

	if len(opts.DecryptKey) == 16 {
		keyCopy := append([]byte(nil), opts.DecryptKey...)
		probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
		defer probeCancel()
		plan, perr := newCENCPlan(probeCtx, client, source, hdrs, keyCopy)
		if perr != nil {
			routeCancel()
			return "", nil, perr
		}
		route.plan = plan
		if ext == ".m3u8" || ext == "" {
			ext = ".mp4"
		}
	} else if !(opts.SkipPreflight && route.passthrough && vod && ext != ".m3u8" && ext != ".mpd") {
		// Preflight check: verify the stream is reachable before starting the native
		// player, and cache the initial HLS playlist so the player's first GET is free.
		probeCtx, probeCancel := context.WithTimeout(ctx, 8*time.Second)
		defer probeCancel()
		// The request lives with the route, so that a VOD's body can outlast
		// the preflight (headRest); until detached, the probe's deadline ends it.
		reqCtx, reqCancel := context.WithCancel(routeCtx)
		detach := context.AfterFunc(probeCtx, reqCancel)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, source, nil)
		if err != nil {
			routeCancel()
			return "", nil, err
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		wantManifest := ext == ".m3u8" || ext == ".mpd"
		// Native live playback sniffs this response and keeps reading it
		// after detecting TS or FLV. A one-byte range prevents both.
		if !wantManifest {
			if vod {
				req.Header.Set("Range", "bytes=0-")
			} else if route.passthrough {
				req.Header.Set("Range", "bytes=0-0")
			}
		}
		resp, err := fetch(client, req)
		if err != nil {
			routeCancel()
			return "", nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			routeCancel()
			return "", nil, fmt.Errorf("media: HTTP %d", resp.StatusCode)
		}
		if !route.passthrough {
			// An FLV, live or not, whatever its address says, which only
			// its first bytes tell.
			br := bufio.NewReaderSize(resp.Body, 64<<10)
			resp.Body = struct {
				io.Reader
				io.Closer
			}{br, resp.Body}
			if sig, _ := br.Peek(9); isFLVHeader(sig) {
				plan, ferr := newFLVPlan(probeCtx, routeCtx, client, source, hdrs, resp, vod, detach)
				if ferr != nil {
					routeCancel()
					return "", nil, ferr
				}
				route.flv = plan
				ext = ".m3u8"
			} else if !vod {
				// A live MPEG-TS, which plays only cut into HLS, as a live
				// FLV does (#30). Peek returns what there is of a shorter
				// body, as a playlist's.
				if sig, _ := br.Peek(3 * tsPacketSize); isTSStart(sig) {
					plan, terr := newTSLivePlan(probeCtx, routeCtx, client, source, hdrs, resp, detach, opts.mfRawMP2)
					if terr != nil {
						routeCancel()
						return "", nil, terr
					}
					route.flv = plan
					ext = ".m3u8"
				}
			}
		}
		ct := resp.Header.Get("Content-Type")
		if route.flv != nil {
			// newFLVPlan has the body.
		} else if isDASHManifestResponse(resp.Request.URL.String(), ct) {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
			resp.Body.Close()
			if rerr != nil {
				routeCancel()
				return "", nil, rerr
			}
			if len(body) > maxPlaylistBytes {
				routeCancel()
				return "", nil, errors.New("media: DASH manifest too large")
			}
			dashSrc, perr := parseMPD(body, resp.Request.URL)
			if perr != nil {
				routeCancel()
				return "", nil, perr
			}
			dashCtx, dashCancel := context.WithTimeout(ctx, 15*time.Second)
			dp, derr := newDASHPlan(dashCtx, client, dashSrc, hdrs)
			dashCancel()
			if derr != nil {
				routeCancel()
				return "", nil, derr
			}
			route.dash = dp
			ext = ".m3u8"
		} else if isPlaylistResponse(resp.Request.URL.String(), ct) {
			ext = ".m3u8"
			playlistURL := resp.Request.URL
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
			resp.Body.Close()
			if rerr != nil {
				routeCancel()
				return "", nil, rerr
			}
			if len(body) > maxPlaylistBytes {
				routeCancel()
				return "", nil, errors.New("media: playlist too large")
			}
			trimmed := strings.TrimSpace(string(body))
			if !strings.HasPrefix(trimmed, "#EXTM3U") {
				if nextURL := singleLineHTTPURL(trimmed); nextURL != "" {
					req2, err2 := http.NewRequestWithContext(probeCtx, http.MethodGet, nextURL, nil)
					if err2 == nil {
						for k, v := range hdrs {
							req2.Header.Set(k, v)
						}
						if resp2, err2 := fetch(client, req2); err2 == nil {
							if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
								if body2, rerr2 := io.ReadAll(io.LimitReader(resp2.Body, maxPlaylistBytes+1)); rerr2 == nil && len(body2) <= maxPlaylistBytes {
									body = body2
									trimmed = strings.TrimSpace(string(body2))
									playlistURL = resp2.Request.URL
									route.source = resp2.Request.URL.String()
								}
							}
							resp2.Body.Close()
						}
					}
				}
			}
			if !strings.HasPrefix(trimmed, "#EXTM3U") {
				routeCancel()
				return "", nil, errors.New("media: invalid HLS playlist")
			}
			playlistText := string(body)
			if route.filterAds {
				playlistText, _ = filterM3U8Ads(playlistText)
			}
			if route.split != nil {
				playlistText = route.split.master(playlistText)
				route.split.observe(playlistText, playlistURL)
			}
			rewritten := route.rewritePlaylist(probeCtx, playlistText, playlistURL, addr, token)
			route.cachedBody = []byte(rewritten)
			route.cachedType = "application/vnd.apple.mpegurl"
			route.cachedAt = time.Now()
		} else if vod && !wantManifest {
			if urlExt(source, "") == "" && (strings.Contains(strings.ToLower(ct), "audio/mpeg") || queryNamesMP3(source)) {
				ext = ".mp3"
			}
			noHeadCache := opts.SourceReader || os.Getenv("MYDOUYIN_NO_HEAD_CACHE") == "1"
			tryMP4Split := opts.SplitMP4Audio && splitAudioSupported && ext == ".mp4" && !route.passthrough && !noHeadCache &&
				resp.StatusCode == http.StatusPartialContent && wholeResponse(resp) && resp.Header.Get("Content-Encoding") == ""
			if resp.StatusCode == http.StatusPartialContent {
				total, hasTotal := parseContentRangeTotal(resp.Header.Get("Content-Range"))
				head, rerr := io.ReadAll(io.LimitReader(resp.Body, vodHeadCacheSize))
				if rerr == nil && len(head) > 0 && hasTotal && total > 0 {
					if tryMP4Split {
						_, head = mp4ProgressiveMoov(head, uint64(total), resp.Body)
					}
					route.headData = head
					route.headTotal = total
					route.headType = ct
					route.headETag = resp.Header.Get("ETag")
					route.headMod = resp.Header.Get("Last-Modified")
					route.headRanges = true
					// Follow any redirect target so subsequent tail reads hit the final CDN node directly.
					if finalURL := resp.Request.URL.String(); finalURL != "" {
						route.source = finalURL
					}
					if int64(len(head)) < total && wholeResponse(resp) && detach() {
						route.headRest = resp.Body
					}
				}
				if route.headRest == nil {
					resp.Body.Close()
				}
			} else if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength <= vodHeadCacheSize {
				head, rerr := io.ReadAll(io.LimitReader(resp.Body, vodHeadCacheSize))
				resp.Body.Close()
				if rerr == nil && int64(len(head)) == resp.ContentLength {
					route.headData = head
					route.headTotal = resp.ContentLength
					route.headType = ct
					route.headETag = resp.Header.Get("ETag")
					route.headMod = resp.Header.Get("Last-Modified")
					route.headRanges = strings.EqualFold(resp.Header.Get("Accept-Ranges"), "bytes")
				}
			} else {
				resp.Body.Close()
			}
			if isNonMediaTextHead(route.headType, route.headData) {
				route.dropHeadRest()
				routeCancel()
				return "", nil, errors.New("media: upstream returned non-media text instead of video")
			}
			if !route.passthrough && isMKVHeader(route.headData) {
				// A deadline of its own: a netdisk MKV's Tracks and Cues can
				// take more than what the preflight's has left.
				mkvCtx, mkvCancel := context.WithTimeout(ctx, mkvProbeTimeout)
				plan, merr := newMKVPlan(mkvCtx, routeCtx, client, route.source, hdrs, route.headData, route.headTotal)
				mkvCancel()
				if errors.Is(merr, ErrNeedsExternalPlayer) {
					route.dropHeadRest()
					routeCancel()
					return "", nil, merr
				}
				if merr == nil {
					route.mkvPlan = plan
					route.dropHeadRest()
					route.headData = nil
					route.headTotal = 0
					ext = ".m3u8"
				}
			}
			if route.mkvPlan == nil && rewriteHEV1 && !route.passthrough {
				patchHEV1InPlace(route.headData)
			}
			if noHeadCache {
				// The compatibility download needs one fresh, complete body.
				// The diagnostic switch also compares playback without the cache (#40).
				route.dropHeadRest()
				route.headData, route.headTotal = nil, 0
			}
			if tryMP4Split && route.mkvPlan == nil {
				route.mp4 = newMP4Split(route)
			}
			VideoDiagf("proxy preflight HTTP %d head=%d total=%d headRest=%v", resp.StatusCode, len(route.headData), route.headTotal, route.headRest != nil)
		} else {
			resp.Body.Close()
		}
		if route.headRest != nil {
			context.AfterFunc(routeCtx, route.dropHeadRest)
		}
	}

	if ext != ".m3u8" || route.flv != nil || route.mkvPlan != nil || route.plan != nil {
		route.split = nil
	}
	p.mu.Lock()
	p.routes[token] = route
	p.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.routes, token)
			p.mu.Unlock()
			routeCancel()
		})
	}
	return fmt.Sprintf("http://%s/s/%s/stream%s", addr, token, ext), release, nil
}

// routeOf returns the route proxyURL names, if it is still registered.
func (p *streamProxy) routeOf(proxyURL string) *proxyRoute {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil
	}
	token, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/s/"), "/")
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.routes[token]
}

func (p *streamProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Expected path: /s/<token>/<file>
	trimmed := strings.TrimPrefix(r.URL.Path, "/s/")
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 || trimmed == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	token := trimmed[:slash]
	leaf := trimmed[slash+1:]

	p.mu.RLock()
	route := p.routes[token]
	p.mu.RUnlock()
	if route == nil {
		http.NotFound(w, r)
		return
	}
	if route.dash != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.dash.serve(reqCtx, w, r, leaf)
		return
	}
	if route.sabr != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.sabr.serve(reqCtx, w, r, leaf)
		return
	}
	if route.mkvPlan != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.mkvPlan.serve(reqCtx, w, r, leaf)
		return
	}
	if route.flv != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.flv.serve(reqCtx, w, r, leaf)
		return
	}

	if route.mp4 != nil && route.mp4.serve(w, r, leaf) {
		return
	}
	if leaf == "audio.ts" && route.split != nil {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(route.ctx, cancel)
		defer stop()
		route.serveSplitAudio(reqCtx, w, r)
		return
	}

	if leaf == "init.mp4" {
		route.mu.Lock()
		hevc := route.hevcRemux
		route.mu.Unlock()
		if hevc == nil || len(hevc.initMP4) == 0 {
			http.NotFound(w, r)
			return
		}
		serveBytesWithRange(w, r, "video/mp4", hevc.initMP4)
		return
	}

	var remuxPlan *tsFMP4Plan
	if leaf == "seg.m4s" {
		route.mu.Lock()
		remuxPlan = route.hevcRemux
		route.mu.Unlock()
	}

	var target string
	isRoot := strings.HasPrefix(leaf, "stream")
	if isRoot {
		if route.plan != nil {
			reqCtx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(route.ctx, cancel)
			defer stop()
			route.plan.serve(reqCtx, w, r)
			return
		}
		if len(route.headData) > 0 && route.headTotal > 0 && (route.mp4 == nil || !route.mp4.failed.Load()) {
			if p.serveCachedHead(w, r, route) {
				return
			}
		}
		VideoDiagf("proxy %s range=%q cachedHead=false", r.Method, r.Header.Get("Range"))
		target = route.source
		if r.Method == http.MethodGet {
			route.mu.Lock()
			body, ct, at := route.cachedBody, route.cachedType, route.cachedAt
			route.cachedBody = nil
			route.mu.Unlock()
			if len(body) > 0 && time.Since(at) < 5*time.Second {
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
				return
			}
		}
	} else {
		enc := r.URL.Query().Get("u")
		raw, err := base64.RawURLEncoding.DecodeString(enc)
		if err != nil {
			http.Error(w, "bad target", http.StatusBadRequest)
			return
		}
		target = string(raw)
		if !route.verifyTarget(target, r.URL.Query().Get("s")) {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
	}

	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "forbidden scheme", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(leaf, "stream") && !route.allowSubTarget(u) {
		http.Error(w, "forbidden target", http.StatusForbidden)
		return
	}

	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()

	if route.split != nil && route.split.current() == splitOn && r.Method == http.MethodGet && leaf == "seg.ts" {
		// The picture alone, cut from the segment audio.ts plays the sound of.
		ts, err := route.split.segment(target, route.fetchTS)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if route.split.accept(ts) && r.Header.Get(subtitleAudioHeader) == "" {
			ts = stripTS(ts, false)
		}
		serveBytesWithRange(w, r, "video/mp2t", ts)
		return
	}

	if remuxPlan != nil {
		// Fetch the full upstream MPEG-TS segment and remux into fMP4 (moof+mdat).
		upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		route.applyHeaders(upReq.Header, upReq.URL)
		resp, err := fetch(route.client, upReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			http.Error(w, fmt.Sprintf("upstream HTTP %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		tsBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxTSSegmentSize+1))
		if err != nil || len(tsBytes) > maxTSSegmentSize {
			http.Error(w, "segment read failed", http.StatusBadGateway)
			return
		}
		seqIdx, _ := strconv.Atoi(r.URL.Query().Get("seq"))
		if seqIdx < 0 {
			seqIdx = 0
		}
		route.sampleSegmentAudio(tsBytes, "ts")
		fmp4, err := remuxTSToFMP4(tsBytes, uint32(seqIdx+1), remuxPlan)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		serveBytesWithRange(w, r, "video/iso.segment", fmp4)
		return
	}

	method := r.Method
	if method != http.MethodHead {
		method = http.MethodGet
	}
	upReq, err := http.NewRequestWithContext(reqCtx, method, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	route.applyHeaders(upReq.Header, upReq.URL)
	for _, h := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
		if v := r.Header.Get(h); v != "" {
			upReq.Header.Set(h, v)
		}
	}

	resp, err := fetch(route.client, upReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	body := io.Reader(resp.Body)
	if method == http.MethodGet && leaf == "seg.ts" && wholeResponse(resp) {
		br := bufio.NewReaderSize(resp.Body, tsDisguisePeek)
		head, _ := br.Peek(tsDisguisePeek)
		// Cloudflare in front of such a CDN at times gzips the segment
		// even for a Range request that did not ask for it (2026-12-01).
		gz := bytes.HasPrefix(head, []byte{0x1f, 0x8b, 0x08})
		if off := tsStart(head); gz || off > 0 || (off == 0 && strings.HasPrefix(strings.ToLower(ct), "image/")) {
			// MPEG-TS behind a fake image header: the player would take it
			// for a picture. Serve the bare TS, sized, for the player's own
			// Range (Media Foundation asks for "bytes=0-").
			data, err := io.ReadAll(io.LimitReader(br, maxTSSegmentSize+1))
			if err == nil && gz {
				var zr *gzip.Reader
				if zr, err = gzip.NewReader(bytes.NewReader(data)); err == nil {
					data, err = io.ReadAll(io.LimitReader(zr, maxTSSegmentSize+1))
					off = tsStart(data[:min(len(data), tsDisguisePeek)])
				}
			}
			if err != nil || len(data) > maxTSSegmentSize {
				http.Error(w, "segment read failed", http.StatusBadGateway)
				return
			}
			if off < 0 {
				serveBytesWithRange(w, r, ct, data)
				return
			}
			route.sampleSegmentAudio(data[off:], "ts")
			serveBytesWithRange(w, r, "video/mp2t", data[off:])
			return
		}
		body = br
	}
	if kind := segmentAudioKind(leaf); kind != "" && method == http.MethodGet && wholeResponse(resp) && route.claimSegmentAudio() {
		body = &segmentTee{r: body, buf: make([]byte, 0, segmentAudioMax), kind: kind, done: route.segmentAudio}
	}
	if method == http.MethodGet && resp.StatusCode >= 200 && resp.StatusCode < 300 && isPlaylistResponse(resp.Request.URL.String(), ct) {
		body, rerr := io.ReadAll(io.LimitReader(body, maxPlaylistBytes+1))
		if rerr != nil || len(body) > maxPlaylistBytes {
			http.Error(w, "playlist read failed", http.StatusBadGateway)
			return
		}
		playlistText := string(body)
		if route.filterAds {
			playlistText, _ = filterM3U8Ads(playlistText)
		}
		if route.split != nil {
			playlistText = route.split.master(playlistText)
			route.split.observe(playlistText, resp.Request.URL)
		}
		rewritten := route.rewritePlaylist(reqCtx, playlistText, resp.Request.URL, route.addr, token)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rewritten)
		return
	}

	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	if method == http.MethodGet {
		if route.renamesHEV1(r.URL.Path, ct) {
			pw := &hev1PatchWriter{dst: w}
			_, _ = io.Copy(pw, body)
			_ = pw.Flush()
			return
		}
		_, _ = io.Copy(w, body)
	}
}

func segmentAudioKind(leaf string) string {
	switch leaf {
	case "seg.ts":
		return "ts"
	case "seg.aac":
		return "adts"
	}
	return ""
}

// claimSegmentAudio reports whether a segment served now should go to
// segmentAudio: at most one every segmentAudioEvery.
func (route *proxyRoute) claimSegmentAudio() bool {
	if route.segmentAudio == nil {
		return false
	}
	now := time.Now().UnixNano()
	last := route.segmentAudioAt.Load()
	return now-last >= int64(segmentAudioEvery) && route.segmentAudioAt.CompareAndSwap(last, now)
}

// sampleSegmentAudio hands a copy of data's head to segmentAudio when one
// is due, without waiting for it.
func (route *proxyRoute) sampleSegmentAudio(data []byte, kind string) {
	if route.claimSegmentAudio() {
		go route.segmentAudio(append([]byte(nil), data[:min(len(data), segmentAudioMax)]...), kind)
	}
}

// segmentTee copies the first cap(buf) bytes read through it and hands them
// to done, on a goroutine of its own, once it has them or the body ends.
type segmentTee struct {
	r    io.Reader
	buf  []byte
	kind string
	done func([]byte, string)
}

func (t *segmentTee) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if t.buf != nil {
		t.buf = append(t.buf, p[:min(n, cap(t.buf)-len(t.buf))]...)
		if len(t.buf) == cap(t.buf) || err != nil {
			go t.done(t.buf, t.kind)
			t.buf = nil
		}
	}
	return n, err
}

// tsDisguisePeek is how far into an HLS segment a fake image header may run.
const tsDisguisePeek = 64 << 10

// wholeResponse reports that resp carries the whole file: a 200, or a 206
// whose range runs from its first byte to its last.
func wholeResponse(resp *http.Response) bool {
	if resp.StatusCode == http.StatusOK {
		return true
	}
	if resp.StatusCode != http.StatusPartialContent {
		return false
	}
	var first, last, total int64
	n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &total)
	return n == 3 && first == 0 && last == total-1
}

// tsStart finds where MPEG-TS begins in a segment some sites disguise as a
// JPEG or PNG by prepending an image: three packets in a row must start
// with the sync byte. It returns -1 when the data is not TS.
func tsStart(data []byte) int {
	for i := 0; i+2*tsPacketSize < len(data); i++ {
		if data[i] == 0x47 && data[i+tsPacketSize] == 0x47 && data[i+2*tsPacketSize] == 0x47 {
			return i
		}
	}
	return -1
}

func isMP4Content(urlPath, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mp4") || strings.Contains(ct, "quicktime") || ct == "" || ct == "application/octet-stream" {
		return true
	}
	ext := strings.ToLower(path.Ext(urlPath))
	return ext == ".mp4" || ext == ".m4v" || ext == ".mov"
}

// rewriteHEV1 renames HEVC sample entries for AVFoundation, which
// hardware-decodes hvc1/dvh1 but not the hev1/dvhe FFmpeg writes by default.
var rewriteHEV1 = runtime.GOOS == "darwin"

// renamesHEV1 reports whether a response of this route is renamed on its way.
func (route *proxyRoute) renamesHEV1(urlPath, contentType string) bool {
	return rewriteHEV1 && !route.passthrough && isMP4Content(urlPath, contentType)
}

// sampleEntryRenames maps the HEVC sample entries that may carry parameter
// sets in band to the ones that keep them in the sample entry.
var sampleEntryRenames = map[string]string{"hev1": "hvc1", "dvhe": "dvh1"}

const (
	stsdHead       = 12 // "stsd" + version/flags + entry_count
	maxStsdEntries = 16
	maxSampleEntry = 64 << 10
)

// patchHEV1InPlace renames, in every stsd box of buf, each of its
// entry_count sample entries that is hev1 to hvc1 and dvhe to dvh1. It
// returns how much of buf it is done with: past that lies an stsd whose
// entries run on beyond buf, or the start of one buf cuts short, which a
// streaming caller holds back for the bytes that follow.
func patchHEV1InPlace(buf []byte) (done int) {
	done = max(0, len(buf)-3)
	for from := 0; ; {
		k := bytes.Index(buf[from:], []byte("stsd"))
		if k < 0 {
			return done
		}
		i := from + k
		from = i + 4
		if i+stsdHead > len(buf) {
			return min(done, i)
		}
		if binary.BigEndian.Uint32(buf[i+4:]) != 0 {
			continue
		}
		count := binary.BigEndian.Uint32(buf[i+8:])
		if count == 0 || count > maxStsdEntries {
			continue
		}
		off := i + stsdHead
		for range count {
			if off+8 > len(buf) {
				return min(done, i)
			}
			size := binary.BigEndian.Uint32(buf[off:])
			if size < 8 || size > maxSampleEntry {
				break
			}
			if to, ok := sampleEntryRenames[string(buf[off+4:off+8])]; ok {
				copy(buf[off+4:off+8], to)
			}
			off += int(size)
		}
	}
}

// hev1PatchWriter streams bytes to dst through patchHEV1InPlace, holding
// back an stsd until all its sample entries have arrived.
type hev1PatchWriter struct {
	dst io.Writer
	buf []byte
}

func (p *hev1PatchWriter) Write(b []byte) (int, error) {
	p.buf = append(p.buf, b...)
	done := patchHEV1InPlace(p.buf)
	if done == 0 {
		return len(b), nil
	}
	if _, err := p.dst.Write(p.buf[:done]); err != nil {
		return 0, err
	}
	p.buf = append(p.buf[:0], p.buf[done:]...)
	return len(b), nil
}

func (p *hev1PatchWriter) Flush() error {
	if len(p.buf) == 0 {
		return nil
	}
	_, err := p.dst.Write(p.buf)
	p.buf = p.buf[:0]
	return err
}

// serveCachedHead serves HEAD and initial Range/GET requests directly from the
// preflight head buffer in RAM, seamlessly streaming any uncached tail from
// upstream when a request starts inside the buffer and extends beyond it.
func (p *streamProxy) serveCachedHead(w http.ResponseWriter, r *http.Request, route *proxyRoute) (served bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	// MYDOUYIN_VIDEO_DIAG: when the bytes past the head came, and from where.
	t0 := time.Now()
	restState := "none"
	var headWrite, tailFirst time.Duration
	var fromRest, fromFallback int64
	if VideoDiag() {
		defer func() {
			if served {
				VideoDiagf("proxy %s range=%q cachedHead=true headRest=%s headWriteMs=%d tailFirstByteMs=%d bytesFromHeadRest=%d bytesFromFallback=%d",
					r.Method, r.Header.Get("Range"), restState, headWrite.Milliseconds(), tailFirst.Milliseconds(), fromRest, fromFallback)
			}
		}()
	}
	// Let conditional requests pass through to upstream.
	if r.Header.Get("If-Range") != "" || r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
		return false
	}
	total := route.headTotal
	headLen := int64(len(route.headData))
	start, end, partial, ok := parseSingleByteRange(r.Header.Get("Range"), total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return true
	}
	writeMeta := func(reqLen int64) {
		if route.headType != "" {
			w.Header().Set("Content-Type", route.headType)
		}
		if route.headRanges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		if route.headETag != "" {
			w.Header().Set("ETag", route.headETag)
		}
		if route.headMod != "" {
			w.Header().Set("Last-Modified", route.headMod)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(reqLen, 10))
		w.Header().Set("Cache-Control", "no-store")
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}
	if r.Method == http.MethodHead {
		writeMeta(end - start + 1)
		return true
	}
	if start >= headLen {
		return false
	}
	reqLen := end - start + 1
	if end < headLen {
		writeMeta(reqLen)
		_, _ = w.Write(route.headData[start : end+1])
		return true
	}
	if !route.headRanges {
		return false
	}
	// Stream cached head bytes immediately (0 ms TTFB), then the tail: the
	// preflight's connection where it still runs on, else a request of its own.
	// A moov at the end of the file has its stsd in the tail, so the head
	// goes through the renamer too: an stsd may straddle the two.
	writeMeta(reqLen)
	out := io.Writer(w)
	if route.renamesHEV1(r.URL.Path, route.headType) {
		pw := &hev1PatchWriter{dst: w}
		defer pw.Flush()
		out = pw
	}
	if _, err := out.Write(route.headData[start:headLen]); err != nil {
		return true
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	headWrite = time.Since(t0)
	pos := headLen
	if rest := route.takeHeadRest(); rest != nil {
		restState, tailFirst = "used", time.Since(t0)
		n, _ := io.CopyN(out, rest, end-pos+1)
		rest.Close()
		pos += n
		fromRest = n
		// Short of end, the upstream dropped the connection while it
		// waited, or the player left: ask again from where it got to.
		if pos > end || r.Context().Err() != nil {
			return true
		}
		restState = "dropped"
	}
	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()

	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, route.source, nil)
	if err != nil {
		return true
	}
	for k, v := range route.headers {
		upReq.Header.Set(k, v)
	}
	upReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", pos, end))
	resp, err := fetch(route.client, upReq)
	if err != nil {
		return true
	}
	defer resp.Body.Close()
	tailFirst = time.Since(t0)
	if resp.StatusCode == http.StatusPartialContent {
		fromFallback, _ = io.CopyN(out, resp.Body, end-pos+1)
	} else if resp.StatusCode == http.StatusOK {
		if _, err := io.CopyN(io.Discard, resp.Body, pos); err == nil {
			fromFallback, _ = io.CopyN(out, resp.Body, end-pos+1)
		}
	}
	return true
}

func (r *proxyRoute) signTarget(rawURL string) string {
	mac := hmac.New(sha256.New, r.signKey[:])
	_, _ = mac.Write([]byte(rawURL))
	sum := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func (r *proxyRoute) verifyTarget(rawURL, sig string) bool {
	if rawURL == "" || sig == "" {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(r.signTarget(rawURL)))
}

func isPrivateOrLocalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func (r *proxyRoute) allowSubTarget(u *url.URL) bool {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	if !r.sourcePrivate && isPrivateOrLocalHost(u.Hostname()) {
		return false
	}
	return true
}

func isSensitiveHeader(name string) bool {
	return strings.EqualFold(name, "Authorization") ||
		strings.EqualFold(name, "Cookie") ||
		strings.EqualFold(name, "Proxy-Authorization")
}

func (r *proxyRoute) applyHeaders(dst http.Header, target *url.URL) {
	sameHost := target != nil && r.sourceHost != "" && strings.EqualFold(target.Hostname(), r.sourceHost)
	for k, v := range r.headers {
		if !sameHost && isSensitiveHeader(k) {
			continue
		}
		dst.Set(k, v)
	}
}

func (r *proxyRoute) rewriteM3U8(body string, base *url.URL, proxyAddr, token string) string {
	// One MAC and scratch for the whole playlist: a VOD's runs to thousands of lines.
	mac := hmac.New(sha256.New, r.signKey[:])
	var raw64, enc64, sum []byte
	writeURL := func(dst *strings.Builder, raw string) {
		ref, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			dst.WriteString(raw)
			return
		}
		abs := base.ResolveReference(ref)
		if !r.allowSubTarget(abs) {
			dst.WriteString(raw)
			return
		}
		raw64 = append(raw64[:0], abs.String()...)
		mac.Reset()
		_, _ = mac.Write(raw64)
		sum = mac.Sum(sum[:0])
		dst.WriteString("http://")
		dst.WriteString(proxyAddr)
		dst.WriteString("/s/")
		dst.WriteString(token)
		dst.WriteString("/seg")
		dst.WriteString(pathExt(abs.Path, ".ts"))
		dst.WriteString("?u=")
		enc64 = base64.RawURLEncoding.AppendEncode(enc64[:0], raw64)
		dst.Write(enc64)
		dst.WriteString("&s=")
		enc64 = base64.RawURLEncoding.AppendEncode(enc64[:0], sum[:16])
		dst.Write(enc64)
	}

	var out strings.Builder
	// A segment's line grows to its absolute address in base64 and more.
	out.Grow(3*len(body) + 256)
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			out.WriteByte('\n')
		case strings.HasPrefix(trimmed, "#"):
			if strings.Contains(line, `URI="`) {
				line = m3u8URIAttr.ReplaceAllStringFunc(line, func(m string) string {
					var b strings.Builder
					b.WriteString(`URI="`)
					writeURL(&b, m[5:len(m)-1])
					b.WriteByte('"')
					return b.String()
				})
			}
			out.WriteString(line)
			out.WriteByte('\n')
		default:
			writeURL(&out, trimmed)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// LoopbackAddr starts the loopback proxy if it is not running and returns
// the host:port it listens on, which the TV core reports as mediaBaseUrl.
func LoopbackAddr() (string, error) {
	if err := localProxy.ensureStarted(); err != nil {
		return "", err
	}
	return localProxy.addr, nil
}
