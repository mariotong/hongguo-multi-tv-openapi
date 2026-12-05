package core

import (
	"encoding/json"
	"os"
	"sync"
	"time"

	"douyin/internal/hub"
)

// hiddenStore is the history entries the TV deleted one by one, which the
// hub's log has no way to drop: each stays hidden until watched again.
type hiddenStore struct {
	path string
	mu   sync.Mutex
	at   map[string]time.Time // Item.Key -> when hidden
}

func openHidden(path string) *hiddenStore {
	h := &hiddenStore{path: path, at: map[string]time.Time{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &h.at)
	}
	return h
}

func (h *hiddenStore) hide(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at[key] = time.Now()
	if b, err := json.Marshal(h.at); err == nil {
		_ = writeFileAtomic(h.path, b)
	}
}

// filter drops the hidden items not watched since they were hidden.
func (h *hiddenStore) filter(items []hub.Item) []hub.Item {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.at) == 0 {
		return items
	}
	out := items[:0:0]
	for _, it := range items {
		if at, ok := h.at[it.Key()]; ok && !it.WatchedAt.After(at) {
			continue
		}
		out = append(out, it)
	}
	return out
}
