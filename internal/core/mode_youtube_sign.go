package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"douyin/internal/yt"
)

// ytSigner is how YouTube playback gets signed on the TV: its n parameter
// solved from the player's base.js and a BotGuard WebPO token minted. The
// paired desktop does it first (its yt_web.go), else the OpenAPI host's local
// Node+JSDOM worker when available, else the TV's own WebView over the native
// bridge, else there is no way.
type ytSigner struct {
	e        *env
	runner   *ytNodeRunner
	node     *ytWebSigner
	headless *ytWebSigner
	web      *ytWebSigner
}

func newYTSigner(e *env, svc yt.Service) *ytSigner {
	s := &ytSigner{
		e:   e,
		web: &ytWebSigner{e: e, svc: svc},
	}
	if runner := discoverYTNodeRunner(); runner != nil {
		s.runner = runner
		s.node = &ytWebSigner{e: e, svc: svc, evalFn: runner.Eval}
	}
	if e.exposeMediaHTTP {
		if hp := e.headlessPool(); hp != nil && hp.available() {
			s.headless = &ytWebSigner{
				e:   e,
				svc: svc,
				evalFn: func(ctx context.Context, js string) ([]byte, error) {
					proxyURL := strings.TrimSpace(e.settings.Get().ProxyURL)
					r, err := hp.get(e.profileDirFor("youtube"), "youtube", proxyURL).run(ctx, "eval", ytSignPage, js)
					return r.Value, err
				},
			}
		}
	}
	return s
}

func (s *ytSigner) canBridge() bool {
	return !s.e.exposeMediaHTTP && s.e.bridge.Connected()
}

func (s *ytSigner) Close() {
	if s != nil && s.runner != nil {
		s.runner.Close()
	}
}

func errNoYTSigner() *Error {
	return ErrNeedCompanion("YouTube 播放需要网页签名：请在电脑上打开 MyDouyin 的「客厅伴侣服务」并配对，或使用带 WebView 的电视系统后重试")
}

// prepare gives ws's SABR URL with its n solved and a poToken for its video.
func (s *ytSigner) prepare(ctx context.Context, ws *yt.WatchSession) (string, []byte, error) {
	if o := s.e.companion(); o != nil {
		r, err := o.YTPrepare(ctx, YTPrepare{VideoID: ws.VideoID, ServerABRURL: ws.ServerABRURL, PlayerJSURL: ws.PlayerJSURL})
		if err == nil {
			u := r.SolvedURL
			if u == "" {
				u = ws.ServerABRURL
			}
			return u, r.PoToken, nil
		}
		if s.node == nil && s.headless == nil && !s.canBridge() {
			return "", nil, err
		}
	}
	if s.node != nil {
		u, po, err := s.node.prepare(ctx, ws)
		if err == nil || (s.headless == nil && !s.canBridge()) {
			return u, po, err
		}
	}
	if s.headless != nil {
		u, po, err := s.headless.prepare(ctx, ws)
		if err == nil || !s.canBridge() {
			return u, po, err
		}
	}
	if s.canBridge() {
		return s.web.prepare(ctx, ws)
	}
	return "", nil, errNoYTSigner()
}

// mintPo mints a fresh poToken for videoID (SABR asks again as one expires).
func (s *ytSigner) mintPo(ctx context.Context, videoID string) ([]byte, error) {
	if o := s.e.companion(); o != nil {
		r, err := o.YTPrepare(ctx, YTPrepare{VideoID: videoID})
		if err == nil && len(r.PoToken) > 0 {
			return r.PoToken, nil
		}
		if err == nil {
			err = errors.New("伴侣没有返回播放凭据")
		}
		if s.node == nil && s.headless == nil && !s.canBridge() {
			return nil, err
		}
	}
	if s.node != nil {
		po, err := s.node.mintPo(ctx, videoID)
		if err == nil || (s.headless == nil && !s.canBridge()) {
			return po, err
		}
	}
	if s.headless != nil {
		po, err := s.headless.mintPo(ctx, videoID)
		if err == nil || !s.canBridge() {
			return po, err
		}
	}
	if s.canBridge() {
		return s.web.mintPo(ctx, videoID)
	}
	return nil, errNoYTSigner()
}

// solveN solves an n parameter a SABR redirect brings, by jsURL's player.
func (s *ytSigner) solveN(ctx context.Context, jsURL, origN string) (string, error) {
	if origN == "" || jsURL == "" {
		return origN, nil
	}
	if o := s.e.companion(); o != nil {
		r, err := o.YTPrepare(ctx, YTPrepare{PlayerJSURL: jsURL, OrigN: origN})
		if err == nil && r.SolvedN != "" {
			return r.SolvedN, nil
		}
		if err == nil {
			err = errors.New("伴侣没有解出 n 参数")
		}
		if s.node == nil && s.headless == nil && !s.canBridge() {
			return "", err
		}
	}
	if s.node != nil {
		n, err := s.node.solveN(ctx, jsURL, origN)
		if err == nil || (s.headless == nil && !s.canBridge()) {
			return n, err
		}
	}
	if s.headless != nil {
		n, err := s.headless.solveN(ctx, jsURL, origN)
		if err == nil || !s.canBridge() {
			return n, err
		}
	}
	if s.canBridge() {
		return s.web.solveN(ctx, jsURL, origN)
	}
	return "", errNoYTSigner()
}

// ytSignPage is the origin the TV's WebView signs in, as a blank page: the
// scripts it runs come from the core, which fetches them through its proxy.
const ytSignPage = "https://www.youtube.com/robots.txt"

// ytWebSigner runs yt_web.go's two workloads in the TV's WebView through
// bridgeEval: base.js compiled into window.__ytSolveN, and the BotGuard
// minter as window.__ytMintPo. The WebView keeps the page, and with it those
// functions, between evals at the same URL; a script that finds them gone
// says so (missing), and the signer loads them again. One sign at a time.
type ytWebSigner struct {
	e      *env
	svc    yt.Service
	evalFn func(ctx context.Context, js string) ([]byte, error)

	mu        sync.Mutex
	loadedJS  string    // the base.js __ytSolveN was compiled from
	minterExp time.Time // when __ytMintPo's integrity token runs out
	bgCh      *yt.BotGuardChallenge
	bgCfg     string
}

// errYTPageLost is a script finding the page's functions gone: reloaded.
var errYTPageLost = errors.New("签名页面已重新载入")

const ytWebSignTimeout = 45 * time.Second

func (w *ytWebSigner) prepare(ctx context.Context, ws *yt.WatchSession) (string, []byte, error) {
	if ws.ServerABRURL == "" {
		return "", nil, errors.New("缺少 SABR 流地址")
	}
	ctx, cancel := context.WithTimeout(ctx, ytWebSignTimeout)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	if ws.BgChallenge != nil {
		w.bgCh, w.bgCfg = ws.BgChallenge, ws.YTCfgRaw
	}
	u, err := url.Parse(ws.ServerABRURL)
	if err != nil {
		return "", nil, err
	}
	origN := u.Query().Get("n")
	jsURL := ws.PlayerJSURL
	if jsURL == "" {
		jsURL = w.loadedJS
	}
	needN := origN != "" && jsURL != ""
	var lastErr error
	for try := range 2 {
		if try > 0 { // the page lost its functions or solved nothing: build them again
			w.loadedJS, w.minterExp = "", time.Time{}
		}
		if needN {
			if err := w.loadSignerLocked(ctx, jsURL); err != nil {
				return "", nil, fmt.Errorf("解析播放参数失败：%w", err)
			}
		}
		if err := w.attestLocked(ctx); err != nil {
			return "", nil, fmt.Errorf("生成播放凭据失败：%w", err)
		}
		n, tok, err := w.solveAndMintLocked(ctx, origN, needN, ws.VideoID)
		switch {
		case err != nil:
			lastErr = err
		case needN && (n == "" || n == origN):
			lastErr = errors.New("求解 n 参数失败")
		default:
			if needN {
				q := u.Query()
				q.Set("n", n)
				u.RawQuery = q.Encode()
			}
			return u.String(), tok, nil
		}
	}
	return "", nil, lastErr
}

func (w *ytWebSigner) mintPo(ctx context.Context, videoID string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ytWebSignTimeout)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	var err error
	for try := range 2 {
		if try > 0 {
			w.minterExp = time.Time{}
		}
		if err = w.attestLocked(ctx); err != nil {
			return nil, err
		}
		var tok []byte
		if _, tok, err = w.solveAndMintLocked(ctx, "", false, videoID); err == nil {
			return tok, nil
		}
	}
	return nil, err
}

func (w *ytWebSigner) solveN(ctx context.Context, jsURL, origN string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ytWebSignTimeout)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	var err error
	for try := range 2 {
		if try > 0 {
			w.loadedJS = ""
		}
		if err = w.loadSignerLocked(ctx, jsURL); err != nil {
			return "", err
		}
		var out struct {
			N string `json:"n"`
		}
		args, _ := json.Marshal(origN)
		err = w.eval(ctx, `// yt-sign:n
if (typeof window.__ytSolveN !== "function") return { ok: false, missing: true };
try { return { ok: true, n: String(window.__ytSolveN(`+string(args)+`) || "") }; }
catch (e) { return { ok: false, err: String(e && e.message || e) }; }`, &out)
		if err == nil && out.N != "" {
			return out.N, nil
		}
		if err == nil {
			err = errors.New("求解 n 参数失败")
		}
	}
	return "", err
}

// eval runs js (an async function's body that returns {ok, err?, missing?,
// ...}) in the sign page and decodes its answer into out.
func (w *ytWebSigner) eval(ctx context.Context, js string, out any) error {
	var raw []byte
	var err error
	if w.evalFn != nil {
		raw, err = w.evalFn(ctx, js)
	} else {
		var r WebResult
		r, err = bridgeEval(ctx, w.e.bridge, ytSignPage, js, true)
		raw = r.Value
	}
	if err != nil {
		return err
	}
	var st struct {
		OK      bool   `json:"ok"`
		Err     string `json:"err"`
		Missing bool   `json:"missing"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("签名页面的回复看不懂：%w", err)
	}
	if st.Missing {
		return errYTPageLost
	}
	if !st.OK {
		return errors.New(st.Err)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// loadSignerLocked compiles jsURL's base.js into window.__ytSolveN unless
// it is the one loaded.
func (w *ytWebSigner) loadSignerLocked(ctx context.Context, jsURL string) error {
	if w.loadedJS == jsURL {
		return nil
	}
	code, err := w.fetchJS(ctx, jsURL)
	if err != nil {
		return fmt.Errorf("下载播放器脚本失败：%w", err)
	}
	signer, err := ytFindPlayerSigner(code)
	if err != nil {
		return err
	}
	body, err := ytUnwrapPlayerIIFE(code)
	if err != nil {
		return err
	}
	args, _ := json.Marshal(map[string]string{"body": body, "signer": signer.name, "setup": signer.setup})
	err = w.eval(ctx, `// yt-sign:load
const args = `+string(args)+`;
try {
	const sandboxFn = new Function(
		"var g = {}; var _yt_player = g;" +
		"var XMLHttpRequest = { prototype: {} };" +
		"var location = { hash:'', host:'www.youtube.com', hostname:'www.youtube.com', href:'https://www.youtube.com/watch?v=dQw4w9WgXcQ', origin:'https://www.youtube.com', pathname:'/watch', protocol:'https:', search:'?v=dQw4w9WgXcQ' };" +
		"var document = Object.create(null); var navigator = Object.create(null);" +
		"var _g = typeof globalThis !== 'undefined' ? globalThis : window;" +
		"var window = _g; var self = _g;" +
		"try { " + args.body + " } catch (e) {}" +
		"var fn = " + args.signer + ";" +
		"return function(nVal) {" +
		"  " + args.setup + " var u = fn('https://youtube.com/watch?v=dQw4w9WgXcQ', 's', undefined);" +
		"  u.set('n', nVal);" +
		"  var proto = Object.getPrototypeOf(u);" +
		"  var keys = Object.keys(proto).concat(Object.getOwnPropertyNames(proto));" +
		"  for (var i = 0; i < keys.length; i++) {" +
		"    var k = keys[i];" +
		"    if (['constructor','set','get','clone'].indexOf(k) === -1) { u[k](); break; }" +
		"  }" +
		"  return u.get('n');" +
		"};"
	);
	window.__ytSolveN = sandboxFn();
	return { ok: typeof window.__ytSolveN === "function", err: "签名函数没有生成" };
} catch (e) {
	return { ok: false, err: String(e && e.message || e) };
}`, nil)
	if err != nil {
		return fmt.Errorf("编译 base.js 签名器失败：%w", err)
	}
	w.loadedJS = jsURL
	if sts := yt.ExtractSTS(code); sts > 0 {
		w.svc.SetSigning(jsURL, sts)
	}
	return nil
}

// attestLocked readies window.__ytMintPo unless its token is still good:
// BotGuard's snapshot in the page, its integrity token from YouTube in Go.
func (w *ytWebSigner) attestLocked(ctx context.Context) error {
	if time.Now().Before(w.minterExp) {
		return nil
	}
	ch := w.bgCh
	if ch == nil {
		var err error
		if ch, err = w.svc.WaaCreate(ctx); err != nil {
			return err
		}
	}
	interp := ch.InterpreterJS
	if interp == "" && ch.InterpreterURL != "" {
		var err error
		if interp, err = w.fetchJS(ctx, ch.InterpreterURL); err != nil {
			return fmt.Errorf("下载 BotGuard 脚本失败：%w", err)
		}
	}
	if interp == "" {
		return errors.New("BotGuard 脚本为空")
	}
	cfg := w.bgCfg
	if strings.TrimSpace(cfg) == "" {
		cfg = "{}"
	}
	args, _ := json.Marshal(map[string]string{"interpJS": interp, "program": ch.Program, "globalName": ch.GlobalName, "ytCfg": cfg})
	var snap struct {
		BGResp string `json:"bgResp"`
		UA     string `json:"ua"`
	}
	err := w.eval(ctx, `// yt-sign:snap
try {
	const args = `+string(args)+`;
	try { window.yt = { config_: JSON.parse(args.ytCfg) }; } catch (_e) {}
	if (!window[args.globalName]) (0, eval)(args.interpJS);
	const vm = window[args.globalName];
	if (!vm || typeof vm.a !== "function") throw new Error("BotGuard VM unavailable");
	let asyncSnap;
	const ready = new Promise((resolve) => {
		vm.a(args.program, (aSnap) => { asyncSnap = aSnap; resolve(); }, true, undefined, () => {}, [[], []], undefined, false, undefined);
	});
	await Promise.race([ready, new Promise((_, rej) => setTimeout(() => rej(new Error("BotGuard init timeout")), 6000))]);
	if (!asyncSnap) throw new Error("asyncSnapshotFunction missing");
	const signalOut = [];
	const bgResp = await new Promise((resolve, reject) => {
		const tm = setTimeout(() => reject(new Error("BotGuard snapshot timeout")), 6000);
		asyncSnap((r) => { clearTimeout(tm); resolve(r); }, [undefined, undefined, signalOut, undefined]);
	});
	window.__ytBgSignalOut = signalOut;
	return { ok: true, bgResp, ua: navigator.userAgent };
} catch (e) {
	return { ok: false, err: String(e && e.message || e) };
}`, &snap)
	if err != nil {
		return fmt.Errorf("BotGuard 快照失败：%w", err)
	}
	it, ttlSecs, err := w.svc.WaaGenerateIT(ctx, snap.BGResp, snap.UA)
	if err != nil {
		return err
	}
	itArg, _ := json.Marshal(it)
	err = w.eval(ctx, `// yt-sign:minter
try {
	const it = `+string(itArg)+`;
	const getMinter = window.__ytBgSignalOut && window.__ytBgSignalOut[0];
	if (typeof getMinter !== "function") return { ok: false, missing: true };
	let b64 = it.replace(/-/g, "+").replace(/_/g, "/");
	while (b64.length % 4) b64 += "=";
	const bin = atob(b64);
	const bytes = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
	const mintCb = await getMinter(bytes);
	if (typeof mintCb !== "function") throw new Error("mintCallback failed");
	window.__ytMintPo = async (binding) => {
		const out = await mintCb(new TextEncoder().encode(binding));
		let s = "";
		for (let i = 0; i < out.length; i++) s += String.fromCharCode(out[i]);
		return btoa(s).replace(/\+/g, "-").replace(/\//g, "_");
	};
	return { ok: true };
} catch (e) {
	return { ok: false, err: String(e && e.message || e) };
}`, nil)
	if err != nil {
		return fmt.Errorf("WebPO Minter 初始化失败：%w", err)
	}
	ttl := time.Duration(ttlSecs) * time.Second
	if ttl > 10*time.Minute {
		ttl -= 10 * time.Minute
	}
	w.minterExp = time.Now().Add(ttl)
	return nil
}

// solveAndMintLocked solves origN (when wantN) and mints a poToken for
// videoID with the functions the page holds.
func (w *ytWebSigner) solveAndMintLocked(ctx context.Context, origN string, wantN bool, videoID string) (string, []byte, error) {
	args, _ := json.Marshal(map[string]any{"origN": origN, "wantN": wantN, "videoID": videoID})
	var out struct {
		N   string `json:"n"`
		Tok string `json:"tok"`
	}
	err := w.eval(ctx, `// yt-sign:mint
try {
	const a = `+string(args)+`;
	if (typeof window.__ytMintPo !== "function" || (a.wantN && typeof window.__ytSolveN !== "function")) return { ok: false, missing: true };
	const n = a.wantN ? String(window.__ytSolveN(a.origN) || "") : "";
	const tok = await window.__ytMintPo(a.videoID);
	return { ok: true, n, tok };
} catch (e) {
	return { ok: false, err: String(e && e.message || e) };
}`, &out)
	if err != nil {
		return "", nil, err
	}
	if out.Tok == "" {
		return "", nil, errors.New("生成播放凭据失败：空的 poToken")
	}
	tok, err := ytDecodeWebSafeB64(out.Tok)
	if err != nil {
		return "", nil, fmt.Errorf("解码播放凭据失败：%w", err)
	}
	return out.N, tok, nil
}

// fetchJS reads a player or BotGuard script, from the cache when its URL is
// one YouTube never changes the content of.
func (w *ytWebSigner) fetchJS(ctx context.Context, rawURL string) (string, error) {
	immutable := strings.Contains(rawURL, "/s/player/") || strings.Contains(rawURL, "/js/th/")
	dir := filepath.Join(w.e.cacheDir, "yt-js")
	sum := sha256.Sum256([]byte(rawURL))
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+".js")
	if immutable && w.e.cacheDir != "" {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return string(b), nil
		}
	}
	text, err := w.svc.FetchText(ctx, rawURL)
	if err != nil {
		return "", err
	}
	if immutable && w.e.cacheDir != "" && text != "" && writeFileAtomic(path, []byte(text)) == nil {
		ytPruneJSCache(dir, 3)
	}
	return text, nil
}

// ytPruneJSCache keeps the keep newest scripts of dir.
func ytPruneJSCache(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() && strings.HasSuffix(e.Name(), ".js") {
			files = append(files, file{filepath.Join(dir, e.Name()), info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for i := keep; i < len(files); i++ {
		_ = os.Remove(files[i].path)
	}
}

func ytDecodeWebSafeB64(s string) ([]byte, error) {
	s = strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimSpace(s))
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}

// ytReSigner matches the player's URL builder, as internal/app/yt_web.go
// does: X=function(a,b,c){...a=new g.Y(a,!0);...}, its strings looked up in
// a table keyed by a slot each caller seeds right before the call.
var (
	ytReSigner     = regexp.MustCompile(`(?:^|[;,\n])([A-Za-z0-9_$]+)=function\(a,b(?:=[^,(){}]*)?,c(?:=[^,(){}]*)?\)\{([^{}]{0,200}?)\ba=new g\.[A-Za-z0-9_$]+\(a,!0\);`)
	ytReSignerSlot = regexp.MustCompile(`^var [A-Za-z0-9_$]+=([A-Za-z0-9_$.]+\[\d+\])%\d+;`)
)

type ytPlayerSigner struct {
	name  string
	setup string // the statement seeding the slot before each call; "" for a plain player
}

func ytFindPlayerSigner(code string) (ytPlayerSigner, error) {
	m := ytReSigner.FindStringSubmatch(code)
	if m == nil {
		return ytPlayerSigner{}, errors.New("未在 base.js 中定位到签名函数")
	}
	s := ytPlayerSigner{name: m[1]}
	slot := ytReSignerSlot.FindStringSubmatch(m[2])
	if slot == nil {
		return s, nil
	}
	call := regexp.MustCompile(`(` + regexp.QuoteMeta(slot[1]) + `=\d+;)[A-Za-z0-9_$]+=` + regexp.QuoteMeta(s.name) + `\(`)
	c := call.FindStringSubmatch(code)
	if c == nil {
		return ytPlayerSigner{}, fmt.Errorf("未在 base.js 中找到签名函数 %s 的密钥 %s", s.name, slot[1])
	}
	s.setup = c[1]
	return s, nil
}

func ytUnwrapPlayerIIFE(code string) (string, error) {
	i := strings.Index(code, "(function(")
	if i < 0 {
		return "", errors.New("player IIFE not found")
	}
	open := strings.IndexByte(code[i:], '{')
	if open < 0 {
		return "", errors.New("player IIFE open brace not found")
	}
	open += i
	end := strings.LastIndex(code, "})(")
	if end <= open {
		return "", errors.New("player IIFE close not found")
	}
	body := strings.TrimSpace(code[open+1 : end])
	return strings.TrimPrefix(body, "var window=this;"), nil
}
