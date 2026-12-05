package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"douyin/internal/dy"
	"douyin/internal/media"
)

// TikTok signs every call in a page; with no companion and no WebView the
// For You feed asks for one instead of reaching TikTok unsigned.
func TestTikTokFeedWithoutSignerAsksForCompanion(t *testing.T) {
	c, err := Start(t.TempDir(), t.TempDir(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	req, _ := http.NewRequest(http.MethodGet, c.Info().APIBaseURL+"/api/v1/modes/tiktok/feed?channel=foryou", nil)
	req.Header.Set("Authorization", "Bearer "+c.Info().Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var env errorEnvelope
	_ = json.NewDecoder(resp.Body).Decode(&env)
	if resp.StatusCode != http.StatusServiceUnavailable || env.Error.Action != ActionCompanion {
		t.Fatalf("got %d %+v", resp.StatusCode, env)
	}
}

// A TikTok LIVE room may come with FLV only: the TV plays it, through the
// proxy that serves FLV as HLS.
func TestPlayLiveFLVOnlyRoom(t *testing.T) {
	flv, err := os.ReadFile(filepath.Join("..", "..", "testdata", "flv", "avc_aac.flv"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(flv)
	}))
	defer srv.Close()
	v := dy.Video{ID: "live:1", Live: &dy.Live{RoomID: "1", Streams: []dy.LiveStream{{Name: "原画", FLV: srv.URL + "/s_or4.flv"}}}}
	scope := newScope(&env{})
	defer scope.release()
	var s PlaySession
	if err := playLive(context.Background(), scope, &s, v, "原画", media.StreamOptions{}); err != nil {
		t.Fatalf("playLive: %v", err)
	}
	if s.StreamURL == "" || len(s.Qualities) != 1 || !s.Qualities[0].Active {
		t.Fatalf("stream %q, qualities %+v", s.StreamURL, s.Qualities)
	}
}
