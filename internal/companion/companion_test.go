package companion

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"douyin/internal/hub"
)

func startPair(t *testing.T, h Handlers) (*Server, *Client) {
	t.Helper()
	s := NewServer(ServerConfig{StateDir: t.TempDir(), Name: "书房电脑"}, h)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c := NewClient(filepath.Join(t.TempDir(), "pair.json"), "tv-1", "客厅电视")
	code, _ := s.NewCode()
	ctx := context.Background()
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if _, err := c.Pair(ctx, "127.0.0.1", s.Port(), wrong); err == nil {
		t.Fatal("a wrong code paired")
	}
	if _, err := c.Pair(ctx, "127.0.0.1", s.Port(), code); err != nil {
		t.Fatalf("pair: %v", err)
	}
	if _, err := c.Pair(ctx, "127.0.0.1", s.Port(), code); err == nil {
		t.Fatal("a spent code paired again")
	}
	return s, c
}

func TestPairExportAndSealedBody(t *testing.T) {
	_, c := startPair(t, Handlers{Export: func(_ context.Context, parts []string) (Export, error) {
		return Export{Files: []File{{Path: "Douyin/bilibili-session.json", Data: []byte(`{"sess":"` + strings.Join(parts, "+") + `"}`)}}}, nil
	}})
	ping, err := c.Ping(context.Background())
	if err != nil || ping.PeerName != "书房电脑" {
		t.Fatalf("ping = %+v, %v", ping, err)
	}
	exp, err := c.Export(context.Background(), PartSessions)
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.Files) != 1 || string(exp.Files[0].Data) != `{"sess":"sessions"}` {
		t.Fatalf("export = %+v", exp)
	}
}

func TestSignedRequestsRejectStrangersAndReplays(t *testing.T) {
	s, c := startPair(t, Handlers{})
	base := "http://127.0.0.1:" + strconv.Itoa(s.Port())
	resp, err := http.Get(base + "/companion/v1/ping")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned ping = %d", resp.StatusCode)
	}
	p, key, _ := c.current()
	auth := authHeader(key, p.DeviceID, http.MethodGet, "/companion/v1/ping", nil, time.Now())
	for i, want := range []int{http.StatusOK, http.StatusUnauthorized} {
		req, _ := http.NewRequest(http.MethodGet, base+"/companion/v1/ping", nil)
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("request %d = %d, want %d", i, resp.StatusCode, want)
		}
		if i == 0 && strings.Contains(string(body), "书房电脑") {
			t.Fatal("the answer is not sealed")
		}
	}
}

func TestHistorySyncIsLastWriteWins(t *testing.T) {
	desk, _ := hub.OpenLog("")
	t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	desk.Record(hub.Item{Source: hub.Bili, ID: "BV1", Episode: 2, Progress: 300 * time.Second, WatchedAt: t0.Add(time.Hour)})
	desk.Record(hub.Item{Source: hub.TVBox, ID: "v1", Episode: 1, Progress: 60 * time.Second, WatchedAt: t0})
	_, c := startPair(t, Handlers{History: desk})
	tv := []hub.Item{
		{Source: hub.Bili, ID: "BV1", Episode: 1, Progress: 900 * time.Second, WatchedAt: t0},                   // older: loses
		{Source: hub.TVBox, ID: "v1", Episode: 3, Progress: 30 * time.Second, WatchedAt: t0.Add(2 * time.Hour)}, // newer: wins
	}
	for range 2 { // idempotent
		merged, err := c.SyncHistory(context.Background(), tv)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]hub.Item{}
		for _, it := range merged {
			got[it.Key()] = it
		}
		if b := got["bili:BV1"]; b.Episode != 2 || b.Progress != 300*time.Second {
			t.Fatalf("bili = %+v, want the desktop's later play", b)
		}
		if v := got["tvbox:v1"]; v.Episode != 3 || v.Progress != 30*time.Second {
			t.Fatalf("tvbox = %+v, want the TV's later play", v)
		}
		if len(merged) != 2 {
			t.Fatalf("merged %d items", len(merged))
		}
	}
}

func TestHandoffReachesTheTV(t *testing.T) {
	s, c := startPair(t, Handlers{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan Event, 1)
	online := make(chan bool, 4)
	go c.Run(ctx, func(ev Event) { got <- ev }, func(on bool) { online <- on })
	select {
	case on := <-online:
		if !on {
			t.Fatal("went offline first")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("event stream never came up")
	}
	if n := s.Handoff(Handoff{Item: hub.Item{Source: hub.Bili, ID: "BV9"}, PositionSec: 42, Episode: 1}); n != 1 {
		t.Fatalf("handoff sent to %d TVs", n)
	}
	select {
	case ev := <-got:
		var h Handoff
		if ev.Type != EvHandoff || json.Unmarshal(ev.Payload, &h) != nil || h.Item.ID != "BV9" || h.PositionSec != 42 {
			t.Fatalf("event = %s %s", ev.Type, ev.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handoff never arrived")
	}
}

func TestEngineRouteForwardsWithTheDeviceKey(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "engine:"+r.URL.Path)
	}))
	defer engine.Close()
	_, c := startPair(t, Handlers{EngineURL: func(context.Context) (string, error) { return engine.URL, nil }})
	resp, err := http.Get(c.EngineURL() + "/health")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "engine:/health" {
		t.Fatalf("engine answered %q", body)
	}
	bad := strings.Replace(c.EngineURL(), "/engine/", "/engine/0", 1)
	resp, err = http.Get(bad + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong engine key = %d", resp.StatusCode)
	}
}

func TestMDNSAnswerRoundTrip(t *testing.T) {
	b, err := mdnsAnswer(7, Peer{ID: "abc", Name: "书房 电脑", Version: Version, Host: "192.168.1.5", Port: 4321})
	if err != nil {
		t.Fatal(err)
	}
	p, ok := parseMDNS(b, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1)})
	if !ok || p.ID != "abc" || p.Host != "192.168.1.5" || p.Port != 4321 || p.Name != "书房 电脑" {
		t.Fatalf("parsed %+v %v", p, ok)
	}
}
