package media

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func BenchmarkRecoveryAudioTS(b *testing.B) {
	video := bytes.Repeat([]byte{0x55}, 16<<10)
	video[0] = 0x65
	video = append(binary.BigEndian.AppendUint32(nil, uint32(len(video))), video...)
	ch := &flvChunk{
		video: &InitTrackMeta{Codec: "avc", Timescale: 1000, NALLengthSize: 4,
			SPS: [][]byte{{0x67, 0x42, 0xc0, 0x1e, 0xda, 0x02, 0x80, 0xb7, 0xfe, 0x05, 0x05, 0x05, 0x02}},
			PPS: [][]byte{{0x68, 0xce, 0x06, 0xe2}}},
		audio: &InitTrackMeta{Codec: "aac", Timescale: 48000, SampleRate: 48000, SampleRateIndex: 3, ChannelConfig: 2, AudioObjectType: 2},
		dur:   2000,
	}
	for i := range 60 {
		ch.v = append(ch.v, fMP4Sample{DTS: int64(i * 33), PTS: int64(i * 33), IsSync: i == 0, Data: video})
	}
	payload := bytes.Repeat([]byte{0x11}, 240)
	for i := range 93 {
		ch.a = append(ch.a, fMP4Sample{DTS: int64(i * 1024), PTS: int64(i * 1024), Data: payload})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		plan := &flvPlan{avcRecovery: true, recoveryAudio: true, grew: make(chan struct{})}
		if err := plan.addLiveSeg(ch, false); err != nil {
			b.Fatal(err)
		}
		data := plan.segs[0].audio
		if len(data) == 0 || pidsWithPayload(data)[tsPIDVideo] || !pidsWithPayload(data)[tsPIDAudio] {
			b.Fatalf("invalid recovery audio segment (%d bytes)", len(data))
		}
	}
}

func BenchmarkStripTSAudio(b *testing.B) {
	ts, err := os.ReadFile("../../testdata/ts/avc_aac.ts")
	if err != nil {
		b.Fatal(err)
	}
	videoPacket := make([]byte, tsPacketSize)
	videoPacket[0], videoPacket[1], videoPacket[3] = 0x47, 0x01, 0x10
	videoHeavy := append(bytes.Clone(ts), bytes.Repeat(videoPacket, 5000)...)
	for _, fixture := range []struct {
		name string
		data []byte
	}{{"fixture", ts}, {"video-heavy", videoHeavy}} {
		b.Run(fixture.name, func(b *testing.B) {
			b.SetBytes(int64(len(fixture.data)))
			b.ReportAllocs()
			for range b.N {
				data := stripTS(fixture.data, true)
				pids := pidsWithPayload(data)
				if len(data) == 0 || len(data) >= len(fixture.data) || len(pids) != 3 {
					b.Fatalf("invalid stripped TS (%d bytes, payload PIDs %v)", len(data), pids)
				}
			}
		})
	}
}

func BenchmarkSplitAnnexB(b *testing.B) {
	nal := bytes.Repeat([]byte{0x65, 0, 0, 3}, 8192)
	data := []byte{9, 9}
	for i := range 16 {
		if i%2 == 0 {
			data = append(data, 0)
		}
		data = append(data, 0, 0, 1)
		data = append(data, nal...)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		units := splitAnnexBNALUs(data)
		if len(units) != 16 {
			b.Fatalf("NAL units=%d", len(units))
		}
		for _, unit := range units {
			if len(unit) != len(nal) || unit[0] != 0x65 || unit[len(unit)-1] != 3 {
				b.Fatalf("NAL unit payload length=%d", len(unit))
			}
		}
	}
}

func BenchmarkMKVConcurrentSegment(b *testing.B) {
	frame := append([]byte{0x81, 0, 0, 0x80}, bytes.Repeat([]byte{0x53}, 1<<20)...)
	cluster := encodeTestEBML(ebmlIDCluster, encodeTestEBML(ebmlIDSimpleBlock, frame))
	var requests, upstreamBytes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(3 * time.Millisecond)
		if r.Header.Get("Range") == "" {
			http.Error(w, "expected a range", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		n, _ := w.Write(cluster)
		upstreamBytes.Add(int64(n))
	}))
	defer srv.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		p := &mkvPlan{life: b.Context(), client: srv.Client(), source: srv.URL, timestampScale: 1_000_000,
			video: mkvTrack{number: 1, trackType: 1}, segments: []mkvSegment{{end: int64(len(cluster))}}}
		var group sync.WaitGroup
		start := make(chan struct{})
		for range 2 {
			group.Go(func() {
				<-start
				r := httptest.NewRequest(http.MethodGet, "/mkv/0.m4s", nil)
				w := httptest.NewRecorder()
				p.serve(b.Context(), w, r, "mkv/0.m4s")
				if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("moof")) || !bytes.HasSuffix(w.Body.Bytes(), frame[4:]) {
					body, _ := io.ReadAll(io.LimitReader(w.Body, 60))
					b.Errorf("remux failed: HTTP=%d body=%q", w.Code, body)
				}
			})
		}
		close(start)
		group.Wait()
	}
	b.StopTimer()
	b.ReportMetric(float64(requests.Load())/float64(b.N), "HTTP/op")
	b.ReportMetric(float64(upstreamBytes.Load())/float64(b.N), "upstream-B/op")
}
