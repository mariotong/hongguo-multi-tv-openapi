package core

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The TV app uploads what it did (keys, pages, requests, playback, errors) in
// batches. They are kept as JSON lines per day and client under
// dataDir/client-logs/<YYYY-MM-DD>/<client>.jsonl, and swept away after
// clientLogKeepDays or, oldest day first, past clientLogMaxBytes.

const (
	clientLogKeepDays   = 7
	clientLogMaxBytes   = 512 << 20
	clientLogMaxEntries = 1000 // a batch
	clientLogSweepEvery = time.Hour
	clientLogTailMax    = 5000
)

type clientLogs struct {
	dir  string
	mu   sync.Mutex
	stop chan struct{}
}

func openClientLogs(dir string) *clientLogs {
	l := &clientLogs{dir: dir, stop: make(chan struct{})}
	go func() {
		t := time.NewTicker(clientLogSweepEvery)
		defer t.Stop()
		for {
			l.sweep(time.Now())
			select {
			case <-t.C:
			case <-l.stop:
				return
			}
		}
	}()
	return l
}

func (l *clientLogs) close() { close(l.stop) }

type clientLogBatch struct {
	Device  json.RawMessage   `json:"device"`
	Entries []json.RawMessage `json:"entries"`
}

// clientLogName keeps a client id usable as a file name.
func clientLogName(id string) string {
	id = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return -1
	}, id)
	if len(id) > 64 {
		id = id[:64]
	}
	if id == "" {
		return "anon"
	}
	return id
}

// POST /logs appends a batch: a line naming the device and when it came, then its entries.
func (c *Core) uploadLogs(r *http.Request) (any, error) {
	var b clientLogBatch
	if err := decodeBody(r, &b); err != nil {
		return nil, err
	}
	if len(b.Entries) > clientLogMaxEntries {
		b.Entries = b.Entries[len(b.Entries)-clientLogMaxEntries:]
	}
	now := time.Now()
	head, _ := json.Marshal(map[string]any{"batch": now.UnixMilli(), "ip": clientIP(r), "device": b.Device})
	l := c.logs
	dir := filepath.Join(l.dir, now.Format("2006-01-02"))
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, clientLogName(parseRequestAuth(r).clientID)+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	w.Write(head)
	w.WriteByte('\n')
	for _, e := range b.Entries {
		w.Write(compactJSON(e))
		w.WriteByte('\n')
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	return map[string]int{"stored": len(b.Entries)}, nil
}

// compactJSON keeps an entry on one line.
func compactJSON(raw json.RawMessage) []byte {
	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		q, _ := json.Marshal(string(raw))
		return q
	}
	return out.Bytes()
}

func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); ip != "" {
		return ip
	}
	return r.RemoteAddr
}

// GET /logs?date=YYYY-MM-DD&client=ID&tail=N is the last N lines of a client's
// log that day; without client, the clients that logged that day.
func (c *Core) readLogs(r *http.Request) (any, error) {
	q := r.URL.Query()
	date := q.Get("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return nil, errBadRequest("date 要写成 YYYY-MM-DD")
	}
	dir := filepath.Join(c.logs.dir, date)
	client := q.Get("client")
	if client == "" {
		names, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		clients := []string{}
		for _, n := range names {
			clients = append(clients, strings.TrimSuffix(filepath.Base(n), ".jsonl"))
		}
		return map[string]any{"date": date, "clients": clients}, nil
	}
	tail := 500
	if n, err := strconv.Atoi(q.Get("tail")); err == nil && n > 0 {
		tail = min(n, clientLogTailMax)
	}
	c.logs.mu.Lock()
	data, err := os.ReadFile(filepath.Join(dir, clientLogName(client)+".jsonl"))
	c.logs.mu.Unlock()
	if os.IsNotExist(err) {
		return nil, errNotFound("这一天没有这个客户端的日志")
	} else if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	lines = lines[max(0, len(lines)-tail):]
	out := make([]json.RawMessage, len(lines))
	for i, s := range lines {
		out[i] = json.RawMessage(s)
	}
	return map[string]any{"date": date, "client": client, "lines": out}, nil
}

// sweep drops days older than clientLogKeepDays, then the oldest days while
// the rest is over clientLogMaxBytes; today's is kept regardless.
func (l *clientLogs) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	days, _ := os.ReadDir(l.dir)
	type day struct {
		name string
		size int64
	}
	var kept []day
	cutoff := now.AddDate(0, 0, -clientLogKeepDays).Format("2006-01-02")
	for _, d := range days {
		if _, err := time.Parse("2006-01-02", d.Name()); err != nil || !d.IsDir() {
			continue
		}
		if d.Name() < cutoff {
			os.RemoveAll(filepath.Join(l.dir, d.Name()))
			continue
		}
		var size int64
		files, _ := os.ReadDir(filepath.Join(l.dir, d.Name()))
		for _, f := range files {
			if info, err := f.Info(); err == nil {
				size += info.Size()
			}
		}
		kept = append(kept, day{d.Name(), size})
	}
	slices.SortFunc(kept, func(a, b day) int { return strings.Compare(a.name, b.name) })
	var total int64
	for _, d := range kept {
		total += d.size
	}
	today := now.Format("2006-01-02")
	for _, d := range kept {
		if total <= clientLogMaxBytes || d.name == today {
			break
		}
		os.RemoveAll(filepath.Join(l.dir, d.name))
		total -= d.size
	}
}
