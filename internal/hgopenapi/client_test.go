package hgopenapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientSameOriginAuthAndEndpoints(t *testing.T) {
	var otherGotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherGotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/catalog":
			_, _ = w.Write([]byte(`{"items":[{"id":"1001","title":"漫剧测试","coverUrl":"https://img/1.jpg"}],"hasMore":true,"ranking":{"positions":{"1001":{"rank":2,"heat":"9000万"}},"totalPages":5,"updatedText":"今日"}}`))
		case "/v1/account/recommendations":
			_, _ = w.Write([]byte(`{"items":[{"id":"2001","title":"登录推荐剧"}],"nextOffset":10,"sessionId":"s-1","hasMore":true}`))
		case "/v1/series/1001":
			_, _ = w.Write([]byte(`{"series":{"id":"1001","title":"漫剧测试","description":"简介"},"episodes":["9001","9002"]}`))
		case "/v1/series/1001/engagement":
			_, _ = w.Write([]byte(`{"favorites":1234,"likes":5678}`))
		case "/v1/episodes/9001/playback":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"videoId":        "9001",
				"quality":        "1080p",
				"mediaUrl":       srvURL + "/v1/episodes/9001/media",
				"mediaEncrypted": false,
				"durationMs":     95000,
			})
		case "/v1/series/1001/episodes/9001/comments":
			_, _ = w.Write([]byte(`{"seriesId":"1001","videoId":"9001","items":[{"id":"c1","text":"好看","author":"甲","likes":9}],"hasMore":false,"nextCursor":"20","total":1}`))
		case "/v1/series/1001/episodes/9001/danmaku":
			_, _ = w.Write([]byte(`{"comments":[{"id":"d1","offsetMs":5000,"text":"高能","diggCount":3}],"nextStartMs":60000}`))
		case "/v1/account/favorites/1001":
			if r.Method == http.MethodPut {
				_, _ = w.Write([]byte(`{"seriesId":"1001","favorited":true,"source":"server"}`))
			} else {
				_, _ = w.Write([]byte(`{"seriesId":"1001","favorited":false,"source":"server"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c, err := New(srv.URL, "test-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Cross-origin request using MediaClient must never receive Authorization.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, other.URL+"/x", nil)
	resp, err := c.MediaClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if otherGotAuth != "" {
		t.Fatalf("Bearer key leaked to cross-origin server: %q", otherGotAuth)
	}

	if err := c.Health(ctx); err != nil {
		t.Fatal(err)
	}
	cat, err := c.Catalog(ctx, 1, "comic")
	if err != nil || len(cat.Items) != 1 || cat.Items[0].Badge != "TOP 2" {
		t.Fatalf("catalog = %+v, err=%v", cat, err)
	}
	rec, err := c.Recommendations(ctx, 0, "", nil, true)
	if err != nil || len(rec.Items) != 1 || rec.SessionID != "s-1" {
		t.Fatalf("rec = %+v, err=%v", rec, err)
	}
	det, err := c.Detail(ctx, "1001")
	if err != nil || len(det.Episodes) != 2 {
		t.Fatalf("detail = %+v, err=%v", det, err)
	}
	eng, err := c.Engagement(ctx, "1001", "9001")
	if err != nil || eng.Favorites == nil || *eng.Favorites != 1234 {
		t.Fatalf("engagement = %+v, err=%v", eng, err)
	}
	pb, err := c.Playback(ctx, "9001", 1080)
	if err != nil || pb.Quality != "1080p" {
		t.Fatalf("playback = %+v, err=%v", pb, err)
	}
	cm, err := c.EpisodeComments(ctx, "1001", "9001", "0", 20)
	if err != nil || len(cm.Items) != 1 || cm.Items[0].Text != "好看" {
		t.Fatalf("comments = %+v, err=%v", cm, err)
	}
	dm, err := c.Danmaku(ctx, "1001", "9001", 60000, 0)
	if err != nil || len(dm.Comments) != 1 || dm.Comments[0].Text != "高能" {
		t.Fatalf("danmaku = %+v, err=%v", dm, err)
	}
	fav, err := c.SetAccountFavorite(ctx, "1001", true)
	if err != nil || !fav {
		t.Fatalf("set fav = %v, err=%v", fav, err)
	}
}

func TestClientRejectsCrossOriginMediaAnd403Put(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/episodes/9001/playback":
			_, _ = w.Write([]byte(`{"videoId":"9001","quality":"1080p","mediaUrl":"https://evil.example/v1/episodes/9001/media","mediaEncrypted":false}`))
		case "/v1/account/favorites/1001":
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Playback(context.Background(), "9001", 1080); err == nil {
		t.Fatal("expected cross-origin mediaUrl rejection")
	}
	_, err = c.SetAccountFavorite(context.Background(), "1001", true)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 APIError, got %v", err)
	}
}
