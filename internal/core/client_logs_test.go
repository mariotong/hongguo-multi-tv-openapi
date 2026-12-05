package core

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A client's uploaded batches are kept in order and read back by day and client.
func TestClientLogsAreKeptPerClientAndRead(t *testing.T) {
	c := startCore(t, Config{})
	batch := map[string]any{
		"device":  map[string]any{"model": "MiBox"},
		"entries": []any{map[string]any{"t": 1, "tag": "key", "msg": "OK down"}, map[string]any{"t": 2, "tag": "key", "msg": "OK up"}},
	}
	for range 2 {
		if code := call(t, c, "POST", "/api/v1/logs?clientId=tv-1", batch, nil); code != http.StatusOK {
			t.Fatalf("upload: HTTP %d", code)
		}
	}
	var list struct{ Clients []string }
	call(t, c, "GET", "/api/v1/logs", nil, &list)
	if len(list.Clients) != 1 || list.Clients[0] != "tv-1" {
		t.Fatalf("clients = %v", list.Clients)
	}
	var got struct{ Lines []map[string]any }
	call(t, c, "GET", "/api/v1/logs?client=tv-1&tail=4", nil, &got)
	if len(got.Lines) != 4 || got.Lines[1]["device"] == nil || got.Lines[3]["msg"] != "OK up" {
		t.Fatalf("lines = %v", got.Lines)
	}
}

// The sweep drops days past the keep window, then the oldest while over the cap, never today's.
func TestClientLogSweep(t *testing.T) {
	dir := t.TempDir()
	l := &clientLogs{dir: dir}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)
	write := func(day string, size int) {
		os.MkdirAll(filepath.Join(dir, day), 0o755)
		os.WriteFile(filepath.Join(dir, day, "tv.jsonl"), make([]byte, size), 0o644)
	}
	write("2026-12-01", 10)
	write("2026-12-18", clientLogMaxBytes/2)
	write("2026-12-19", clientLogMaxBytes/2)
	write("2026-12-20", 10)
	l.sweep(now)
	var left []string
	days, _ := os.ReadDir(dir)
	for _, d := range days {
		left = append(left, d.Name())
	}
	if b, _ := json.Marshal(left); string(b) != `["2026-12-19","2026-12-20"]` {
		t.Fatalf("left %s", b)
	}
}
