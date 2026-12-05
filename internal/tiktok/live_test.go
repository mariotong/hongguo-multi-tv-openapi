package tiktok

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"douyin/internal/dy"
)

// The LIVE page lists many rooms as FLV only: they are kept, FLV first, and
// the audio-only tier is left out.
func TestParseTikTokLiveFLVOnly(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"data": map[string]any{
		"origin": map[string]any{"main": map[string]any{"flv": "https://pull-flv.example.com/s_or4.flv", "sdk_params": `{"VCodec":"h265"}`}},
		"sd":     map[string]any{"main": map[string]any{"flv": "https://pull-flv.example.com/s_sd.flv", "sdk_params": `{"VCodec":"h265"}`}},
		"ao":     map[string]any{"main": map[string]any{"flv": "https://pull-flv.example.com/s_ao.flv", "sdk_params": `{"VCodec":"h264"}`}},
	}})
	var rm ttLiveRoom
	rm.IDStr = "7715062469567351558"
	rm.Status = 2
	rm.Owner.Nickname = "host"
	rm.StreamURL.SDK.Pull.Data = string(data)
	v, ok := parseTikTokLiveRoom(rm)
	if !ok {
		t.Fatal("FLV-only room dropped")
	}
	if len(v.Live.Streams) != 2 || len(v.Qualities) != 2 {
		t.Fatalf("streams %+v, want origin and sd without ao", v.Live.Streams)
	}
	if st := v.Live.Streams[0]; st.Name != "原画" || st.FLV != "https://pull-flv.example.com/s_or4.flv" || st.URL != "" {
		t.Fatalf("first stream %+v", st)
	}
	if v.Qualities[0].URL != v.Live.Streams[0].FLV {
		t.Fatalf("quality URL %q", v.Qualities[0].URL)
	}
}

// pageWeb is a WebView that knows which page it is on.
type pageWeb struct {
	mu     sync.Mutex
	path   string
	onLive chan struct{} // closed when the LIVE page's feed is asked for
	feed   chan struct{} // the feed answers once this is closed
	reply  func(path, js string) ([]byte, error)
}

func (w *pageWeb) at() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.path
}

func (w *pageWeb) Eval(_ context.Context, js string) ([]byte, error) {
	switch {
	case js == "return location.pathname":
		return json.Marshal(w.at())
	case js == "return location.href":
		return json.Marshal(BaseURL + w.at() + "?lang=en")
	case strings.Contains(js, "/webcast/feed/?"):
		close(w.onLive)
		<-w.feed
	}
	return w.reply(w.at(), js)
}

func (w *pageWeb) Load(_ context.Context, u string, _ bool) error {
	p, err := url.Parse(u)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.path = p.Path
	w.mu.Unlock()
	return nil
}

func (w *pageWeb) Cookies() ([]dy.Cookie, error) { return nil, nil }

// An API call made while the WebView is away on the LIVE page waits for it
// to come back, instead of being refused there; and it does come back.
func TestLiveRoomsLeaveTheWebViewWhereItWas(t *testing.T) {
	c, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Logout() })

	var rm ttLiveRoom
	rm.IDStr = "7715062469567351558"
	rm.Status = 2
	pull, _ := json.Marshal(map[string]any{"data": map[string]any{
		"origin": map[string]any{"main": map[string]any{"flv": "https://pull-flv.example.com/s_or4.flv"}},
	}})
	rm.StreamURL.SDK.Pull.Data = string(pull)
	page, _ := json.Marshal(map[string]any{"status_code": 0, "data": []any{map[string]any{"data": rm}}, "extra": map[string]any{"has_more": false}})
	livePages, _ := json.Marshal(map[string]any{"pages": []string{string(page)}})
	recommend, _ := json.Marshal(map[string]any{"status": 200, "text": `{"statusCode":0,"itemList":[{"id":"1","author":{"secUid":"MS4w_bob"},"video":{"playAddr":"https://v16.tiktokcdn.com/a.mp4","duration":10}}]}`})

	w := &pageWeb{path: "/explore", onLive: make(chan struct{}), feed: make(chan struct{})}
	var apiOn []string
	w.reply = func(path, js string) ([]byte, error) {
		if strings.Contains(js, "/webcast/feed/?") {
			return livePages, nil
		}
		apiOn = append(apiOn, path)
		return recommend, nil
	}
	c.SetWeb(w)

	type result struct {
		rooms []dy.Video
		err   error
	}
	live := make(chan result)
	go func() {
		rooms, err := c.LiveRooms()()
		live <- result{rooms, err}
	}()
	<-w.onLive
	api := make(chan error)
	go func() {
		_, err := c.Feed()
		api <- err
	}()
	select {
	case err := <-api:
		t.Fatalf("API call ran on the LIVE page (err %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(w.feed)
	r := <-live
	if r.err != nil || len(r.rooms) != 1 {
		t.Fatalf("LiveRooms = %d rooms, %v", len(r.rooms), r.err)
	}
	if err := <-api; err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(apiOn) != 1 || apiOn[0] != "/explore" || w.at() != "/explore" {
		t.Fatalf("API ran on %v, WebView left on %q; want /explore for both", apiOn, w.at())
	}
}
