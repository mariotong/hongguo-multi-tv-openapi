package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHLSAVCProbeCache(t *testing.T) {
	withHEVCToFMP4(t, true)
	avc := buildSyntheticTS(tsStreamAVC)
	hevc := buildSyntheticTS(tsStreamHEVC)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			http.Error(w, "try again", http.StatusServiceUnavailable)
		case 2:
			w.Write(bytes.Repeat(avc[:tsPacketSize], 8)) // PAT without a PMT
		case 3:
			w.Write(avc)
		default:
			w.Write(hevc)
		}
	}))
	defer upstream.Close()
	route := &proxyRoute{sourceHost: "127.0.0.1", sourcePrivate: true, client: upstream.Client()}
	base, _ := url.Parse(upstream.URL + "/live.m3u8")
	const media = "#EXTM3U\n#EXTINF:3,\nvideo.ts\n"
	rewrite := func(base *url.URL, playlist string) string {
		return route.rewritePlaylist(context.Background(), playlist, base, "127.0.0.1:1234", "token")
	}
	rewrite(base, "#EXTM3U\n#EXT-X-STREAM-INF:CODECS=\"avc1.64001f,mp4a.40.2\"\nknown.m3u8\n")
	known := base.ResolveReference(&url.URL{Path: "known.m3u8"})
	if got := rewrite(known, media); !strings.Contains(got, "/seg.ts?") || hits.Load() != 0 {
		t.Fatalf("declared AVC was probed or remuxed: hits=%d playlist=%q", hits.Load(), got)
	}
	for i := 0; i < 4; i++ {
		if got := rewrite(base, media); !strings.Contains(got, "/seg.ts?") {
			t.Fatalf("reload %d changed the AVC playlist: %q", i, got)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("probe count = %d, want three including the two retries", hits.Load())
	}
	changed := "#EXT-X-DISCONTINUITY-SEQUENCE:1\n" + media
	if got := rewrite(base, changed); !strings.Contains(got, "/seg.m4s?") || hits.Load() != 4 {
		t.Fatalf("new HEVC generation was not remuxed: hits=%d playlist=%q", hits.Load(), got)
	}
}

func BenchmarkLiveHLSReload(b *testing.B) {
	for _, partial := range []bool{true, false} {
		name := "200"
		if partial {
			name = "206"
		}
		b.Run(name, func(b *testing.B) {
			old := enableHEVCToFMP4
			enableHEVCToFMP4 = true
			defer func() { enableHEVCToFMP4 = old }()
			ts := append(buildSyntheticTS(tsStreamAVC), bytes.Repeat([]byte{0xff}, 1<<20)...)
			var playlists, probes, payload, connections atomic.Int64
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/live.m3u8":
					playlists.Add(1)
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3,\nvideo.ts\n")
				case "/video.ts":
					probes.Add(1)
					time.Sleep(time.Millisecond)
					data := ts
					if partial && r.Header.Get("Range") != "" {
						data = ts[:tsProbeMaxBytes]
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(ts)))
						w.WriteHeader(http.StatusPartialContent)
					}
					n, _ := w.Write(data)
					payload.Add(int64(n))
				default:
					http.NotFound(w, r)
				}
			}))
			upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			upstream.Start()
			defer upstream.Close()
			const reloads = 30
			var headerTime time.Duration
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				u, release, err := localProxy.registerOptions(context.Background(), upstream.URL+"/live.m3u8", StreamOptions{Client: upstream.Client()}, false)
				if err != nil {
					b.Fatal(err)
				}
				for j := 0; j < reloads; j++ {
					start := time.Now()
					resp, err := http.Get(u)
					headerTime += time.Since(start)
					if err != nil {
						b.Fatal(err)
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "/seg.ts?") {
						b.Fatalf("playlist status %d, read error %v, body %q", resp.StatusCode, err, body)
					}
				}
				release()
			}
			b.StopTimer()
			upstream.Close()
			n := float64(b.N)
			b.ReportMetric(float64(headerTime.Microseconds())/(n*reloads), "us/TTFB")
			b.ReportMetric(float64(playlists.Load())/n, "playlists/op")
			b.ReportMetric(float64(probes.Load())/n, "probes/op")
			b.ReportMetric(float64(payload.Load())/n, "probe-sent-B/op")
			b.ReportMetric(float64(connections.Load())/n, "TCP/op")
		})
	}
}
