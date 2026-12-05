package tiktok

import (
	"encoding/json"
	"errors"
	"testing"
)

// A photo post as /api/user/collect/item_list/ gave it on 2026-12-03, cut
// down: no video address, its pictures under imagePost, its music's address
// under music.playUrl (which /api/favorite/item_list/ sometimes leaves out).
const photoItemJSON = `{
  "id": "7714728384806407445",
  "desc": "a photo post",
  "author": {"id": "1", "uniqueId": "someone", "secUid": "MS4wLjABAAAA-author"},
  "video": {"width": 0, "height": 0, "duration": 0, "cover": ""},
  "imagePost": {
    "cover": {},
    "images": [
      {"imageURL": {"urlList": ["https://p16.example/a~tplv-photomode-image.jpeg?x=1", "https://p19.example/a~tplv-photomode-image.jpeg?x=1"]}, "imageWidth": 1240, "imageHeight": 2200},
      {"imageURL": {"urlList": ["https://p16.example/b.webp"]}, "imageWidth": 1080, "imageHeight": 1440}
    ],
    "title": ""
  },
  "music": {"title": "original sound", "playUrl": "https://v19.example/m/?mime_type=audio_mpeg"},
  "stats": {"diggCount": 126}
}`

func TestParseItemsKeepsPhotoPosts(t *testing.T) {
	var it ttItem
	if err := json.Unmarshal([]byte(photoItemJSON), &it); err != nil {
		t.Fatal(err)
	}
	vs := parseItems([]ttItem{it})
	if len(vs) != 1 {
		t.Fatalf("photo post dropped: got %d videos", len(vs))
	}
	v := vs[0]
	if !v.IsAlbum() || len(v.Album.Photos) != 2 {
		t.Fatalf("album = %+v", v.Album)
	}
	if p := v.Album.Photos[0]; p.W != 1240 || p.H != 2200 || p.URL == "" || p.FallbackURL == "" {
		t.Errorf("first photo = %+v", p)
	}
	if v.W != 1240 || v.H != 2200 {
		t.Errorf("size = %dx%d, want the first picture's", v.W, v.H)
	}
	if v.Cover == "" {
		t.Error("no cover: the first picture should stand in")
	}
	if v.Album.MusicURL == "" || v.Album.MusicTitle != "original sound" {
		t.Errorf("music = %q %q", v.Album.MusicURL, v.Album.MusicTitle)
	}
}

func TestParseItemsStillDropsEmptyItems(t *testing.T) {
	if vs := parseItems([]ttItem{{ID: "1"}}); len(vs) != 0 {
		t.Fatalf("an item with neither video nor pictures kept: %+v", vs)
	}
}

func TestCheckTikTokStatusFalseSuccesses(t *testing.T) {
	if err := checkTikTokStatus([]byte(`{"status_code":0,"status_msg":"url doesn't match"}`)); !errors.Is(err, ErrNoSuchAPI) {
		t.Errorf("url doesn't match: err = %v", err)
	}
	if err := checkTikTokStatus([]byte(`{"follow_status":1,"status_code":0,"status_msg":"request ghosted"}`)); err == nil {
		t.Error("request ghosted read as success")
	}
	if err := checkTikTokStatus([]byte(`{"statusCode":0,"status_code":0,"status_msg":""}`)); err != nil {
		t.Errorf("plain success: %v", err)
	}
}
