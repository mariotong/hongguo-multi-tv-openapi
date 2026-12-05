package tvbox

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCompanion mimics companion-service.jar's HTTP API.
type fakeCompanion struct {
	srv  *httptest.Server
	port int

	mu        sync.Mutex
	calls     []map[string]string
	cancels   []string
	resets    int
	shutdowns int
	cancelled chan string
}

func newFakeCompanion(t *testing.T) *fakeCompanion {
	t.Helper()
	f := &fakeCompanion{cancelled: make(chan string, 4)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	u, _ := url.Parse(f.srv.URL)
	f.port, _ = strconv.Atoi(u.Port())
	return f
}

func (f *fakeCompanion) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	f.mu.Lock()
	switch r.URL.Path {
	case "/spider/call":
		f.calls = append(f.calls, body)
	case "/spider/cancel":
		f.cancels = append(f.cancels, body["rpcId"])
	case "/spider/reset":
		f.resets++
	case "/shutdown":
		f.shutdowns++
	}
	f.mu.Unlock()

	switch r.URL.Path {
	case "/health":
		fmt.Fprintf(w, `{"status":"ok","version":"1.2.3","javaVersion":"21.0.5","port":%d}`, f.port)
	case "/spider/call":
		if body["siteKey"] == "slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		io.WriteString(w, spiderReplyFor(body))
	case "/spider/cancel":
		f.cancelled <- body["rpcId"]
		io.WriteString(w, `{"code":0}`)
	case "/java-proxy":
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	default:
		io.WriteString(w, `{"code":0}`)
	}
}

func (f *fakeCompanion) lastCall(method string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i]["method"] == method {
			return f.calls[i]
		}
	}
	return nil
}

func (f *fakeCompanion) count(get func(*fakeCompanion) int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return get(f)
}

func okData(data string) string { return `{"code":0,"data":` + data + `}` }

func spiderReplyFor(req map[string]string) string {
	switch req["siteKey"] {
	case "broken":
		return `{"code":1,"error":"站点暂不可用","detail":"java.net.ConnectException: refused"}`
	case "login":
		return `{"code":2,"stage":"interaction","error":"站源需要先在弹出的窗口里完成操作（如扫码登录网盘）后才能继续"}`
	}
	switch req["method"] {
	case "homeContent":
		home := `{"class":[{"type_id":"1","type_name":"电影"},{"type_id":"2","type_name":"剧集"}],` +
			`"filters":{"1":[{"key":"year","name":"年份","value":[{"n":"2024","v":"2024"}]}]},"list":[]}`
		b, _ := json.Marshal(home) // data as a JSON string, as Java spiders return it
		return okData(string(b))
	case "homeVideoContent":
		return okData(`{"list":[{"vod_id":"rec1","vod_name":"推荐片","vod_pic":"http://img.example/r.jpg"}]}`)
	case "categoryContent":
		return okData(`{"page":1,"pagecount":3,"list":[{"vod_id":"c1","vod_name":"分类片"}]}`)
	case "detailContent":
		return okData(`{"list":[{"vod_id":"` + req["id"] + `","vod_name":"详情片","vod_play_from":"夸克$$$线路2",` +
			`"vod_play_url":"第1集$ep1#第2集$ep2$$$正片$ep3"}]}`)
	case "searchContent":
		return okData(`{"list":[{"vod_id":"s1","vod_name":"` + req["wd"] + `"}]}`)
	case "playerContent":
		return okData(`{"parse":0,"url":["原画","http://cdn.example/中文 路径/a.m3u8","标清","http://cdn.example/b.m3u8"],` +
			`"header":{"Referer":"http://ref.example/"},"subs":[{"url":"http://cdn.example/a.srt","name":"中字","format":"srt"}]}`)
	}
	return `{"code":1,"error":"unknown method"}`
}

// newCompanionClient isolates detection from the machine: no env engine dir
// and no ProfileDir unless the test sets one.
func newCompanionClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	t.Setenv(companionEnvDir, "")
	c := New(cfg)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

var spiderSite = Site{Key: "wogg", Name: "玩偶", Type: SiteSpider, API: "csp_Wogg", Ext: `{"a":1}`,
	Jar: "http://jar.example/s.jar;md5;abc", Searchable: 1, Headers: map[string]string{"User-Agent": "okhttp"}}

func TestCompanionDetection(t *testing.T) {
	c := newCompanionClient(t, Config{})
	if st := c.CompanionStatus(); st.Installed || st.EngineDir != "" || c.companionReady() {
		t.Fatalf("no engine configured should be isolated: %+v", st)
	}

	profile := t.TempDir()
	c = newCompanionClient(t, Config{ProfileDir: profile})
	engine := filepath.Join(profile, "engine")
	if st := c.CompanionStatus(); st.Installed || st.EngineDir != engine {
		t.Fatalf("empty profile engine: %+v", st)
	}
	java := writeExec(t, filepath.Join(t.TempDir(), "java"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(engine, companionJar), "jar")
	os.MkdirAll(filepath.Join(engine, "lib-unidbg"), 0o755)
	os.MkdirAll(filepath.Join(engine, "pyshell"), 0o755)
	st := c.ConfigureCompanion("", java, "")
	if !st.Installed || st.JarPath != filepath.Join(engine, companionJar) || st.JavaPath != java || !st.HasUnidbg || !st.HasPyShell || !c.companionReady() {
		t.Fatalf("installed engine: %+v", st)
	}

	other := t.TempDir()
	t.Setenv(companionEnvDir, other)
	if st := c.ConfigureCompanion("", java, ""); st.EngineDir != other || st.Installed {
		t.Fatalf("env dir should win over ProfileDir: %+v", st)
	}
	if st := c.ConfigureCompanion(engine, filepath.Join(other, "missing-java"), ""); !st.Installed || st.JavaPath != "" || st.Err == "" || c.companionReady() {
		t.Fatalf("missing java should not be ready: %+v", st)
	}
	if st := c.ConfigureCompanion("", "", "http://127.0.0.1:18080/"); !st.Installed || st.BaseURL != "http://127.0.0.1:18080" || !c.companionReady() {
		t.Fatalf("external url: %+v", st)
	}
}

func TestFindJavaPriority(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses unix executable bits")
	}
	dir := t.TempDir()
	configured := writeExec(t, filepath.Join(dir, "my", "java"), "")
	bundled := writeExec(t, filepath.Join(dir, "engine", "jre", "bin", "java"), "")
	home := writeExec(t, filepath.Join(dir, "home", "bin", "java"), "")
	t.Setenv("JAVA_HOME", filepath.Join(dir, "home"))
	if got := findJava(filepath.Join(dir, "engine"), configured); got != configured {
		t.Fatalf("configured: %q", got)
	}
	if got := findJava(filepath.Join(dir, "engine"), ""); got != bundled {
		t.Fatalf("bundled: %q", got)
	}
	if got := findJava(filepath.Join(dir, "none"), ""); got != home {
		t.Fatalf("JAVA_HOME: %q", got)
	}
	if got := findJava(dir, filepath.Join(dir, "nope")); got != "" {
		t.Fatalf("missing configured java should not fall back: %q", got)
	}
}

func TestCompanionLoadConfigType3(t *testing.T) {
	cfgJSON := `{"spider":"./jar/spider.jar;md5;abc","sites":[
		{"key":"wogg","name":"玩偶","type":3,"api":"csp_Wogg","searchable":1},
		{"key":"js","name":"JS","type":3,"api":"./lib/drpy2.min.js","ext":"./js/site.js","jar":"/own.jar;md5;def"},
		{"key":"py","name":"PY","type":3,"api":"py/x.py"},
		{"key":"hid","name":"隐藏","type":3,"api":"csp_X","hide":1},
		{"key":"cms","name":"CMS","type":1,"api":"https://cms.example/api.php/provide/vod"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, cfgJSON) }))
	defer srv.Close()
	ctx := context.Background()

	off := newCompanionClient(t, Config{})
	cfg, err := off.LoadConfig(ctx, srv.URL+"/cfg/sub.json", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sites) != 1 || cfg.Diag.SkippedType3 != 4 || cfg.Diag.EnabledType3 != 0 || cfg.Diag.Hint == "" {
		t.Fatalf("not ready: sites %+v diag %+v", cfg.Sites, cfg.Diag)
	}

	on := newCompanionClient(t, Config{})
	on.ConfigureCompanion("", "", newFakeCompanion(t).srv.URL)
	cfg, err = on.LoadConfig(ctx, srv.URL+"/cfg/sub.json", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Diag.EnabledType3 != 3 || cfg.Diag.SkippedType3 != 0 || len(cfg.Sites) != 4 || cfg.Diag.Hint != "" {
		t.Fatalf("ready: diag %+v sites %d", cfg.Diag, len(cfg.Sites))
	}
	want := map[string][2]string{
		"wogg": {"csp_Wogg", srv.URL + "/cfg/jar/spider.jar;md5;abc"},
		"js":   {srv.URL + "/cfg/lib/drpy2.min.js", srv.URL + "/own.jar;md5;def"},
		"py":   {srv.URL + "/cfg/py/x.py", srv.URL + "/cfg/jar/spider.jar;md5;abc"},
	}
	for _, s := range cfg.Sites[:3] {
		if w := want[s.Key]; s.Type != SiteSpider || s.API != w[0] || s.Jar != w[1] {
			t.Fatalf("%s: api %q jar %q, want %q", s.Key, s.API, s.Jar, w)
		}
	}
	if cfg.Sites[1].Ext != srv.URL+"/cfg/js/site.js" || !cfg.Sites[0].CanSearch() {
		t.Fatalf("js ext %q / wogg searchable %+v", cfg.Sites[1].Ext, cfg.Sites[0])
	}
}

func TestCompanionSpiderRPC(t *testing.T) {
	fake := newFakeCompanion(t)
	c := newCompanionClient(t, Config{})
	c.ConfigureCompanion("", "", fake.srv.URL)
	ctx := context.Background()

	home, err := c.Home(ctx, spiderSite)
	if err != nil {
		t.Fatal(err)
	}
	if len(home.Categories) != 2 || home.Categories[0].Filters[0].Options[0].Value != "2024" ||
		len(home.Items) != 1 || home.Items[0].Title != "推荐片" || home.Items[0].SiteKey != "wogg" {
		t.Fatalf("home = %+v", home)
	}
	call := fake.lastCall("homeContent")
	if call["siteKey"] != "wogg" || call["api"] != "csp_Wogg" || call["ext"] != `{"a":1}` || call["jar"] != spiderSite.Jar ||
		call["filter"] != "true" || call["rpcId"] == "" || call["timeoutMs"] != "25000" {
		t.Fatalf("homeContent request = %v", call)
	}
	if fake.lastCall("homeVideoContent") == nil {
		t.Fatal("empty homeContent list should fall back to homeVideoContent")
	}

	page, err := c.Category(ctx, spiderSite, "1", 2, map[string]string{"year": "2024"})
	if err != nil || len(page.Items) != 1 || !page.HasMore || page.PageCount != 3 {
		t.Fatalf("category = %+v, %v", page, err)
	}
	if call := fake.lastCall("categoryContent"); call["tid"] != "1" || call["pg"] != "2" || call["filter"] != "true" || call["extend"] != `{"year":"2024"}` {
		t.Fatalf("categoryContent request = %v", call)
	}

	det, err := c.Detail(ctx, spiderSite, "v/9")
	if err != nil || det.Vod.ID != "v/9" || len(det.Routes) != 2 || det.Routes[0].Flag != "夸克" || len(det.Routes[0].Episodes) != 2 {
		t.Fatalf("detail = %+v, %v", det, err)
	}

	res, err := c.Search(ctx, spiderSite, "繁花", 1)
	if err != nil || len(res.Items) != 1 || res.Items[0].Title != "繁花" {
		t.Fatalf("search = %+v, %v", res, err)
	}
	if call := fake.lastCall("searchContent"); call["wd"] != "繁花" || call["quick"] != "false" || call["pg"] != "1" {
		t.Fatalf("searchContent request = %v", call)
	}

	play, err := c.Play(ctx, spiderSite, "夸克", "ep1")
	if err != nil {
		t.Fatal(err)
	}
	if play.URL != "http://cdn.example/%E4%B8%AD%E6%96%87%20%E8%B7%AF%E5%BE%84/a.m3u8" || len(play.Streams) != 2 ||
		play.Streams[0].URL != play.URL || play.Streams[1].Label != "标清" ||
		play.Headers["Referer"] != "http://ref.example/" || play.Headers["User-Agent"] != "okhttp" ||
		len(play.Subs) != 1 || play.Subs[0].Name != "中字" {
		t.Fatalf("play = %+v", play)
	}
	if call := fake.lastCall("playerContent"); call["flag"] != "夸克" || call["id"] != "ep1" {
		t.Fatalf("playerContent request = %v", call)
	}

	if err := c.ResetCompanion(ctx); err != nil || fake.count(func(f *fakeCompanion) int { return f.resets }) != 1 {
		t.Fatalf("reset: %v", err)
	}
	st, err := c.StartCompanion(ctx)
	if err != nil || !st.Running || st.Version != "1.2.3" || st.JavaVersion != "21.0.5" || st.Port != fake.port {
		t.Fatalf("external start = %+v, %v", st, err)
	}
	if err := c.StopCompanion(); err != nil || c.CompanionStatus().Running || fake.count(func(f *fakeCompanion) int { return f.shutdowns }) != 0 {
		t.Fatal("stopping an external companion must not shut it down")
	}
}

func TestCompanionSearchAndProbe(t *testing.T) {
	fake := newFakeCompanion(t)
	noSearch := spiderSite
	noSearch.Key, noSearch.Searchable = "nos", 0
	sites := []Site{spiderSite, noSearch}

	off := newCompanionClient(t, Config{})
	if _, err := off.Home(context.Background(), spiderSite); !errors.Is(err, ErrUnsupportedType3) {
		t.Fatalf("not ready Home err = %v", err)
	}
	if hits := off.SearchSites(context.Background(), sites, "x", nil); len(hits) != 0 {
		t.Fatalf("not ready search hits = %+v", hits)
	}
	if probes := off.ProbeSites(context.Background(), sites, nil); len(probes) != 0 {
		t.Fatalf("not ready probes = %+v", probes)
	}

	on := newCompanionClient(t, Config{})
	on.ConfigureCompanion("", "", fake.srv.URL)
	hits := on.SearchSites(context.Background(), sites, "仙逆", nil)
	if len(hits) != 1 || hits[0].SiteKey != "wogg" || hits[0].Err != "" || len(hits[0].Items) != 1 {
		t.Fatalf("search hits = %+v", hits)
	}
	probes := on.ProbeSites(context.Background(), sites, nil)
	if len(probes) != 2 || !probes[0].OK || probes[0].CategoryCount != 2 {
		t.Fatalf("probes = %+v", probes)
	}
}

func TestCompanionErrorsAndCancel(t *testing.T) {
	fake := newFakeCompanion(t)
	c := newCompanionClient(t, Config{})
	c.ConfigureCompanion("", "", fake.srv.URL)
	ctx := context.Background()

	broken := Site{Key: "broken", Name: "坏站", Type: SiteSpider, API: "csp_X"}
	_, err := c.Home(ctx, broken)
	if err == nil || !strings.Contains(err.Error(), "坏站") || !strings.Contains(err.Error(), "站点暂不可用") || !strings.Contains(err.Error(), "ConnectException") {
		t.Fatalf("code!=0 error = %v", err)
	}
	login := Site{Key: "login", Name: "网盘", Type: SiteSpider, API: "csp_Pan"}
	if _, err := c.Detail(ctx, login, "1"); err == nil || !strings.Contains(err.Error(), "交互") || !strings.Contains(err.Error(), "扫码登录") {
		t.Fatalf("interaction error = %v", err)
	}

	slow := Site{Key: "slow", Name: "慢站", Type: SiteSpider, API: "csp_Slow", Searchable: 1}
	sctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	_, err = c.Search(sctx, slow, "x", 1)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled search err = %v", err)
	}
	select {
	case id := <-fake.cancelled:
		if call := fake.lastCall("searchContent"); id == "" || call["rpcId"] != id {
			t.Fatalf("cancel rpcId %q, call %v", id, call)
		}
		if ms, _ := strconv.Atoi(fake.lastCall("searchContent")["timeoutMs"]); ms <= 0 || ms > 1000 {
			t.Fatalf("timeoutMs should follow the caller's deadline: %d", ms)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no /spider/cancel after ctx cancellation")
	}
}

func TestInstallCompanion(t *testing.T) {
	ctx := context.Background()
	profile := t.TempDir()
	c := newCompanionClient(t, Config{ProfileDir: profile})
	engine := filepath.Join(profile, "engine")
	writeFile(t, filepath.Join(engine, "stale.txt"), "old")

	src := filepath.Join(t.TempDir(), "engine.zip")
	os.WriteFile(src, buildZip(t, map[string]string{
		"companion-v1/companion-service.jar":  "JAR",
		"companion-v1/lib-unidbg/libx.so":     "so",
		"companion-v1/pyshell/run.py":         "py",
		"companion-v1/bcprov-jdk18on-1.0.jar": "bc",
	}), 0o644)
	st, err := c.InstallCompanion(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Installed || st.EngineDir != engine || !st.HasUnidbg || !st.HasPyShell {
		t.Fatalf("local install = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(engine, companionJar)); string(b) != "JAR" {
		t.Fatalf("jar should land at the engine root, got %q", b)
	}
	if _, err := os.Stat(filepath.Join(engine, "stale.txt")); !os.IsNotExist(err) {
		t.Fatal("install should replace the old engine dir")
	}

	flat := buildZip(t, map[string]string{"companion-service.jar": "JAR2", "README": "r"})
	dl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(flat)))
		w.Write(flat)
	}))
	defer dl.Close()
	var lastDone, lastTotal int64
	if _, err := c.InstallCompanion(ctx, dl.URL+"/engine.zip", func(done, total int64) { lastDone, lastTotal = done, total }); err != nil {
		t.Fatal(err)
	}
	if lastDone != int64(len(flat)) || lastTotal != int64(len(flat)) {
		t.Fatalf("progress %d/%d, want %d", lastDone, lastTotal, len(flat))
	}
	if b, _ := os.ReadFile(filepath.Join(engine, companionJar)); string(b) != "JAR2" {
		t.Fatalf("http install jar = %q", b)
	}

	for name, files := range map[string]map[string]string{
		"zipslip":  {"companion-service.jar": "x", "../evil.txt": "pwned"},
		"absolute": {"companion-service.jar": "x", "/abs.txt": "pwned"},
		"no jar":   {"README": "r"},
	} {
		bad := filepath.Join(t.TempDir(), "bad.zip")
		os.WriteFile(bad, buildZip(t, files), 0o644)
		if _, err := c.InstallCompanion(ctx, bad, nil); err == nil {
			t.Fatalf("%s archive should be rejected", name)
		}
		if _, err := os.Stat(filepath.Join(profile, "evil.txt")); !os.IsNotExist(err) {
			t.Fatalf("%s wrote outside the engine dir", name)
		}
		if b, _ := os.ReadFile(filepath.Join(engine, companionJar)); string(b) != "JAR2" {
			t.Fatalf("%s should leave the installed engine alone, jar = %q", name, b)
		}
	}
	if _, err := newCompanionClient(t, Config{}).InstallCompanion(ctx, src, nil); err == nil {
		t.Fatal("install without a target dir should fail")
	}
}

func TestInstallOfficialEngine(t *testing.T) {
	ctx := context.Background()
	profile := t.TempDir()
	c := newCompanionClient(t, Config{ProfileDir: profile})
	engine := filepath.Join(profile, "engine")

	pkg := buildZip(t, map[string]string{"companion-service.jar": "OFFICIAL", "jre/bin/java": "j"})
	good := sha256.Sum256(pkg)
	sum := hex.EncodeToString(good[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tvbox-engine.json":
			fmt.Fprintf(w, `{"packages":{%q:{"url":"http://%s/engine.zip","sha256":%q}}}`, runtime.GOOS+"-"+runtime.GOARCH, r.Host, sum)
		case "/engine.zip":
			w.Write(pkg)
		}
	}))
	defer srv.Close()
	old := engineManifestURL
	engineManifestURL = srv.URL + "/tvbox-engine.json"
	defer func() { engineManifestURL = old }()

	if _, err := c.InstallCompanion(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(engine, companionJar)); string(b) != "OFFICIAL" {
		t.Fatalf("official install jar = %q", b)
	}

	sum = strings.Repeat("0", 64)
	if _, err := c.InstallCompanion(ctx, "", nil); err == nil || !strings.Contains(err.Error(), "不完整") {
		t.Fatalf("checksum mismatch err = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(engine, companionJar)); string(b) != "OFFICIAL" {
		t.Fatalf("a bad download should leave the installed engine alone, jar = %q", b)
	}
}

// fakeJava writes a shell script standing in for java: it logs its args,
// prints the ready line with port, and exits when stdin closes.
func fakeJava(t *testing.T, port int, body string) (javaPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "launches.log")
	if body == "" {
		body = fmt.Sprintf("echo booting\necho '[COMPANION_READY] PORT=%d'\ncat >/dev/null\n", port)
	}
	javaPath = writeExec(t, filepath.Join(dir, "java"), fmt.Sprintf("#!/bin/sh\necho \"$*\" >> '%s'\n%s", logPath, body))
	return javaPath, logPath
}

func launches(t *testing.T, logPath string) []string {
	t.Helper()
	b, _ := os.ReadFile(logPath)
	if s := strings.TrimSpace(string(b)); s != "" {
		return strings.Split(s, "\n")
	}
	return nil
}

func setIdle(c *Client, d time.Duration) {
	m := c.companion()
	m.mu.Lock()
	m.idleTimeout = d
	m.mu.Unlock()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCompanionLocalProcessLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake java is a shell script")
	}
	fake := newFakeCompanion(t)
	engine := t.TempDir()
	writeFile(t, filepath.Join(engine, companionJar), "jar")
	java, logPath := fakeJava(t, fake.port, "")
	c := newCompanionClient(t, Config{ProxyURL: "http://127.0.0.1:1"})
	c.ConfigureCompanion(engine, java, "")
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.StartCompanion(ctx); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	got := launches(t, logPath)
	if len(got) != 1 {
		t.Fatalf("concurrent starts launched %d processes", len(got))
	}
	args := got[0]
	wantArgs := fmt.Sprintf("-Djava.awt.headless=true -Djava.net.useSystemProxies=false -Xverify:all -Xms24m -Xmx768m -XX:MaxMetaspaceSize=128m -XX:+UseSerialGC -XX:MaxHeapFreeRatio=30 -XX:MinHeapFreeRatio=10 -Djava.security.manager=allow -jar %s --port=0 --stdin-watch=on --parent-pid=%d --fallback-proxy=http://127.0.0.1:1",
		filepath.Join(engine, companionJar), os.Getpid())
	if args != wantArgs {
		t.Fatalf("args = %q\nwant %q", args, wantArgs)
	}
	st := c.CompanionStatus()
	if !st.Running || st.Port != fake.port || st.Version != "1.2.3" || st.BaseURL != fake.srv.URL {
		t.Fatalf("status = %+v", st)
	}

	// A crashed engine is relaunched on the next call.
	c.companion().mu.Lock()
	proc := c.companion().proc
	c.companion().mu.Unlock()
	proc.cmd.Process.Kill()
	waitFor(t, "crash to clear running state", func() bool { return !c.CompanionStatus().Running })
	if st := c.CompanionStatus(); !strings.Contains(st.Err, "意外退出") {
		t.Fatalf("crash err = %q", st.Err)
	}
	if _, err := c.Home(ctx, spiderSite); err != nil {
		t.Fatal(err)
	}
	if n := len(launches(t, logPath)); n != 2 {
		t.Fatalf("after crash launches = %d", n)
	}

	c.companion().mu.Lock()
	proc = c.companion().proc
	c.companion().mu.Unlock()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("Close returned before the process exited")
	}
	if c.CompanionStatus().Running || fake.count(func(f *fakeCompanion) int { return f.shutdowns }) != 1 {
		t.Fatal("Close should POST /shutdown and clear running state")
	}
}

func TestCompanionIdleReclaim(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow timeout test in short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("fake java is a shell script")
	}
	fake := newFakeCompanion(t)
	engine := t.TempDir()
	writeFile(t, filepath.Join(engine, companionJar), "jar")
	java, _ := fakeJava(t, fake.port, "")
	c := newCompanionClient(t, Config{})
	c.ConfigureCompanion(engine, java, "")
	setIdle(c, 150*time.Millisecond)

	if _, err := c.StartCompanion(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A stream served by the engine's own proxy keeps it alive.
	resp, err := c.MediaClient().Get(fake.srv.URL + "/java-proxy")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(500 * time.Millisecond)
	if !c.CompanionStatus().Running {
		t.Fatal("engine reclaimed while a proxied stream was open")
	}
	resp.Body.Close()
	waitFor(t, "idle reclaim to POST /shutdown", func() bool {
		return fake.count(func(f *fakeCompanion) int { return f.shutdowns }) == 1
	})
	if c.CompanionStatus().Running {
		t.Fatal("reclaimed engine still reported running")
	}
}

func TestCompanionHoldForEmbeddedProxyPorts(t *testing.T) {
	c := newCompanionClient(t, Config{})
	p := &companionProc{
		baseURL: "http://127.0.0.1:49510",
		port:    49510,
		idle:    time.NewTimer(time.Hour),
	}
	defer p.idle.Stop()
	c.companion().mu.Lock()
	c.companion().proc = p
	c.companion().mu.Unlock()
	defer func() {
		c.companion().mu.Lock()
		c.companion().proc = nil
		c.companion().mu.Unlock()
	}()

	for _, host := range []string{"127.0.0.1:49510", "127.0.0.1:5001", "127.0.0.1:9979", "127.0.0.1:9978", "localhost:6677"} {
		rel := c.companion().holdForMedia(host)
		if rel == nil {
			t.Fatalf("holdForMedia(%q) = nil, want non-nil release", host)
		}
		if p.inflight != 1 {
			t.Fatalf("holdForMedia(%q) inflight = %d, want 1", host, p.inflight)
		}
		rel()
		if p.inflight != 0 {
			t.Fatalf("after release(%q) inflight = %d, want 0", host, p.inflight)
		}
	}
	if rel := c.companion().holdForMedia("127.0.0.1:5244"); rel != nil {
		rel()
		t.Fatal("unrelated local port 5244 should not hold companion")
	}
}

func TestCompanionLaunchFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow timeout test in short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("fake java is a shell script")
	}
	engine := t.TempDir()
	writeFile(t, filepath.Join(engine, companionJar), "jar")

	crash, _ := fakeJava(t, 0, "echo 'Error: Unable to access jarfile boom'\nexit 1\n")
	c := newCompanionClient(t, Config{})
	c.ConfigureCompanion(engine, crash, "")
	if _, err := c.StartCompanion(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("early exit err = %v", err)
	}

	hang, _ := fakeJava(t, 0, "echo still-loading\ncat >/dev/null\n")
	c.ConfigureCompanion(engine, hang, "")
	c.companion().mu.Lock()
	c.companion().readyTimeout = 2 * time.Second // macOS vets a new script's first exec for up to ~0.7s
	c.companion().mu.Unlock()
	start := time.Now()
	st, err := c.StartCompanion(context.Background())
	if err == nil || !strings.Contains(err.Error(), "未就绪") || !strings.Contains(err.Error(), "still-loading") || st.Running {
		t.Fatalf("ready timeout err = %v status %+v", err, st)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("hung process was not stopped promptly: %v", time.Since(start))
	}
}

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, p, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeExec(t *testing.T, p, body string) string {
	t.Helper()
	writeFile(t, p, body)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}
