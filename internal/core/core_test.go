package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"douyin/internal/companion"
	"douyin/internal/hub"
)

func startCore(t *testing.T, cfg Config) *Core {
	t.Helper()
	c, err := Start(t.TempDir(), t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
	return c
}

// call does an API request and decodes the answer into out (nil skips).
func call(t *testing.T, c *Core, method, path string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.Info().APIBaseURL+path, rd)
	req.Header.Set("Authorization", "Bearer "+c.Info().Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func dialWS(t *testing.T, c *Core, path string) *websocket.Conn {
	t.Helper()
	u := strings.Replace(c.Info().APIBaseURL, "http://", "ws://", 1) + path + "?token=" + c.Info().Token
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func readEvent(t *testing.T, conn *websocket.Conn, typ string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		var ev struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if err := wsjson.Read(ctx, conn, &ev); err != nil {
			t.Fatalf("waiting for %s: %v", typ, err)
		}
		if ev.Type == typ {
			return ev.Payload
		}
	}
}

func TestAPIRequiresTheTokenAndAnswersTheEnvelope(t *testing.T) {
	c := startCore(t, Config{})
	resp, err := http.Get(c.Info().APIBaseURL + "/api/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Error Error `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&env)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || env.Error.Code != "unauthorized" || env.Error.Action != ActionNone {
		t.Fatalf("no token: %d %+v", resp.StatusCode, env.Error)
	}
	if len(c.Info().Token) != 64 || !strings.HasPrefix(c.Info().MediaBaseURL, "http://127.0.0.1:") {
		t.Fatalf("info = %+v", c.Info())
	}
	var health map[string]any
	if call(t, c, "GET", "/api/v1/health", nil, &health) != 200 || health["ok"] != true {
		t.Fatalf("health = %v", health)
	}
	var ms struct{ Modes []ModeInfo }
	call(t, c, "GET", "/api/v1/modes", nil, &ms)
	if len(ms.Modes) != 7 || ms.Modes[0].ID != ModeTVBox || ms.Modes[0].AccentColor != "#0EA5E9" {
		t.Fatalf("modes = %+v", ms.Modes)
	}
	if st := call(t, c, "GET", "/api/v1/modes/nope/feed", nil, &env); st != 404 || env.Error.Code != "not_found" {
		t.Fatalf("unknown mode: %d %+v", st, env.Error)
	}
}

// After a restart only the mode opened is built; a saved login of another
// mode still shows in the mode list and the accounts (#8).
func TestSavedLoginShowsBeforeModeIsOpened(t *testing.T) {
	c := startCore(t, Config{})
	path := filepath.Join(filepath.Dir(c.env.profileDir), "Douyin", "cookies.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[{"name":"sessionid","value":"fixture"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var ms struct{ Modes []ModeInfo }
	call(t, c, "GET", "/api/v1/modes", nil, &ms)
	for _, m := range ms.Modes {
		if m.SignedIn != (m.ID == ModeDouyin) {
			t.Fatalf("%s signedIn = %v", m.ID, m.SignedIn)
		}
	}
	var auth struct{ Modes map[Mode]AuthState }
	call(t, c, "GET", "/api/v1/auth/status", nil, &auth)
	if !auth.Modes[ModeDouyin].SignedIn || auth.Modes[ModeBili].SignedIn {
		t.Fatalf("auth = %+v", auth.Modes)
	}
	if c.modes[ModeBili].loaded() != nil {
		t.Fatal("listing logins built a mode never signed in")
	}
}

func TestSettingsPatchAndProxyValidation(t *testing.T) {
	c := startCore(t, Config{})
	var s Settings
	call(t, c, "PUT", "/api/v1/settings", map[string]any{"danmakuArea": 0.5, "tiktokRegion": "JP"}, &s)
	if s.DanmakuArea != 0.5 || s.TikTokRegion != "JP" || !s.AutoNext {
		t.Fatalf("patched = %+v", s)
	}
	var env struct{ Error Error }
	if st := call(t, c, "PUT", "/api/v1/settings", map[string]any{"proxyUrl": "ftp://x"}, &env); st != 400 {
		t.Fatalf("bad proxy accepted: %d", st)
	}
	call(t, c, "GET", "/api/v1/settings", nil, &s)
	if s.ProxyURL != "" || s.DanmakuArea != 0.5 {
		t.Fatalf("after a rejected patch: %+v", s)
	}
}

func TestPickLANIP(t *testing.T) {
	const up = net.FlagUp | net.FlagBroadcast
	iface := func(name string, flags net.Flags, ips ...string) lanIface {
		i := lanIface{name: name, flags: flags}
		for _, ip := range ips {
			i.addrs = append(i.addrs, &net.IPNet{IP: net.ParseIP(ip)})
		}
		return i
	}
	for _, tc := range []struct {
		name   string
		route  string
		ifaces []lanIface
		want   string
	}{
		{"benchmark tunnel route", "198.18.0.1", []lanIface{
			iface("tun0", net.FlagUp|net.FlagPointToPoint, "198.18.0.1"),
			iface("wlan0", up, "192.168.1.50"),
		}, "192.168.1.50"},
		{"private tunnel route", "172.19.0.1", []lanIface{
			iface("utun4", net.FlagUp|net.FlagPointToPoint, "172.19.0.1"),
			iface("en0", up, "192.168.3.10"),
		}, "192.168.3.10"},
		{"private route on second LAN", "10.0.0.5", []lanIface{
			iface("en0", up, "192.168.1.10"),
			iface("en1", up, "10.0.0.5"),
		}, "10.0.0.5"},
		{"unassigned route", "10.0.0.99", []lanIface{
			iface("enp2s0", up, "10.0.0.5"),
			iface("wlp3s0", up, "192.168.1.10"),
		}, "192.168.1.10"},
		{"private before CGNAT route", "100.64.0.5", []lanIface{
			iface("eth0", up, "100.64.0.5", "172.16.2.3"),
		}, "172.16.2.3"},
		{"CGNAT before public route", "203.0.113.5", []lanIface{
			iface("eth0", up, "203.0.113.5", "100.127.255.254"),
		}, "100.127.255.254"},
		{"other unicast without a route", "", []lanIface{
			iface("Local Area Connection", up, "203.0.113.5"),
		}, "203.0.113.5"},
		{"only link-local and benchmark addresses", "198.18.0.1", []lanIface{
			iface("eth0", up, "169.254.3.4", "198.18.0.1", "198.19.255.254"),
		}, "127.0.0.1"},
		{"no unicast IPv4", "", []lanIface{
			iface("eth0", up, "0.0.0.0", "127.0.0.2", "224.0.0.1", "255.255.255.255", "fd00::1"),
		}, "127.0.0.1"},
		{"real bridge is the only LAN", "192.168.2.20", []lanIface{
			iface("bridge0", up, "192.168.2.20"),
			iface("utun3", net.FlagUp|net.FlagPointToPoint, "172.19.0.1"),
		}, "192.168.2.20"},
		{"real LAN before routed bridge", "10.1.0.2", []lanIface{
			iface("bridge100", up, "10.1.0.2"),
			iface("en0", up, "192.168.1.8"),
		}, "192.168.1.8"},
		{"no eligible interface", "", []lanIface{
			iface("eth0", net.FlagBroadcast, "10.0.0.1"),
			iface("vpn0", net.FlagUp|net.FlagPointToPoint, "10.0.0.2"),
			iface("pseudo0", net.FlagUp|net.FlagLoopback, "10.0.0.3"),
			iface("TAP-Windows", up, "10.0.0.4"),
		}, "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pickLANIP(net.ParseIP(tc.route), tc.ifaces); got != tc.want {
				t.Errorf("pickLANIP(%q) = %s, want %s", tc.route, got, tc.want)
			}
		})
	}
}

func TestPhoneRemotePushesEventsToTheTV(t *testing.T) {
	c := startCore(t, Config{EnableRemoteWeb: true})
	remote := c.Info().RemoteWebURL
	if !strings.Contains(remote, "/remote?k=") {
		t.Fatalf("remoteWebUrl = %q", remote)
	}
	// The QR code's URL serves the page; a guess does not.
	resp, err := http.Get(remote)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Contains(page, []byte("MyDouyin 手机助手")) || len(page) > 30<<10 {
		t.Fatalf("page: %d, %d bytes", resp.StatusCode, len(page))
	}
	base, key, _ := strings.Cut(remote, "/remote?k=")
	if resp, _ := http.Get(base + "/remote?k=wrong"); resp.StatusCode != 403 {
		t.Fatalf("wrong key = %d", resp.StatusCode)
	}
	events := dialWS(t, c, "/api/v1/events")
	push := func(path string, body any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", base+"/remote/api/"+path, bytes.NewReader(b))
		req.Header.Set("X-Remote-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	push("search", map[string]string{"query": "三体", "mode": "bili"})
	if p := readEvent(t, events, EvRemoteSearch); p["query"] != "三体" || p["mode"] != "bili" {
		t.Fatalf("search event = %v", p)
	}
	push("open", map[string]string{"text": "【标题】 https://www.bilibili.com/video/BV1xx411c7mD?share=1"})
	if p := readEvent(t, events, EvRemoteOpen); p["source"] != "bili" || p["id"] != "BV1xx411c7mD" {
		t.Fatalf("open event = %v", p)
	}
	push("key", map[string]string{"key": "ok"})
	if p := readEvent(t, events, EvRemoteKey); p["key"] != "ok" {
		t.Fatalf("key event = %v", p)
	}
	if st := push("key", map[string]string{"key": "power"}); st != 400 {
		t.Fatalf("unknown key = %d", st)
	}
	push("proxy", map[string]string{"proxyUrl": "socks5://192.168.1.2:1080"})
	if p := readEvent(t, events, EvRemoteProxy); p["proxyUrl"] != "socks5://192.168.1.2:1080" {
		t.Fatalf("proxy event = %v", p)
	}
}

func TestParseOpen(t *testing.T) {
	for in, want := range map[string]openTarget{
		"https://youtu.be/dQw4w9WgXcQ?si=x":                   {Source: ModeYouTube, ID: "dQw4w9WgXcQ"},
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=10":    {Source: ModeYouTube, ID: "dQw4w9WgXcQ"},
		"https://youtube.com/shorts/dQw4w9WgXcQ":              {Source: ModeYouTube, ID: "dQw4w9WgXcQ"},
		"av170001":                                            {Source: ModeBili, ID: "av170001"},
		"7.48 复制打开抖音 https://v.douyin.com/iRNBho6u/ 看看":       {Source: ModeDouyin, URL: "https://v.douyin.com/iRNBho6u/"},
		"https://www.douyin.com/video/7300000000000000001":    {Source: ModeDouyin, ID: "7300000000000000001", URL: "https://www.douyin.com/video/7300000000000000001"},
		"https://www.tiktok.com/@a/video/7300000000000000002": {Source: ModeTikTok, ID: "7300000000000000002", URL: "https://www.tiktok.com/@a/video/7300000000000000002"},
		"http://192.168.1.5/movie.m3u8":                       {Source: ModeTVBox, URL: "http://192.168.1.5/movie.m3u8"},
	} {
		if got, ok := parseOpen(in); !ok || got != want {
			t.Errorf("parseOpen(%q) = %+v %v, want %+v", in, got, ok, want)
		}
	}
	if _, ok := parseOpen("流浪地球"); ok {
		t.Error("a plain search word parsed as a link")
	}
}

func TestNativeBridgeRoundTrip(t *testing.T) {
	c := startCore(t, Config{})
	conn := dialWS(t, c, "/api/v1/native/bridge")
	go func() { // the Android app's side
		ctx := context.Background()
		for {
			var req bridgeRequest
			if err := wsjson.Read(ctx, conn, &req); err != nil {
				return
			}
			p := req.Params.(map[string]any)
			_ = wsjson.Write(ctx, conn, map[string]any{"id": req.ID, "result": map[string]any{
				"value": `{"echo":` + jsonString(p["url"].(string)) + `}`, "cookies": "sessionid=abc; ttwid=1",
			}})
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !c.env.bridge.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	w := c.env.Web("douyin")
	v, err := w.Eval(context.Background(), "return 1")
	if err != nil || string(v) != `{"echo":"https://www.douyin.com/?recommend=1"}` {
		t.Fatalf("eval = %s, %v", v, err)
	}
	cs, err := w.Cookies()
	if err != nil || len(cs) != 2 || cs[0].Name != "sessionid" || cs[0].Domain != ".douyin.com" {
		t.Fatalf("cookies = %+v, %v", cs, err)
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestWebWithoutCompanionOrBridgeAsksForTheCompanion(t *testing.T) {
	c := startCore(t, Config{})
	_, err := c.env.Web("tiktok").Eval(context.Background(), "return 1")
	if e := asError(err); e.Action != ActionCompanion {
		t.Fatalf("err = %+v", e)
	}
}

func TestProgressGoesToHistoryAndDeleteHidesIt(t *testing.T) {
	c := startCore(t, Config{})
	card := MediaCard{Source: ModeBili, ID: "BV1xx411c7mD", Title: "标题", Cover: c.env.ImageURL(ModeBili, "https://i0.hdslb.com/a.jpg")}
	call(t, c, "POST", "/api/v1/play/progress", ProgressReport{Card: card, PositionSec: 145, DurationSec: 620}, nil)
	var h struct{ Items []MediaCard }
	call(t, c, "GET", "/api/v1/hub/history?limit=10", nil, &h)
	if len(h.Items) != 1 || h.Items[0].ProgressSec != 145 || h.Items[0].WatchedAt == nil ||
		!strings.Contains(h.Items[0].Cover, "/api/v1/image?") || !strings.Contains(h.Items[0].Cover, "hdslb.com") {
		t.Fatalf("history = %+v", h.Items)
	}
	if got := c.env.hub.Recent(0)[0].Cover; got != "https://i0.hdslb.com/a.jpg" {
		t.Fatalf("hub keeps %q, want the site's cover", got)
	}
	call(t, c, "DELETE", "/api/v1/hub/history?source=bili&id=BV1xx411c7mD", nil, nil)
	call(t, c, "GET", "/api/v1/hub/history", nil, &h)
	if len(h.Items) != 0 {
		t.Fatalf("after delete: %+v", h.Items)
	}
}

// TestCompanionPairSyncAndHandoff pairs the core with a real desktop
// companion server: the pairing brings the desktop's sessions, settings and
// history over, and the TV plays the episode named by the desktop's handoff.
func TestCompanionPairSyncAndHandoff(t *testing.T) {
	desk, _ := hub.OpenLog("")
	desk.Record(hub.Item{Source: hub.Bili, ID: "BV9", Title: "桌面看的", Progress: 90 * time.Second, WatchedAt: time.Now().Add(-time.Minute)})
	srv := companion.NewServer(companion.ServerConfig{StateDir: t.TempDir(), Name: "书房电脑"}, companion.Handlers{
		History: desk,
		Export: func(context.Context, []string) (companion.Export, error) {
			return companion.Export{Files: []companion.File{
				{Path: "Douyin/bilibili-session.json", Data: []byte(`{"SESSDATA":"x"}`)},
				{Path: "Douyin/settings.json", Data: []byte(`{"proxyUrl":"http://10.0.0.2:7890","tiktokRegion":"JP"}`)},
				{Path: "../escape.json", Data: []byte(`{}`)},
			}}, nil
		},
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := startCore(t, Config{DeviceID: "tv-test", DeviceName: "客厅电视"})
	events := dialWS(t, c, "/api/v1/events")
	code, _ := srv.NewCode()
	var paired map[string]any
	if st := call(t, c, "POST", "/api/v1/companion/pair", map[string]any{"host": "127.0.0.1", "port": srv.Port(), "code": code}, &paired); st != 200 || paired["peerName"] != "书房电脑" {
		t.Fatalf("pair: %d %v", st, paired)
	}
	if p := readEvent(t, events, EvToast); !strings.Contains(p["message"].(string), "已从电脑同步 2 项") {
		t.Fatalf("sync toast = %v", p)
	}
	sess, err := os.ReadFile(filepath.Join(c.env.profileDir, "bilibili-session.json"))
	if err != nil || string(sess) != `{"SESSDATA":"x"}` {
		t.Fatalf("session = %s, %v", sess, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(c.env.profileDir)), "escape.json")); err == nil {
		t.Fatal("a path outside the config dir was written")
	}
	if s := c.env.settings.Get(); s.ProxyURL != "http://10.0.0.2:7890" || s.TikTokRegion != "JP" {
		t.Fatalf("settings = %+v", s)
	}
	found := false
	for _, it := range c.env.hub.Recent(0) {
		found = found || it.ID == "BV9"
	}
	if !found {
		t.Fatal("the desktop's history did not come over")
	}
	deadline := time.Now().Add(10 * time.Second)
	for srv.Online() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	for _, tc := range []struct {
		name                 string
		count, number, index int
	}{
		{"movie", 1, 1, 0},
		{"series first", 3, 1, 0},
		{"series last", 3, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fakeTVBox(t, tc.count)
			api := apiClient{t: t, base: c.Info().APIBaseURL, tok: c.Info().Token}
			api.do("POST", "/api/v1/tvbox/sources", TVSourceInput{Kind: "sub", URL: source.URL + "/config.json"}, nil)

			it := hub.Item{Source: hub.TVBox, ID: "cms::42", Episode: tc.number, Progress: 42 * time.Second}
			if srv.Handoff(companion.Handoff{Item: it, Episode: tc.index, PositionSec: 42}) != 1 {
				t.Fatal("the TV's event stream is not up")
			}
			p := readEvent(t, events, EvHandoff)
			card := p["card"].(map[string]any)
			if card["id"] != it.ID || card["source"] != string(it.Source) || card["episode"] != float64(tc.number) ||
				p["episode"] != float64(tc.index) || p["positionSec"] != float64(42) {
				t.Fatalf("handoff = %v", p)
			}
			req := PlayRequest{Source: Mode(card["source"].(string)), ID: card["id"].(string), EpisodeIndex: int(p["episode"].(float64))}
			var session PlaySession
			api.do("POST", "/api/v1/play", req, &session)
			if len(session.Episodes) != tc.count || session.CurrentEpisodeIndex != tc.index || !strings.HasPrefix(session.Subtitle, fmt.Sprintf("第%d集", tc.number)) {
				t.Fatalf("played %q at index %d of %d episodes", session.Subtitle, session.CurrentEpisodeIndex, len(session.Episodes))
			}
		})
	}
	var st map[string]any
	call(t, c, "GET", "/api/v1/companion/status", nil, &st)
	if st["paired"] != true || st["online"] != true {
		t.Fatalf("status = %v", st)
	}
}
