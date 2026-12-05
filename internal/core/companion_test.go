package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"douyin/internal/companion"
	"douyin/internal/hub"
	"douyin/internal/tvbox"
)

func newTVBoxImportCore(t *testing.T) *Core {
	t.Helper()
	return &Core{
		env:   &env{profileDir: filepath.Join(t.TempDir(), "Douyin"), cacheDir: t.TempDir(), settings: openSettings("", "", "")},
		modes: map[Mode]*lazyMode{ModeTVBox: {mode: ModeTVBox}},
	}
}

func tvboxImportFiles(id string) []companion.File {
	return []companion.File{
		{
			Path: "Douyin/tvbox/tvbox-state.json",
			Data: fmt.Appendf(nil, `{"activeSubId":%q,"subscriptions":[{"id":%q,"url":%q}]}`, id, id, "https://"+id+".example/config"),
		},
		{Path: "Douyin/tvbox/tvbox-favorites.json", Data: fmt.Appendf(nil, `[{"siteKey":%q,"vodId":"favorite"}]`, id)},
		{Path: "Douyin/tvbox/tvbox-history.json", Data: fmt.Appendf(nil, `[{"siteKey":%q,"vodId":"series","episodeIdx":4,"position":90000000000}]`, id)},
	}
}

func TestImportFilesTVBox(t *testing.T) {
	c := newTVBoxImportCore(t)
	a, err := c.mode(ModeTVBox)
	if err != nil {
		t.Fatal(err)
	}
	old := a.(*tvboxMode).store
	if _, _, err := old.AddSubscription("TV", "https://tv.example/config"); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ToggleFavorite(tvbox.FavoriteEntry{SiteKey: "tv", VodID: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := old.SaveHistory(tvbox.HistoryEntry{SiteKey: "tv", VodID: "old", EpisodeIdx: 1}); err != nil {
		t.Fatal(err)
	}

	files := tvboxImportFiles("pc")
	if n, err := c.importFiles(files); err != nil || n != len(files) {
		t.Fatalf("imported %d files: %v", n, err)
	}
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(filepath.Dir(c.env.profileDir), filepath.FromSlash(f.Path)))
		if err != nil || !bytes.Equal(got, f.Data) {
			t.Errorf("%s after import = %s, %v; want %s", f.Path, got, err, f.Data)
		}
	}
	a, err = c.mode(ModeTVBox)
	if err != nil {
		t.Fatal(err)
	}
	s := a.(*tvboxMode).store
	if st := s.LoadState(); st.ActiveSubID != "pc" || len(st.Subscriptions) != 1 ||
		st.Subscriptions[0].ID != "pc" || st.Subscriptions[0].URL != "https://pc.example/config" {
		t.Errorf("reopened subscriptions = %+v", st)
	}
	if f := s.Favorites(); len(f) != 1 || f[0].SiteKey != "pc" || f[0].VodID != "favorite" {
		t.Errorf("reopened favorites = %+v", f)
	}
	if h := s.History(); len(h) != 1 || h[0].SiteKey != "pc" || h[0].VodID != "series" ||
		h[0].EpisodeIdx != 4 || h[0].Position != 90*time.Second {
		t.Errorf("reopened history = %+v", h)
	}
}

func TestImportFilesTVBoxConcurrent(t *testing.T) {
	c := newTVBoxImportCore(t)
	first, second := tvboxImportFiles("first"), tvboxImportFiles("second")
	if _, err := c.importFiles(first); err != nil {
		t.Fatal(err)
	}

	check := func() {
		t.Helper()
		a, err := c.mode(ModeTVBox)
		if err != nil {
			t.Error(err)
			return
		}
		s := a.(*tvboxMode).store
		st, f, h := s.LoadState(), s.Favorites(), s.History()
		id := st.ActiveSubID
		if (id != "first" && id != "second") || len(st.Subscriptions) != 1 || st.Subscriptions[0].ID != id ||
			len(f) != 1 || f[0].SiteKey != id || len(h) != 1 || h[0].SiteKey != id {
			t.Errorf("mixed import: state %+v, favorites %+v, history %+v", st, f, h)
		}
	}
	// Pairing can start a sync while the user requests another and opens MyTV.
	for range 10 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, files := range [][]companion.File{first, second} {
			wg.Go(func() {
				<-start
				if n, err := c.importFiles(files); err != nil || n != len(files) {
					t.Errorf("imported %d files: %v", n, err)
				}
			})
		}
		close(start)
		check()
		wg.Wait()
		check()
	}
}

func TestSlowUploadDoesNotHoldProfiles(t *testing.T) {
	c := newTVBoxImportCore(t)
	pr, pw := io.Pipe()
	var got map[string]string
	done := make(chan error, 1)
	go func() {
		_, err := c.usingModes(func(r *http.Request) (any, error) {
			return nil, decodeBody(r, &got)
		})(httptest.NewRequest("POST", "/api/v1/tvbox/sources", pr))
		done <- err
	}()
	io.WriteString(pw, `{"url":`)
	if !c.profileMu.TryLock() {
		t.Fatal("a request still uploading its body blocks companion import")
	}
	c.profileMu.Unlock()
	io.WriteString(pw, `"https://tv.example/config"}`)
	pw.Close()
	if err := <-done; err != nil || got["url"] != "https://tv.example/config" {
		t.Fatalf("body = %v, %v", got, err)
	}
}

func TestOverlappingSyncsKeepNewestSnapshot(t *testing.T) {
	var mu sync.Mutex
	exports := 0
	firstHeld := make(chan struct{})
	release := make(chan struct{})
	srv := companion.NewServer(companion.ServerConfig{StateDir: t.TempDir(), Name: "PC"}, companion.Handlers{
		Export: func(context.Context, []string) (companion.Export, error) {
			mu.Lock()
			exports++
			n := exports
			mu.Unlock()
			if n == 1 {
				close(firstHeld)
				<-release
			}
			return companion.Export{Files: []companion.File{
				{Path: "Douyin/bilibili-session.json", Data: fmt.Appendf(nil, `{"SESSDATA":"snapshot-%d"}`, n)},
			}}, nil
		},
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := startCore(t, Config{DeviceID: "tv", DeviceName: "TV"})
	events := dialWS(t, c, "/api/v1/events")
	code, _ := srv.NewCode()
	if st := call(t, c, "POST", "/api/v1/companion/pair", map[string]any{"host": "127.0.0.1", "port": srv.Port(), "code": code}, nil); st != 200 {
		t.Fatalf("pair: %d", st)
	}
	<-firstHeld // the core's own sync after pairing has the older snapshot
	synced := make(chan int, 1)
	go func() { synced <- call(t, c, "POST", "/api/v1/companion/sync", nil, nil) }() // the TV app's sync
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := exports
		mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	if st := <-synced; st != 200 {
		t.Fatalf("sync: %d", st)
	}
	readEvent(t, events, EvToast) // the pairing's own sync has finished
	mu.Lock()
	want := fmt.Sprintf(`{"SESSDATA":"snapshot-%d"}`, exports)
	mu.Unlock()
	if got, err := os.ReadFile(filepath.Join(c.env.profileDir, "bilibili-session.json")); err != nil || string(got) != want {
		t.Fatalf("session after overlapping syncs = %s, %v; want %s", got, err, want)
	}
}

func TestImportFilesTVBoxPendingProgress(t *testing.T) {
	c := newTVBoxImportCore(t)
	log, err := hub.OpenLog("")
	if err != nil {
		t.Fatal(err)
	}
	c.env.hub = log
	c.comp = &companionState{client: &companion.Client{}}
	a, err := c.mode(ModeTVBox)
	if err != nil {
		t.Fatal(err)
	}
	tv := a.(*tvboxMode)
	tv.mu.Lock() // Hold Report before it saves the old episode history.
	req := httptest.NewRequest("POST", "/api/v1/play/progress", strings.NewReader(`{"source":"tvbox","id":"tv::old","episodeIndex":1}`))
	_, err = c.progress(req)
	if c.profileMu.TryLock() {
		c.profileMu.Unlock()
		t.Error("an import could close MyTV with a progress report still pending")
	}
	tv.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	f := companion.File{Path: "Douyin/tvbox/tvbox-history.json", Data: []byte(`[]`)}
	if _, err := c.importFiles([]companion.File{f}); err != nil {
		t.Fatal(err)
	}
	if h := tv.store.History(); len(h) != 1 || h[0].VodID != "old" {
		t.Fatalf("pending progress did not finish: %+v", h)
	}
	path := filepath.Join(tv.dir, "tvbox-history.json")
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, f.Data) {
		t.Errorf("history after pending progress and import = %s, %v", b, err)
	}
}

// A per-client Douyin adapter built before the desktop pairs still offloads
// to it: the copies of env share the companion.
func TestPerClientAdapterSeesLaterPairedCompanion(t *testing.T) {
	c := startCore(t, Config{StatelessClientAuth: true})
	a, err := c.pool.adapterFor(c, ModeDouyin, requestAuth{clientID: "tv-1"})
	if err != nil {
		t.Fatal(err)
	}
	c.env.setOffload(&fakeCompanion{})
	if a.(*dyMode).e.companion() == nil {
		t.Fatal("per-client adapter does not see the paired companion")
	}
}
