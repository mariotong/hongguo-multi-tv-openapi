package netproxy_test

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"douyin/internal/bili"
	"douyin/internal/hg"
	"douyin/internal/netproxy"
	"douyin/internal/rr"
)

func BenchmarkPlatformHTTPBurst(b *testing.B) {
	hongguo, err := hg.New(hg.Config{Direct: true})
	if err != nil {
		b.Fatal(err)
	}
	for _, entry := range []struct {
		name string
		tr   *http.Transport
	}{
		{"netproxy", netproxy.NewTransport(nil)},
		{"bili", bili.New(bili.Config{Direct: true}).MediaClient().Transport.(*http.Transport)},
		{"rr", rr.New(rr.Config{Direct: true}).MediaClient().Transport.(*http.Transport)},
		{"hg", hongguo.MediaClient().Transport.(*http.Transport)},
	} {
		b.Run(entry.name, func(b *testing.B) {
			var requests, conns, h2 atomic.Int64
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.ProtoMajor == 2 {
					h2.Add(1)
				}
				time.Sleep(2 * time.Millisecond)
				io.WriteString(w, "video")
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					conns.Add(1)
				}
			}
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			const burst = 16
			var ttfb atomic.Int64
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				tr := entry.tr.Clone()
				tr.TLSClientConfig = &tls.Config{RootCAs: server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
				client := &http.Client{Transport: tr}
				get := func(timed bool) {
					start := time.Now()
					res, err := client.Get(server.URL)
					if timed {
						ttfb.Add(time.Since(start).Nanoseconds())
					}
					if err != nil {
						b.Error(err)
						return
					}
					body, err := io.ReadAll(res.Body)
					res.Body.Close()
					if err != nil || string(body) != "video" || res.StatusCode != 200 {
						b.Errorf("HTTP status=%d, body=%q, err=%v", res.StatusCode, body, err)
					}
				}
				get(false) // warm one connection as on the media path
				b.StartTimer()
				var group sync.WaitGroup
				for j := 0; j < burst; j++ {
					group.Go(func() { get(true) })
				}
				group.Wait()
				b.StopTimer()
				tr.CloseIdleConnections()
			}
			n := float64(b.N)
			if requests.Load() != int64(b.N*(burst+1)) {
				b.Fatalf("unexpected request count: %d", requests.Load())
			}
			b.ReportMetric(float64(requests.Load())/n-1, "HTTP/op")
			b.ReportMetric(float64(h2.Load())/n, "h2-incl-warm/op")
			b.ReportMetric(float64(conns.Load())/n, "TCP-incl-warm/op")
			b.ReportMetric(float64(ttfb.Load())/(1000*n*burst), "us/TTFB")
		})
	}
}
