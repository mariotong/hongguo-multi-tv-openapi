package core

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"douyin/internal/bili"
)

func danmakuTestReply(segment int) []byte {
	elem := binary.AppendUvarint([]byte{0x10}, uint64((segment-1)*360000+10000))
	elem = append(elem, 0x18, 1, 0x3a, 4, 't', 'e', 's', 't')
	return append([]byte{0x0a, byte(len(elem))}, elem...)
}

func newDanmakuPerfMode(t testing.TB, server *httptest.Server) *biliMode {
	t.Helper()
	m := &biliMode{
		svc:     bili.New(bili.Config{BaseURL: server.URL, HTTPClient: server.Client()}),
		details: newAdaptCache[bili.VideoDetail](32),
		danmaku: newAdaptCache[[]bili.Danmaku](4),
	}
	m.details.put(fakeBV, bili.VideoDetail{Pages: []bili.Page{{CID: 42, Duration: 2 * time.Hour}}})
	return m
}

func TestTVDanmakuSegmentCachesByIndex(t *testing.T) {
	var first, second atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/x/frontend/finger/spi" {
			fmt.Fprint(w, `{"code":0,"data":{"b_3":"fixture","b_4":"fixture"}}`)
			return
		}
		switch r.URL.Query().Get("segment_index") {
		case "1":
			first.Add(1)
			w.Write(danmakuTestReply(1))
		case "2":
			if second.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write(danmakuTestReply(2))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	m := newDanmakuPerfMode(t, server)
	for _, seg := range []int{0, 0, 1, 1, 1} {
		out, err := m.Danmaku(t.Context(), fakeBV, 0, seg)
		if seg == 1 && second.Load() == 1 {
			if err == nil {
				t.Fatal("failed segment was treated as an empty success")
			}
			continue
		}
		if err != nil || len(out) != 1 || out[0].TimeSec != float64(seg*360+10) {
			t.Fatalf("segment %d: %v, err=%v", seg, out, err)
		}
	}
	if first.Load() != 1 || second.Load() != 2 {
		t.Fatalf("segment requests = %d, %d", first.Load(), second.Load())
	}
}

func TestTVDouyinLoginReflectsCookieReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cookies.json")
	m := &dyMode{e: &env{profileDir: dir}}
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(path+".new", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path+".new", time.Unix(1, 0), time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	write(`[{"name":"sessionid","value":"fixture"}]`)
	if !m.Info(t.Context()).SignedIn || !m.Auth(t.Context()).SignedIn {
		t.Fatal("login cookie was not detected")
	}
	write(`[{"name":"something","value":"fixture"}]`)
	if m.Info(t.Context()).SignedIn {
		t.Fatal("same-size replacement did not clear login")
	}
	write(`[{"name":"sessionid","value":"fixture"}]`)
	if !m.Info(t.Context()).SignedIn {
		t.Fatal("replacement did not restore login")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if m.Info(t.Context()).SignedIn {
		t.Fatal("deleting the cookie file did not clear login")
	}
}

func BenchmarkTVDanmakuSegment(b *testing.B) {
	var requests, conns, dataBytes atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segment, _ := strconv.Atoi(r.URL.Query().Get("segment_index"))
		if r.URL.Path != "/x/v2/dm/web/seg.so" || segment < 1 || segment > 20 || r.URL.Query().Get("oid") != "42" {
			http.Error(w, "unexpected danmaku request", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		time.Sleep(time.Millisecond)
		data := danmakuTestReply(segment)
		for range 200 {
			n, _ := w.Write(data)
			dataBytes.Add(int64(n))
		}
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		mode := newDanmakuPerfMode(b, server)
		out, err := mode.Danmaku(b.Context(), fakeBV, 0, 0)
		if err != nil || len(out) != 200 || out[0].TimeSec != 10 || out[0].Text != "test" {
			b.Fatalf("unexpected danmaku count %d, err=%v", len(out), err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(requests.Load())/float64(b.N), "HTTP/op")
	b.ReportMetric(float64(conns.Load())/float64(b.N), "TCP/op")
	b.ReportMetric(float64(dataBytes.Load())/float64(b.N), "upstream-B/op")
}

func BenchmarkTVDouyinSignedIn(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "cookies.json")
	var cookies strings.Builder
	cookies.WriteString(`[{"name":"sessionid","value":"fixture"}`)
	for i := range 180 {
		fmt.Fprintf(&cookies, `,{"name":"sample%d","value":%q,"domain":".example.test","path":"/","secure":true}`, i, strings.Repeat("x", 120))
	}
	cookies.WriteByte(']')
	if err := os.WriteFile(path, []byte(cookies.String()), 0600); err != nil {
		b.Fatal(err)
	}
	m := &dyMode{e: &env{profileDir: dir}}
	if !m.Info(b.Context()).SignedIn {
		b.Fatal("fixture did not log in")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !m.Info(b.Context()).SignedIn {
			b.Fatal("lost login")
		}
	}
}
