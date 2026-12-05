package media_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"douyin/internal/bili"
	"douyin/internal/media"
)

// TestLiveBiliDASHPlayback proves BOTH cross-platform zero-FFmpeg DASH bridges
// (macOS HLS v7 fMP4 AND Windows sidx-aligned MPEG-TS HLS) decode real live
// Bilibili DASH streams and deliver real video frames via AVFoundation (using
// main_darwin_test.go's CFRunLoopRun) when BILI_LIVE_TEST=1 is set.
func TestLiveBiliDASHPlayback(t *testing.T) {
	t.Parallel()
	if os.Getenv("BILI_LIVE_TEST") == "" {
		t.Skip("set BILI_LIVE_TEST=1 to run live Bilibili DASH decode smoke test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	c := bili.New(bili.Config{ProfileDir: t.TempDir(), Direct: true})
	pop, _, err := c.Popular(ctx, 1)
	if err != nil || len(pop) == 0 {
		t.Fatalf("Popular failed: %v", err)
	}
	det, err := c.VideoDetail(ctx, pop[0].BVID)
	if err != nil || det.CID == 0 {
		t.Fatalf("VideoDetail(%s): %v", pop[0].BVID, err)
	}
	info, err := c.PlayerInfo(ctx, det.BVID, det.CID)
	if err != nil {
		t.Fatalf("PlayerInfo(%s): %v", det.BVID, err)
	}
	t.Logf("PlayerInfo(%s): subtitles=%d needLogin=%v chapters=%d", det.BVID, len(info.Subtitles), info.NeedLoginSubtitle, len(info.Chapters))

	// qn=-1 explicitly requests DASH (fnval=4048) even in guest mode.
	pb, err := c.PlayURL(ctx, det.BVID, det.CID, -1)
	if err != nil || pb.DASH == nil {
		t.Fatalf("PlayURL(DASH) failed: pb=%+v err=%v", pb, err)
	}
	t.Logf("DASH(%s): qn=%d video=%s (%s, %dx%d) audio=%v", det.BVID, pb.Quality, pb.DASH.Video.Codecs, pb.DASH.Video.InitRange, pb.DASH.Video.Width, pb.DASH.Video.Height, pb.DASH.Audio != nil)

	for _, tc := range []struct {
		name       string
		forceMuxed bool
	}{
		{name: "macOS_HLSv7_fMP4"},
		{name: "Windows_MuxedFMP4_HLS", forceMuxed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &media.DASHSource{
				Video: media.DASHTrack{
					URLs:       pb.DASH.Video.URLs,
					InitRange:  pb.DASH.Video.InitRange,
					IndexRange: pb.DASH.Video.IndexRange,
					Bandwidth:  pb.DASH.Video.Bandwidth,
					Codecs:     pb.DASH.Video.Codecs,
					Width:      pb.DASH.Video.Width,
					Height:     pb.DASH.Video.Height,
					FrameRate:  pb.DASH.Video.FrameRate,
				},
				Duration:       pb.Duration,
				ForceMuxedFMP4: tc.forceMuxed,
			}
			if pb.DASH.Audio != nil {
				src.Audio = &media.DASHTrack{
					URLs:       pb.DASH.Audio.URLs,
					InitRange:  pb.DASH.Audio.InitRange,
					IndexRange: pb.DASH.Audio.IndexRange,
					Bandwidth:  pb.DASH.Audio.Bandwidth,
					Codecs:     pb.DASH.Audio.Codecs,
				}
			}
			live, err := media.OpenVideoWithOptions(ctx, pb.URL, media.StreamOptions{
				Headers: pb.MediaHeaders,
				Client:  c.MediaClient(),
				DASH:    src,
			})
			if err != nil {
				t.Fatalf("OpenVideoWithOptions(%s): %v", tc.name, err)
			}
			defer live.Close()

			// Decode real video frame + seek to 5s + decode another frame!
			frame1, err := live.Next()
			if err != nil {
				t.Fatalf("Next #1 (%s): %v", tc.name, err)
			}
			if frame1.Image == nil || frame1.Image.Bounds().Empty() {
				t.Fatalf("empty decoded frame (%s)", tc.name)
			}
			live.Seek(5 * time.Second)
			live.Play()
			frame2, err := live.Next()
			if err != nil {
				t.Fatalf("Next #2 after seek (%s): %v", tc.name, err)
			}
			t.Logf("%s decoded REAL video frames! frame1=%v frame2=%v pos=%v", tc.name, frame1.Image.Bounds(), frame2.Image.Bounds(), live.Position())
		})
	}
}

func TestLiveBiliLiveHLS(t *testing.T) {
	t.Parallel()
	if os.Getenv("BILI_LIVE_TEST") == "" {
		t.Skip("set BILI_LIVE_TEST=1 to run live Bilibili live-HLS decode smoke test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c := bili.New(bili.Config{ProfileDir: t.TempDir(), Direct: true})
	rooms, _, err := c.LiveRecommend(ctx, 1)
	if err != nil || len(rooms) == 0 {
		t.Fatalf("LiveRecommend: %v", err)
	}
	var pb bili.LivePlayback
	for _, r := range rooms[:min(5, len(rooms))] {
		p, perr := c.LivePlayURL(ctx, r.RoomID, 250)
		if perr == nil && len(p.URLs) > 0 {
			pb = p
			break
		}
	}
	if len(pb.URLs) == 0 {
		t.Fatal("no live URLs")
	}
	t.Logf("Opening live room %d: %s", pb.RoomID, pb.URLs[0])
	t0 := time.Now()
	live, err := media.OpenNativeWithOptions(ctx, pb.URLs[0], media.StreamOptions{
		Headers: pb.MediaHeaders,
		Client:  c.MediaClient(),
	}, false)
	if err != nil {
		t.Fatalf("OpenNativeWithOptions(live): %v", err)
	}
	defer live.Close()
	w, h, err := live.WaitReady()
	if err != nil {
		t.Fatalf("WaitReady(live) after %v: %v", time.Since(t0), err)
	}
	t.Logf("Live HLS decoded ready in %v! %dx%d", time.Since(t0), w, h)
}

func TestLivePGCFanren(t *testing.T) {
	t.Parallel()
	if os.Getenv("BILI_LIVE_TEST") == "" {
		t.Skip("set BILI_LIVE_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c := bili.New(bili.Config{ProfileDir: t.TempDir(), Direct: true})
	pb, err := c.PGCPlayURL(ctx, 733316, 1022370693, -1)
	if err != nil {
		t.Fatalf("PGCPlayURL: %v", err)
	}
	t.Logf("PGCPlayURL: qn=%d dash=%v video=%s (%s / %s) audio=%v",
		pb.Quality, pb.DASH != nil, pb.DASH.Video.Codecs, pb.DASH.Video.InitRange, pb.DASH.Video.IndexRange, pb.DASH.Audio != nil)

	src := &media.DASHSource{
		Video: media.DASHTrack{
			URLs: pb.DASH.Video.URLs, InitRange: pb.DASH.Video.InitRange, IndexRange: pb.DASH.Video.IndexRange,
			Bandwidth: pb.DASH.Video.Bandwidth, Codecs: pb.DASH.Video.Codecs,
			Width: pb.DASH.Video.Width, Height: pb.DASH.Video.Height, FrameRate: pb.DASH.Video.FrameRate,
		},
		Duration: pb.Duration,
	}
	if pb.DASH.Audio != nil {
		src.Audio = &media.DASHTrack{
			URLs: pb.DASH.Audio.URLs, InitRange: pb.DASH.Audio.InitRange, IndexRange: pb.DASH.Audio.IndexRange,
			Bandwidth: pb.DASH.Audio.Bandwidth, Codecs: pb.DASH.Audio.Codecs,
		}
	}
	live, err := media.OpenNativeWithOptions(ctx, pb.URL, media.StreamOptions{
		Headers: pb.MediaHeaders,
		Client:  c.MediaClient(),
		DASH:    src,
	}, true)
	if err != nil {
		t.Fatalf("OpenNativeWithOptions: %v", err)
	}
	defer live.Close()
	w, h, err := live.WaitReady()
	if err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	t.Logf("PGC Fanren decoded ready! %dx%d", w, h)
}

func TestLivePGCFanrenCodecs(t *testing.T) {
	t.Parallel()
	if os.Getenv("BILI_LIVE_TEST") == "" {
		t.Skip("set BILI_LIVE_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// Fetch raw PGC playurl for 凡人修仙传 EP1 and test every video codec (avc1, hvc1, av01) with AVPlayer!
	c := bili.New(bili.Config{ProfileDir: t.TempDir(), Direct: true})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://api.bilibili.com/pgc/player/web/v2/playurl?ep_id=733316&cid=1022370693&fnval=4048&fnver=0&fourk=1&qn=120", nil)
	req.Header.Set("User-Agent", bili.DefaultUA)
	req.Header.Set("Referer", "https://www.bilibili.com/bangumi/play/ep733316")
	resp, err := c.MediaClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var env struct {
		Result struct {
			VideoInfo struct {
				Dash struct {
					Video []struct {
						ID          int      `json:"id"`
						BaseURL     string   `json:"baseUrl"`
						BackupURL   []string `json:"backupUrl"`
						Bandwidth   int      `json:"bandwidth"`
						Codecs      string   `json:"codecs"`
						CodecID     int      `json:"codecid"`
						Width       int      `json:"width"`
						Height      int      `json:"height"`
						FrameRate   string   `json:"frameRate"`
						SegmentBase struct {
							Init  string `json:"initialization"`
							Index string `json:"index_range"`
						} `json:"segment_base"`
					} `json:"video"`
					Audio []struct {
						ID          int      `json:"id"`
						BaseURL     string   `json:"baseUrl"`
						BackupURL   []string `json:"backupUrl"`
						Bandwidth   int      `json:"bandwidth"`
						Codecs      string   `json:"codecs"`
						SegmentBase struct {
							Init  string `json:"initialization"`
							Index string `json:"index_range"`
						} `json:"segment_base"`
					} `json:"audio"`
				} `json:"dash"`
			} `json:"video_info"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	a0 := env.Result.VideoInfo.Dash.Audio[0]
	for _, v := range env.Result.VideoInfo.Dash.Video[:3] {
		t.Run("Native_"+v.Codecs, func(t *testing.T) {
			src := &media.DASHSource{
				Video: media.DASHTrack{
					URLs: bili.OrderMediaURLs(v.BaseURL, v.BackupURL), InitRange: v.SegmentBase.Init, IndexRange: v.SegmentBase.Index,
					Bandwidth: v.Bandwidth, Codecs: v.Codecs, Width: v.Width, Height: v.Height, FrameRate: v.FrameRate,
				},
				Audio: &media.DASHTrack{
					URLs: bili.OrderMediaURLs(a0.BaseURL, a0.BackupURL), InitRange: a0.SegmentBase.Init, IndexRange: a0.SegmentBase.Index,
					Bandwidth: a0.Bandwidth, Codecs: a0.Codecs,
				},
			}
			live, err := media.OpenNativeWithOptions(ctx, "", media.StreamOptions{
				Headers: map[string]string{"User-Agent": bili.DefaultUA, "Referer": "https://www.bilibili.com/bangumi/play/ep733316"},
				Client:  c.MediaClient(),
				DASH:    src,
			}, true)
			if err != nil {
				t.Fatalf("OpenNative: %v", err)
			}
			defer live.Close()
			w, h, err := live.WaitReady()
			if err != nil {
				t.Fatalf("WaitReady(%s): %v", v.Codecs, err)
			}
			t.Logf("Native OK %s: %dx%d", v.Codecs, w, h)
		})
	}
}
