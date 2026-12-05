package bili

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"douyin/internal/media"
)

// Bilibili sends volume only to a playurl request that has voice_balance=1.
func TestPlayURLLoudness(t *testing.T) {
	volumes := map[string]string{
		"BV1WvykzsEmt": `,"volume":{"measured_i":-19.5,"measured_lra":4.9,"measured_tp":-3.2,"measured_threshold":-29.6,"target_offset":-0.1,"target_i":-14,"target_tp":-1}`,
		"BV19LykzMEW7": `,"volume":{"measured_i":-8.1,"measured_tp":2.1,"target_i":-14}`,
		"BV1tpUnknown": `,"volume":{"measured_i":-12,"measured_tp":99}`,
		"BV1noVolume0": ``,
		"BV1nullVol00": `,"volume":null`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_, _ = w.Write([]byte(`{"code":0,"data":{"b_3":"B3","b_4":"B4"}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":-101,"data":{"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/playurl":
			vol := ""
			if r.URL.Query().Get("voice_balance") == "1" {
				vol = volumes[r.URL.Query().Get("bvid")]
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"quality":64,"timelength":60000,"accept_quality":[64],"durl":[{"url":"https://upos-sz-mirrorcos.bilivideo.com/720.mp4","length":60000}]` + vol + `}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(Config{HTTPClient: srv.Client(), BaseURL: srv.URL})

	for bvid, want := range map[string]media.LoudnessMeta{
		"BV1WvykzsEmt": {Valid: true, LUFS: -19.5, Peak: math.Pow(10, -3.2/20)}, // -3.2 dBTP is 0.692
		"BV19LykzMEW7": {Valid: true, LUFS: -8.1, Peak: math.Pow(10, 2.1/20)},   // 2.1 dBTP is 1.274
		"BV1tpUnknown": {Valid: true, LUFS: -12},
		"BV1noVolume0": {},
		"BV1nullVol00": {},
	} {
		pb, err := c.PlayURL(context.Background(), bvid, 1001, 0)
		if err != nil {
			t.Fatalf("%s: %v", bvid, err)
		}
		if pb.Loudness != want {
			t.Errorf("%s: got %+v, want %+v", bvid, pb.Loudness, want)
		}
	}
}
