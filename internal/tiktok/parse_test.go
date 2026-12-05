package tiktok

import (
	"encoding/json"
	"testing"

	"douyin/internal/media"
)

func TestParseItemsLoudness(t *testing.T) {
	for _, tc := range []struct {
		name, volume string
		want         media.LoudnessMeta
	}{
		{"volumeInfo", `,"volumeInfo":{"Loudness":-15.3,"Peak":0.79433}`, media.LoudnessMeta{Valid: true, LUFS: -15.3, Peak: 0.79433}},
		{"loudness without peak", `,"volumeInfo":{"Loudness":-9.2}`, media.LoudnessMeta{Valid: true, LUFS: -9.2}},
		{"absent", ``, media.LoudnessMeta{}},
		{"peak without loudness", `,"volumeInfo":{"Peak":1}`, media.LoudnessMeta{}},
	} {
		var items []ttItem
		raw := `[{"id":"7198206283571285294","video":{"playAddr":"https://v16-webapp-prime.tiktok.com/video/a.mp4"` + tc.volume + `}}]`
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if vs := parseItems(items); len(vs) != 1 || vs[0].Loudness != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, vs, tc.want)
		}
	}
}

// A definition TikTok has only in HEVC is offered only where HEVC decodes:
// Windows without a decoder fails it with 0xc00d5212 (#127).
func TestPickTikTokPlayURLHidesHEVCOnlyDefinitions(t *testing.T) {
	var it ttItem
	if err := json.Unmarshal([]byte(`{"video":{"width":1080,"height":1920,"bitrateInfo":[
		{"GearName":"adapt_2160_1","CodecType":"bytevc1","PlayAddr":{"DataSize":9000000,"Width":2160,"Height":3840,"UrlList":["https://v16.tiktokcdn.com/4k_hevc.mp4"]}},
		{"GearName":"normal_1080_0","CodecType":"h264","PlayAddr":{"DataSize":1800000,"Width":1080,"Height":1920,"UrlList":["https://v16.tiktokcdn.com/1080_h264.mp4"]}}]}}`), &it); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		hevc bool
		want []string
	}{{true, []string{"4K", "1080P"}}, {false, []string{"1080P"}}} {
		u, _, _, _, qs := pickTikTokPlayURL(it, tc.hevc)
		if u != "https://v16.tiktokcdn.com/1080_h264.mp4" {
			t.Fatalf("hevc=%v: smart pick %s", tc.hevc, u)
		}
		var names []string
		for _, q := range qs {
			names = append(names, q.Name)
		}
		if len(names) != len(tc.want) || names[0] != tc.want[0] {
			t.Fatalf("hevc=%v: qualities %v, want %v", tc.hevc, names, tc.want)
		}
	}
}
