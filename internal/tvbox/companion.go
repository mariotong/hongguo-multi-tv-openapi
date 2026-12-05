package tvbox

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/netproxy"
)

const (
	companionJar          = "companion-service.jar"
	companionEnvDir       = "MYDOUYIN_TVBOX_ENGINE"
	companionReadyTimeout = 25 * time.Second
	companionIdleTimeout  = 15 * time.Minute
	companionCallTimeout  = 25 * time.Second
	companionShutdownWait = 1500 * time.Millisecond
	companionExitWait     = 2500 * time.Millisecond
	companionCancelWait   = 2 * time.Second
	companionHealthWait   = 5 * time.Second
	maxCompanionZipBytes  = 1 << 30
	maxCompanionUnpacked  = 2 << 30
	companionLogLines     = 20
)

var companionReadyRe = regexp.MustCompile(`\[COMPANION_READY\]\s*PORT=(\d+)`)

// engineManifestURL lists the official engine package of each platform, so
// installing needs no path or URL from the user.
var engineManifestURL = "https://dl.imclawd.tech/mydouyin/tvbox-engine.json"

// enginePackage is one platform's entry in the engine manifest, keyed by
// GOOS-GOARCH under "packages".
type enginePackage struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

var _ CompanionService = (*Client)(nil)

// companion owns the T3 engine configuration, its detected status, and the
// one local JVM subprocess (or the configured external server) at a time.
type companion struct {
	c *Client

	mu          sync.Mutex
	engineDir   string // configured; empty falls back to env, then ProfileDir/engine
	javaPath    string // configured java executable
	externalURL string // configured external companion server
	status      CompanionStatus
	detected    bool
	proc        *companionProc
	starting    chan struct{} // closed when the in-flight launch finishes
	extHealthy  bool          // external server answered /health

	idleTimeout  time.Duration
	readyTimeout time.Duration
	httpClient   *http.Client
}

// companionProc is one launched JVM, alive until done is closed.
type companionProc struct {
	cmd     *exec.Cmd
	stdin   io.Closer
	baseURL string
	port    int
	health  companionHealth
	done    chan struct{}

	inflight int
	lastUse  time.Time
	idle     *time.Timer

	logMu sync.Mutex
	log   []string
}

type companionHealth struct {
	Status      string     `json:"status"`
	Version     flexString `json:"version"`
	JavaVersion flexString `json:"javaVersion"`
	Port        flexInt    `json:"port"`
}

func (c *Client) companion() *companion {
	c.compOnce.Do(func() {
		tr := &http.Transport{
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     60 * time.Second,
		}
		c.comp = &companion{
			c:            c,
			idleTimeout:  companionIdleTimeout,
			readyTimeout: companionReadyTimeout,
			httpClient:   &http.Client{Transport: tr},
		}
	})
	return c.comp
}

// companionReady reports whether type-3 sites can run: an engine is installed
// and either an external server or a local Java runtime is available.
func (c *Client) companionReady() bool {
	m := c.companion()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.detected {
		m.detectLocked()
	}
	return m.status.Installed && (m.externalURL != "" || m.status.JavaPath != "")
}

// CompanionStatus returns the current status of the standalone T3 engine.
func (c *Client) CompanionStatus() CompanionStatus {
	m := c.companion()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.detected {
		m.detectLocked()
	}
	return m.status
}

// ConfigureCompanion updates the local engine dir, Java path, or external URL.
// A running local engine is stopped when the configuration changes.
func (c *Client) ConfigureCompanion(engineDir, javaPath, externalURL string) CompanionStatus {
	m := c.companion()
	engineDir, javaPath = strings.TrimSpace(engineDir), strings.TrimSpace(javaPath)
	externalURL = strings.TrimRight(strings.TrimSpace(externalURL), "/")
	m.mu.Lock()
	changed := m.engineDir != engineDir || m.javaPath != javaPath || m.externalURL != externalURL
	m.mu.Unlock()
	if changed {
		_ = c.StopCompanion()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.engineDir, m.javaPath, m.externalURL = engineDir, javaPath, externalURL
	m.extHealthy = false
	m.detectLocked()
	return m.status
}

// StartCompanion ensures the standalone T3 companion is running and healthy.
func (c *Client) StartCompanion(ctx context.Context) (CompanionStatus, error) {
	m := c.companion()
	_, release, err := m.acquire(ctx)
	if err != nil {
		return c.CompanionStatus(), err
	}
	release()
	return c.CompanionStatus(), nil
}

// StopCompanion stops the managed local companion subprocess. An external
// server is only marked stopped locally; it belongs to the user.
func (c *Client) StopCompanion() error {
	m := c.companion()
	m.mu.Lock()
	for m.starting != nil {
		ch := m.starting
		m.mu.Unlock()
		<-ch
		m.mu.Lock()
	}
	p := m.proc
	m.proc = nil
	m.extHealthy = false
	m.setStoppedLocked("")
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	return m.c.stopProc(p)
}

// ResetCompanion resets loaded spiders inside the running companion.
func (c *Client) ResetCompanion(ctx context.Context) error {
	m := c.companion()
	m.mu.Lock()
	base := ""
	switch {
	case m.proc != nil:
		base = m.proc.baseURL
	case m.externalURL != "" && m.extHealthy:
		base = m.externalURL
	}
	m.mu.Unlock()
	if base == "" {
		return nil // nothing is loaded
	}
	rctx, cancel := context.WithTimeout(ctx, companionHealthWait)
	defer cancel()
	_, err := c.companionPost(rctx, base+"/spider/reset", []byte("{}"))
	return err
}

// Close releases any managed local companion subprocess.
func (c *Client) Close() error { return c.StopCompanion() }

// ---------------------------------------------------------------- detection

func (m *companion) resolvedDirLocked() string {
	if m.engineDir != "" {
		return m.engineDir
	}
	if d := strings.TrimSpace(os.Getenv(companionEnvDir)); d != "" {
		return d
	}
	if m.c.cfg.ProfileDir != "" {
		return filepath.Join(m.c.cfg.ProfileDir, "engine")
	}
	return ""
}

// detectLocked refreshes the on-disk part of status, keeping run state.
func (m *companion) detectLocked() {
	m.detected = true
	st := CompanionStatus{}
	if m.externalURL != "" {
		st.Installed, st.BaseURL = true, m.externalURL
	} else if dir := m.resolvedDirLocked(); dir != "" {
		st.EngineDir, st.JarPath = dir, filepath.Join(dir, companionJar)
		st.HasUnidbg, st.HasPyShell = isDir(filepath.Join(dir, "lib-unidbg")), isDir(filepath.Join(dir, "pyshell"))
		if fi, err := os.Stat(st.JarPath); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			st.Installed = true
			if st.JavaPath = findJava(dir, m.javaPath); st.JavaPath == "" {
				st.Err = "未找到 Java 运行时：请安装 JDK 21，或在设置里指定 java 可执行文件"
			}
		}
	}
	if p := m.proc; p != nil {
		st.Running, st.BaseURL, st.Port = true, p.baseURL, p.port
		st.Version, st.JavaVersion = string(p.health.Version), string(p.health.JavaVersion)
	} else if m.externalURL != "" && m.extHealthy {
		st.Running = true
		st.Port, st.Version, st.JavaVersion = m.status.Port, m.status.Version, m.status.JavaVersion
	}
	m.status = st
}

func (m *companion) setStoppedLocked(errMsg string) {
	m.detectLocked()
	if errMsg != "" {
		m.status.Err = errMsg
	}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0
}

// findJava locates a java executable: the configured one, a JRE bundled in
// the engine dir, JAVA_HOME, common install locations, then PATH.
func findJava(engineDir, configured string) string {
	exe := "java"
	if runtime.GOOS == "windows" {
		exe = "java.exe"
	}
	if configured != "" {
		if isExecutable(configured) {
			return configured
		}
		return ""
	}
	var cands []string
	if engineDir != "" {
		cands = append(cands, filepath.Join(engineDir, "jre", "bin", exe), filepath.Join(engineDir, "runtime", "bin", exe))
	}
	if home := os.Getenv("JAVA_HOME"); home != "" {
		cands = append(cands, filepath.Join(home, "bin", exe))
	}
	var globs []string
	switch runtime.GOOS {
	case "darwin":
		cands = append(cands,
			"/opt/homebrew/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home/bin/java",
			"/opt/homebrew/opt/openjdk/libexec/openjdk.jdk/Contents/Home/bin/java",
			"/usr/local/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home/bin/java",
			"/usr/local/opt/openjdk/libexec/openjdk.jdk/Contents/Home/bin/java")
		globs = []string{"/Library/Java/JavaVirtualMachines/*/Contents/Home/bin/java"}
	case "windows":
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			for _, vendor := range []string{`Eclipse Adoptium`, `Java`, `Microsoft`} {
				globs = append(globs, filepath.Join(pf, vendor, "jdk*", "bin", "java.exe"))
			}
		}
	}
	for _, g := range globs {
		matches, _ := filepath.Glob(g)
		cands = append(cands, matches...)
	}
	for _, p := range cands {
		if isExecutable(p) {
			return p
		}
	}
	p, err := exec.LookPath("java")
	if err != nil {
		return ""
	}
	if runtime.GOOS == "darwin" && p == "/usr/bin/java" {
		// /usr/bin/java is a stub that fails without an installed JDK.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/usr/libexec/java_home").Output()
		if err != nil {
			return ""
		}
		if j := filepath.Join(strings.TrimSpace(string(out)), "bin", "java"); isExecutable(j) {
			return j
		}
		return ""
	}
	return p
}

// ---------------------------------------------------------------- lifecycle

// acquire returns the companion base URL, launching the local engine when
// needed (one launch at a time). release must be called after the RPC.
func (m *companion) acquire(ctx context.Context) (string, func(), error) {
	noop := func() {}
	for {
		m.mu.Lock()
		if !m.detected {
			m.detectLocked()
		}
		if m.externalURL != "" {
			base, healthy := m.externalURL, m.extHealthy
			m.mu.Unlock()
			if healthy {
				return base, noop, nil
			}
			h, err := m.c.companionHealth(ctx, base)
			m.mu.Lock()
			if err == nil && m.externalURL == base {
				m.extHealthy = true
				m.detectLocked()
				m.status.Port, m.status.Version, m.status.JavaVersion = h.Port.v, string(h.Version), string(h.JavaVersion)
			} else if err != nil {
				m.status.Err = err.Error()
			}
			m.mu.Unlock()
			return base, noop, err
		}
		if p := m.proc; p != nil {
			p.inflight++
			m.mu.Unlock()
			return p.baseURL, func() { m.release(p) }, nil
		}
		if ch := m.starting; ch != nil {
			m.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return "", noop, ctx.Err()
			}
		}
		st := m.status
		if !st.Installed {
			m.mu.Unlock()
			return "", noop, ErrUnsupportedType3
		}
		if st.JavaPath == "" {
			m.mu.Unlock()
			return "", noop, errors.New("tvbox: " + st.Err)
		}
		ch := make(chan struct{})
		m.starting = ch
		m.mu.Unlock()

		p, err := m.c.launch(ctx, st.EngineDir, st.JarPath, st.JavaPath, m.readyTimeout)

		m.mu.Lock()
		m.starting = nil
		close(ch)
		if err != nil {
			m.setStoppedLocked(err.Error())
			m.mu.Unlock()
			return "", noop, err
		}
		m.proc = p
		p.lastUse = time.Now()
		p.idle = time.AfterFunc(m.idleTimeout, func() { m.idleCheck(p) })
		m.detectLocked()
		m.mu.Unlock()
		go m.watch(p)
	}
}

func (m *companion) release(p *companionProc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.inflight--
	p.lastUse = time.Now()
	if m.proc == p {
		p.idle.Reset(m.idleTimeout)
	}
}

// holdForMedia counts a media request to the running engine's own RPC or
// embedded spider proxy ports (e.g. spring.jar on 5001, FongMi proxy on
// 9978/9979, auxiliary 6677) as in use until the returned release is called.
// It returns nil for any other host.
func (m *companion) holdForMedia(host string) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.proc
	if p == nil || !isCompanionMediaHost(p, host) {
		return nil
	}
	p.inflight++
	var once sync.Once
	return func() { once.Do(func() { m.release(p) }) }
}

func isCompanionMediaHost(p *companionProc, host string) bool {
	if p.baseURL == "http://"+host {
		return true
	}
	h, port, err := net.SplitHostPort(host)
	if err != nil || !isLoopbackHost(h) {
		return false
	}
	switch port {
	case strconv.Itoa(p.port), "5001", "9978", "9979", "6677":
		return true
	}
	return false
}

type releaseOnClose struct {
	io.ReadCloser
	release func()
}

func (r *releaseOnClose) Close() error {
	err := r.ReadCloser.Close()
	r.release()
	return err
}

// idleCheck stops p once it has served no call for idleTimeout.
func (m *companion) idleCheck(p *companionProc) {
	m.mu.Lock()
	if m.proc != p {
		m.mu.Unlock()
		return
	}
	if wait := m.idleTimeout - time.Since(p.lastUse); p.inflight > 0 || wait > 0 {
		p.idle.Reset(max(wait, m.idleTimeout/4))
		m.mu.Unlock()
		return
	}
	m.proc = nil
	m.setStoppedLocked("")
	m.mu.Unlock()
	_ = m.c.stopProc(p)
}

// watch clears the running state when the process exits on its own.
func (m *companion) watch(p *companionProc) {
	<-p.done
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.proc == p {
		m.proc = nil
		p.idle.Stop()
		m.setStoppedLocked("T3 引擎进程意外退出：" + p.tail())
	}
}

func (p *companionProc) appendLog(line string) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	if len(p.log) == companionLogLines {
		p.log = p.log[1:]
	}
	p.log = append(p.log, line)
}

func (p *companionProc) tail() string {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	if len(p.log) == 0 {
		return "无输出"
	}
	return strings.Join(p.log, " | ")
}

// launch starts the JVM and waits for its ready line and a healthy /health.
func (c *Client) launch(ctx context.Context, dir, jar, javaPath string, readyTimeout time.Duration) (*companionProc, error) {
	if runtime.GOOS == "windows" {
		// javaw has no console window; a GUI parent would otherwise flash one.
		if w := filepath.Join(filepath.Dir(javaPath), "javaw.exe"); isExecutable(w) {
			javaPath = w
		}
	}
	args := []string{
		// The JVM flags of upstream xiugou-tv's own client: converted dex
		// bytecode is verified on load, as a bad class let through can crash
		// the JVM during GC; dex2jar on a large spider jar (PG's 3.8 MB pg.jar)
		// runs out of heap below 768m; and ExitGuard needs the security manager
		// allowed to stop a spider's System.exit from killing the engine.
		// file.encoding stays the JDK default (UTF-8 since JDK 18): spiders'
		// new String(bytes) relies on it.
		"-Djava.awt.headless=true",
		"-Djava.net.useSystemProxies=false",
		"-Xverify:all",
		"-Xms24m",
		"-Xmx768m",
		"-XX:MaxMetaspaceSize=128m",
		"-XX:+UseSerialGC",
		"-XX:MaxHeapFreeRatio=30",
		"-XX:MinHeapFreeRatio=10",
		"-Djava.security.manager=allow",
		"-jar", jar,
		"--port=0",
		"--stdin-watch=on",
		"--parent-pid=" + strconv.Itoa(os.Getpid()),
	}
	if u := c.fallbackProxyURL(); u != nil {
		args = append(args, "--fallback-proxy="+u.String())
	}
	cmd := exec.Command(javaPath, args...)
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return nil, fmt.Errorf("tvbox: 启动 T3 引擎失败：%w", err)
	}
	pw.Close()
	p := &companionProc{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	portCh := make(chan int, 1)
	go func() {
		defer pr.Close()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			p.appendLog(line)
			if m := companionReadyRe.FindStringSubmatch(line); m != nil {
				if n, err := strconv.Atoi(m[1]); err == nil {
					select {
					case portCh <- n:
					default:
					}
				}
			}
		}
	}()
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()

	fail := func(err error) (*companionProc, error) {
		_ = c.stopProc(p)
		return nil, err
	}
	timer := time.NewTimer(readyTimeout)
	defer timer.Stop()
	select {
	case p.port = <-portCh:
	case <-p.done:
		return nil, fmt.Errorf("tvbox: T3 引擎启动后立即退出：%s", p.tail())
	case <-timer.C:
		return fail(fmt.Errorf("tvbox: T3 引擎 %s 内未就绪：%s", readyTimeout, p.tail()))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	p.baseURL = "http://127.0.0.1:" + strconv.Itoa(p.port)
	h, err := c.companionHealth(ctx, p.baseURL)
	if err != nil {
		return fail(err)
	}
	p.health = h
	return p, nil
}

// fallbackProxyURL returns an HTTP(S) proxy for the companion's direct-first
// FallbackProxySelector: explicit client config first, then OS system proxy,
// then HTTP(S)_PROXY environment variables. Non-HTTP proxies (e.g. socks5) are
// skipped because FallbackProxySelector constructs an HTTP Proxy.
func (c *Client) fallbackProxyURL() *url.URL {
	isHTTPProxy := func(u *url.URL) bool {
		if u == nil || u.Host == "" {
			return false
		}
		s := strings.ToLower(u.Scheme)
		return s == "http" || s == "https"
	}
	if u := c.proxy.Load(); isHTTPProxy(u) {
		return u
	}
	if u := netproxy.System("https"); isHTTPProxy(u) {
		return u
	}
	if u := netproxy.System("http"); isHTTPProxy(u) {
		return u
	}
	if req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil); err == nil {
		if u, _ := http.ProxyFromEnvironment(req); isHTTPProxy(u) {
			return u
		}
	}
	return nil
}

// stopProc asks p to shut down, closes its stdin, and kills it if it has not
// exited within 2.5s.
func (c *Client) stopProc(p *companionProc) error {
	if p.idle != nil {
		p.idle.Stop()
	}
	select {
	case <-p.done:
		return nil
	default:
	}
	if p.baseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), companionShutdownWait)
		_, _ = c.companionPost(ctx, p.baseURL+"/shutdown", []byte("{}"))
		cancel()
	}
	_ = p.stdin.Close()
	select {
	case <-p.done:
		return nil
	case <-time.After(companionExitWait):
	}
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-p.done
	return nil
}

// ---------------------------------------------------------------- RPC

func (c *Client) companionHTTP() *http.Client { return c.companion().httpClient }

func (c *Client) companionHealth(ctx context.Context, base string) (companionHealth, error) {
	hctx, cancel := context.WithTimeout(ctx, companionHealthWait)
	defer cancel()
	var h companionHealth
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return h, fmt.Errorf("tvbox: T3 引擎地址无效：%w", err)
	}
	resp, err := c.companionHTTP().Do(req)
	if err != nil {
		return h, fmt.Errorf("tvbox: T3 引擎 %s 无法连接：%w", base, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 || json.Unmarshal(data, &h) != nil || h.Status != "ok" {
		return h, fmt.Errorf("tvbox: T3 引擎 %s 健康检查失败（HTTP %d）", base, resp.StatusCode)
	}
	return h, nil
}

func (c *Client) companionPost(ctx context.Context, target string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.companionHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAPIBytes {
		return nil, fmt.Errorf("tvbox: T3 引擎响应超过 %d 字节", maxAPIBytes)
	}
	if resp.StatusCode >= 400 && !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return nil, &statusError{Code: resp.StatusCode, Host: req.URL.Host}
	}
	return data, nil
}

type spiderReply struct {
	Code   flexInt         `json:"code"`
	Data   json.RawMessage `json:"data"`
	Error  flexString      `json:"error"`
	Detail flexString      `json:"detail"`
	Stage  flexString      `json:"stage"`
}

// spiderCall runs one spider method in the companion and returns the
// method's JSON payload (TVBox's homeContent/categoryContent/... shape).
func (c *Client) spiderCall(ctx context.Context, site Site, method string, fields map[string]string) ([]byte, error) {
	if !c.companionReady() {
		return nil, ErrUnsupportedType3
	}
	base, release, err := c.companion().acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	timeout := companionCallTimeout
	if site.Timeout > 0 {
		timeout = time.Duration(site.Timeout) * time.Second
	}
	if method == "playerContent" && timeout < 45*time.Second {
		// Netdisk spiders (e.g. Quark/UC/Baidu) may pop a 30s QR login dialog
		// via /ui/events while waiting for the user to scan.
		timeout = 45 * time.Second
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < timeout {
		timeout = max(time.Until(dl), time.Second)
	}
	rpcID := newRPCID()
	body := map[string]string{
		"siteKey": site.Key, "api": site.API, "ext": site.Ext, "jar": site.Jar,
		"method": method, "rpcId": rpcID, "timeoutMs": strconv.FormatInt(timeout.Milliseconds(), 10),
	}
	for k, v := range fields {
		body[k] = v
	}
	payload, _ := json.Marshal(body)
	cctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	data, err := c.companionPost(cctx, base+"/spider/call", payload)
	if err != nil {
		if ctx.Err() != nil {
			go c.cancelSpider(base, rpcID)
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("tvbox: %s 的 T3 调用失败：%w", site.Name, err)
	}
	var rep spiderReply
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, fmt.Errorf("tvbox: %s 的 T3 引擎返回了无效 JSON：%w", site.Name, err)
	}
	if rep.Code.v != 0 {
		return nil, spiderError(site, method, rep)
	}
	out := bytes.TrimSpace(rep.Data)
	if len(out) > 0 && out[0] == '"' {
		var s string
		if err := json.Unmarshal(out, &s); err != nil {
			return nil, fmt.Errorf("tvbox: %s 的 T3 数据无法解码：%w", site.Name, err)
		}
		out = bytes.TrimSpace([]byte(s))
	}
	if len(out) == 0 || string(out) == "null" {
		out = []byte("{}")
	}
	return out, nil
}

func spiderError(site Site, method string, rep spiderReply) error {
	msg := firstNonEmpty(string(rep.Error), "未知错误")
	if d := strings.TrimSpace(string(rep.Detail)); d != "" && d != msg {
		msg += "（" + d + "）"
	}
	if rep.Stage == "interaction" {
		return fmt.Errorf("tvbox: %s 需要先完成交互操作（如扫码登录或网页验证）：%s", site.Name, msg)
	}
	return fmt.Errorf("tvbox: %s 的 T3 爬虫 %s 失败：%s", site.Name, method, msg)
}

func (c *Client) cancelSpider(base, rpcID string) {
	ctx, cancel := context.WithTimeout(context.Background(), companionCancelWait)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"rpcId": rpcID})
	_, _ = c.companionPost(ctx, base+"/spider/cancel", body)
}

func newRPCID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// spiderResult calls a list-returning spider method and parses it like T4.
func (c *Client) spiderResult(ctx context.Context, site Site, method string, fields map[string]string) (*result, error) {
	data, err := c.spiderCall(ctx, site, method, fields)
	if err != nil {
		return nil, err
	}
	return parseJSONResult(site, data)
}

// ---------------------------------------------------------------- install

// officialEngine reads the manifest entry for this platform.
func (c *Client) officialEngine(ctx context.Context) (enginePackage, error) {
	data, _, err := c.do(ctx, http.MethodGet, engineManifestURL, nil, nil, DefaultUserAgent, 1<<20)
	if err != nil {
		return enginePackage{}, fmt.Errorf("tvbox: 读取安卓源引擎下载信息失败：%w", err)
	}
	var m struct {
		Packages map[string]enginePackage `json:"packages"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return enginePackage{}, fmt.Errorf("tvbox: 安卓源引擎下载信息有误：%w", err)
	}
	p, ok := m.Packages[runtime.GOOS+"-"+runtime.GOARCH]
	if !ok || !isHTTP(p.URL) || len(p.SHA256) != sha256.Size*2 {
		return enginePackage{}, fmt.Errorf("tvbox: 暂时没有适用于 %s/%s 的安卓源引擎安装包", runtime.GOOS, runtime.GOARCH)
	}
	return p, nil
}

// InstallCompanion installs a standalone companion archive from a local zip or
// HTTP(S) URL into the configured engine dir (default ProfileDir/engine). An
// empty source installs the official package for this platform, checked
// against its SHA-256.
func (c *Client) InstallCompanion(ctx context.Context, source string, onProgress func(done, total int64)) (CompanionStatus, error) {
	m := c.companion()
	m.mu.Lock()
	target := m.engineDir
	m.mu.Unlock()
	if target == "" && c.cfg.ProfileDir != "" {
		target = filepath.Join(c.cfg.ProfileDir, "engine")
	}
	if target == "" {
		return c.CompanionStatus(), errors.New("tvbox: 没有可用的 T3 引擎安装目录")
	}
	source = strings.TrimSpace(source)
	wantSum := ""
	if source == "" {
		p, err := c.officialEngine(ctx)
		if err != nil {
			return c.CompanionStatus(), err
		}
		source, wantSum = p.URL, strings.ToLower(p.SHA256)
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return c.CompanionStatus(), err
	}

	zipPath := localPath(source)
	if isHTTP(source) {
		f, err := os.CreateTemp(parent, ".engine-download-*.zip")
		if err != nil {
			return c.CompanionStatus(), err
		}
		zipPath = f.Name()
		defer os.Remove(zipPath)
		sum := sha256.New()
		err = c.downloadTo(ctx, source, io.MultiWriter(f, sum), onProgress)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && wantSum != "" && hex.EncodeToString(sum.Sum(nil)) != wantSum {
			err = errors.New("tvbox: 安卓源引擎安装包下载不完整，请重试")
		}
		if err != nil {
			return c.CompanionStatus(), err
		}
	}

	staging, err := os.MkdirTemp(parent, ".engine-install-")
	if err != nil {
		return c.CompanionStatus(), err
	}
	defer os.RemoveAll(staging)
	if err := unpackEngine(zipPath, staging); err != nil {
		return c.CompanionStatus(), err
	}
	if fi, err := os.Stat(filepath.Join(staging, companionJar)); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return c.CompanionStatus(), fmt.Errorf("tvbox: 安装包里没有 %s", companionJar)
	}

	if err := c.StopCompanion(); err != nil {
		return c.CompanionStatus(), err
	}
	old := ""
	if _, err := os.Stat(target); err == nil {
		old = target + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		var rerr error
		for i := range 6 {
			if rerr = os.Rename(target, old); rerr == nil {
				break
			}
			if i < 5 {
				time.Sleep(150 * time.Millisecond)
			}
		}
		if rerr != nil {
			return c.CompanionStatus(), fmt.Errorf("tvbox: 无法替换旧引擎目录：%w", rerr)
		}
	}
	if err := os.Rename(staging, target); err != nil {
		if old != "" {
			_ = os.Rename(old, target)
		}
		return c.CompanionStatus(), fmt.Errorf("tvbox: 无法写入引擎目录：%w", err)
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}

	m.mu.Lock()
	m.detectLocked()
	st := m.status
	m.mu.Unlock()
	if !st.Installed {
		return st, fmt.Errorf("tvbox: 安装后未在 %s 找到 %s", st.EngineDir, companionJar)
	}
	return st, nil
}

func (c *Client) downloadTo(ctx context.Context, src string, w io.Writer, onProgress func(done, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return fmt.Errorf("tvbox: 下载地址无效：%w", err)
	}
	req.Header.Set("User-Agent", DefaultUserAgent)
	resp, err := (&http.Client{Transport: netproxy.WithReleaseMirror(c.tr)}).Do(req)
	if err != nil {
		return fmt.Errorf("tvbox: 下载 T3 引擎失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("tvbox: 下载 T3 引擎失败：%w", &statusError{Code: resp.StatusCode, Host: req.URL.Host})
	}
	total := resp.ContentLength
	if total > maxCompanionZipBytes {
		return fmt.Errorf("tvbox: 引擎安装包超过 %d 字节", int64(maxCompanionZipBytes))
	}
	var done int64
	buf := make([]byte, 256<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			if done += int64(n); done > maxCompanionZipBytes {
				return fmt.Errorf("tvbox: 引擎安装包超过 %d 字节", int64(maxCompanionZipBytes))
			}
			if onProgress != nil {
				onProgress(done, total)
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("tvbox: 下载 T3 引擎中断：%w", rerr)
		}
	}
}

// unpackEngine extracts zipPath into dst, rejecting entries that escape dst,
// skipping symlinks, and dropping a single shared top-level folder that holds
// companion-service.jar.
func unpackEngine(zipPath, dst string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("tvbox: 无法打开引擎安装包：%w", err)
	}
	defer zr.Close()

	names := make([]string, len(zr.File))
	for i, f := range zr.File {
		name := strings.ReplaceAll(f.Name, `\`, "/")
		if name == "" || strings.HasPrefix(name, "/") || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
			return fmt.Errorf("tvbox: 安装包包含非法路径 %q", f.Name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == ".." {
				return fmt.Errorf("tvbox: 安装包包含非法路径 %q", f.Name)
			}
		}
		names[i] = path.Clean(name)
	}
	prefix := sharedTopDir(names)

	var written int64
	for i, f := range zr.File {
		name := strings.TrimPrefix(names[i], prefix)
		if name == "" || name == "." || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		out := filepath.Join(dst, filepath.FromSlash(name))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(out, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		n, err := extractFile(f, out, maxCompanionUnpacked-written)
		if err != nil {
			return err
		}
		written += n
	}
	return nil
}

// sharedTopDir returns "dir/" when every entry lives under one top-level dir
// that directly holds companion-service.jar.
func sharedTopDir(names []string) string {
	top := ""
	for _, n := range names {
		first, _, _ := strings.Cut(n, "/")
		if top == "" {
			top = first
		} else if first != top {
			return ""
		}
	}
	if top == "" {
		return ""
	}
	for _, n := range names {
		if n == top+"/"+companionJar {
			return top + "/"
		}
	}
	return ""
}

func extractFile(f *zip.File, out string, budget int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, fmt.Errorf("tvbox: 解压 %s 失败：%w", f.Name, err)
	}
	defer rc.Close()
	mode := f.Mode().Perm() | 0o600
	w, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(w, io.LimitReader(rc, budget+1))
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("tvbox: 解压 %s 失败：%w", f.Name, err)
	}
	if n > budget {
		return n, errors.New("tvbox: 引擎安装包解压后过大")
	}
	return n, nil
}

// ---------------------------------------------------------------- UI bridge

// CompanionUIService exposes the companion's Android dialog/toast bridge
// (/ui/events and /ui/input) used by T3 spiders for QR-code login dialogs.
type CompanionUIService interface {
	CompanionUIEvents(ctx context.Context, after int64, waitMs int) (*CompanionUIEventsResp, error)
	SendCompanionUIInput(ctx context.Context, payload map[string]any) error
	SpiderAction(ctx context.Context, site Site, action string) (string, error)
}

type CompanionUIEventsResp struct {
	Cursor int64              `json:"cursor"`
	Reset  bool               `json:"reset"`
	Events []CompanionUIEvent `json:"events"`
}

type CompanionUIEvent struct {
	Type   string             `json:"type"` // "show", "update", "dismiss", "toast", "openUri", "clipboard"
	Seq    int64              `json:"seq"`
	ID     int                `json:"id"`
	Text   string             `json:"text"`
	URI    string             `json:"uri"`
	Dialog *CompanionUIDialog `json:"dialog"`
}

type CompanionUIDialog struct {
	ID         int                 `json:"id"`
	Title      string              `json:"title"`
	Message    string              `json:"message"`
	Cancelable bool                `json:"cancelable"`
	Buttons    []CompanionUIButton `json:"buttons"`
	List       *CompanionUIList    `json:"list"`
	Content    *CompanionUINode    `json:"content"`
}

type CompanionUIButton struct {
	Which   int    `json:"which"`
	Text    string `json:"text"`
	Enabled bool   `json:"enabled"`
}

type CompanionUIList struct {
	Mode    string   `json:"mode"`
	Items   []string `json:"items"`
	Checked int      `json:"checked"`
}

type CompanionUINode struct {
	ID        int                `json:"id"`
	Kind      string             `json:"kind"` // "group", "text", "button", "image", "input", "check", "select"
	Axis      string             `json:"axis"` // "h" or "v"
	Text      string             `json:"text"`
	Hint      string             `json:"hint"`
	PNG       string             `json:"png"`
	Enabled   bool               `json:"enabled"`
	Clickable bool               `json:"clickable"`
	Checked   bool               `json:"checked"`
	Children  []*CompanionUINode `json:"children"`
}

func (m *companion) runningBase() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.externalURL != "" {
		return m.externalURL
	}
	if m.proc != nil && m.proc.baseURL != "" {
		select {
		case <-m.proc.done:
		default:
			return m.proc.baseURL
		}
	}
	return ""
}

// CompanionUIEvents long-polls /ui/events on an already-running companion.
// If the companion is not running yet, it returns (nil, nil) without starting it.
func (c *Client) CompanionUIEvents(ctx context.Context, after int64, waitMs int) (*CompanionUIEventsResp, error) {
	base := c.companion().runningBase()
	if base == "" {
		return nil, nil
	}
	if waitMs <= 0 {
		waitMs = 10000
	}
	target := fmt.Sprintf("%s/ui/events?after=%d&waitMs=%d", base, after, waitMs)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.companionHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, &statusError{Code: resp.StatusCode, Host: req.URL.Host}
	}
	var out CompanionUIEventsResp
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SendCompanionUIInput delivers a user click/selection/cancel event to /ui/input.
func (c *Client) SendCompanionUIInput(ctx context.Context, payload map[string]any) error {
	base := c.companion().runningBase()
	if base == "" {
		return errors.New("tvbox: T3 引擎未运行")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = c.companionPost(ctx, base+"/ui/input", body)
	return err
}

// SpiderAction invokes a T3 spider's action() method (used by netdisk config
// centers such as MDrive's "LoginShow" / "quarkClean" cards).
func (c *Client) SpiderAction(ctx context.Context, site Site, action string) (string, error) {
	data, err := c.spiderCall(ctx, site, "action", map[string]string{"action": action})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

var _ CompanionUIService = (*Client)(nil)
