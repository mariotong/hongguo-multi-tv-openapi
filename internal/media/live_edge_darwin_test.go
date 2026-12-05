package media

import (
	"bufio"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"
)

// liveEdgeServer serves a live HLS room as Douyin's CDN does (#41): a window
// of the last three whole-GOP segments, each published once its media is
// over, on the wall clock. Every segment carries its program date time, so
// the player's currentDate tells how far behind the live edge it plays.
type liveEdgeServer struct {
	segs   [][]byte
	starts []float64 // media time each segment starts at
	durs   []float64
	t0     time.Time // wall time of media time 0

	mu      sync.Mutex
	fetched []int
}

// newLiveEdgeServer cuts a test picture with sound into whole-GOP segments
// of gop frames at fps, as an encoder on air does.
func newLiveEdgeServer(t *testing.T, fps string, gop int, hlsTime string) *liveEdgeServer {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=128x72:rate=" + fps,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "90", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "32k",
		"-f", "hls", "-hls_time", hlsTime, "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(dir, "s%03d.ts"), filepath.Join(dir, "index.m3u8")}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	f, err := os.Open(filepath.Join(dir, "index.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := &liveEdgeServer{}
	var at, dur float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			dur, _ = strconv.ParseFloat(strings.TrimSuffix(v, ","), 64)
		} else if strings.HasSuffix(line, ".ts") {
			b, err := os.ReadFile(filepath.Join(dir, line))
			if err != nil {
				t.Fatal(err)
			}
			s.segs = append(s.segs, b)
			s.starts = append(s.starts, at)
			s.durs = append(s.durs, dur)
			at += dur
		}
	}
	return s
}

// goLive puts the room on air so that, now, segment n has been out for
// phase seconds.
func (s *liveEdgeServer) goLive(n int, phase float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := s.starts[n] + s.durs[n] + phase
	s.t0 = time.Now().Add(-time.Duration(end * float64(time.Second)))
	s.fetched = nil
}

func (s *liveEdgeServer) target() int {
	target := 0
	for _, d := range s.durs {
		target = max(target, int(math.Round(d)))
	}
	return target
}

func (s *liveEdgeServer) playlist(now time.Time) string {
	el := now.Sub(s.t0).Seconds()
	last := -1
	for i := range s.durs {
		if s.starts[i]+s.durs[i] <= el {
			last = i
		}
	}
	first := max(0, last-2)
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", s.target(), first)
	for i := first; i <= last; i++ {
		pdt := s.t0.Add(time.Duration(s.starts[i] * float64(time.Second))).UTC()
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.3f,\ns%03d.ts\n", pdt.Format("2006-01-02T15:04:05.000Z"), s.durs[i], i)
	}
	return b.String()
}

func (s *liveEdgeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "live.m3u8" {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write([]byte(s.playlist(time.Now())))
		return
	}
	var i int
	if _, err := fmt.Sscanf(name, "s%03d.ts", &i); err != nil || i < 0 || i >= len(s.segs) {
		http.NotFound(w, r)
		return
	}
	s.fetched = append(s.fetched, i)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Write(s.segs[i])
}

// liveEdgeRun is how far behind the live edge one player played.
type liveEdgeRun struct {
	edgeSeg     int     // the newest segment out when the player opened
	firstSeg    int     // the first segment it fetched
	firstPlay   float64 // seconds from open to its clock running
	startLag    float64 // seconds behind the wall clock 2 s after it began to play
	endLag      float64 // the same, averaged over the last 10 s
	minLag      float64
	maxLag      float64
	stalls      int     // AVPlayer's access log count
	stuck       int     // seconds its clock moved less than half a second
	recommended float64 // AVPlayerItem's recommendedTimeOffsetFromLive
}

func (r liveEdgeRun) String() string {
	return fmt.Sprintf("first segment %+d from the edge, playing after %.2fs, behind live %.2fs at start and %.2fs over the last 10s [%.2f..%.2f], %d stalls, %ds stuck, recommended offset from live %.2fs",
		r.firstSeg-r.edgeSeg, r.firstPlay, r.startLag, r.endLag, r.minLag, r.maxLag, r.stalls, r.stuck, r.recommended)
}

// measureLiveEdge plays the server's room for d with open and reads, four
// times a second, the program date time AVPlayer shows against the wall clock.
func measureLiveEdge(t *testing.T, s *liveEdgeServer, phase float64, d time.Duration, open func(url string) (*Live, error)) liveEdgeRun {
	t.Helper()
	srv := httptest.NewServer(s)
	defer srv.Close()
	const edge = 5
	s.goLive(edge, phase)
	opened := time.Now()
	l, err := open(srv.URL + "/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	run := liveEdgeRun{edgeSeg: edge, firstSeg: -1, firstPlay: -1, minLag: math.Inf(1)}
	type sample struct{ at, lag, date float64 }
	var samples []sample
	for time.Since(opened) < d {
		time.Sleep(250 * time.Millisecond)
		var date float64
		var status int
		var failed error
		func() {
			defer autorelease()()
			l.mu.Lock()
			defer l.mu.Unlock()
			if objc.Send[int](l.item, sel("status")) == 2 {
				failed = itemError(l.item)
			}
			status = objc.Send[int](l.player, sel("timeControlStatus"))
			if nd := l.item.Send(sel("currentDate")); nd != 0 {
				date = objc.Send[float64](nd, sel("timeIntervalSince1970"))
			}
		}()
		if failed != nil {
			t.Fatal(failed)
		}
		now := time.Now()
		at := now.Sub(opened).Seconds()
		if run.firstPlay < 0 && date != 0 && status == 2 { // AVPlayerTimeControlStatusPlaying
			run.firstPlay = at
		}
		if run.firstPlay >= 0 && date != 0 {
			samples = append(samples, sample{at, float64(now.UnixNano())/1e9 - date, date})
		}
	}
	if len(samples) == 0 {
		t.Fatal("it never played")
	}
	var endSum float64
	var endN int
	for i, sm := range samples {
		if sm.at >= run.firstPlay+2 {
			if run.startLag == 0 {
				run.startLag = sm.lag
			}
			run.minLag = math.Min(run.minLag, sm.lag)
			run.maxLag = math.Max(run.maxLag, sm.lag)
		}
		if sm.at >= d.Seconds()-10 {
			endSum += sm.lag
			endN++
		}
		for _, next := range samples[i+1:] {
			if next.at-sm.at >= 1 {
				if next.date-sm.date < 0.5 {
					run.stuck++
				}
				break
			}
		}
	}
	run.endLag = endSum / float64(max(endN, 1))
	func() {
		defer autorelease()()
		l.mu.Lock()
		defer l.mu.Unlock()
		run.recommended = objc.Send[cmTime](l.item, sel("recommendedTimeOffsetFromLive")).dur().Seconds()
		if log := l.item.Send(sel("accessLog")); log != 0 {
			evs := log.Send(sel("events"))
			for i := range objc.Send[int](evs, sel("count")) {
				run.stalls += objc.Send[int](evs.Send(sel("objectAtIndex:"), i), sel("numberOfStalls"))
			}
		}
	}()
	s.mu.Lock()
	if len(s.fetched) > 0 {
		run.firstSeg = s.fetched[0]
	}
	s.mu.Unlock()
	return run
}

// A Douyin live room, opened as the app opens one, plays on without a stall
// and no further behind its live edge than AVPlayer's hold-back allows: it
// starts no nearer than three target durations from the end of the playlist
// (#41), so, with whole-GOP segments, 6 to 8 s behind for 2 s GOPs and 12 to
// 16 s for 4 s ones. Neither #EXT-X-START, configuredTimeOffsetFromLive (set
// before or after the item is ready, with a seek to the live edge),
// preferredForwardBufferDuration, nor a first playlist of fewer segments
// brings it nearer; a HOLD-BACK under three target durations fails the item.
// Opt-in, as it plays each room for 25 s: DY_TEST_LIVE_EDGE=1.
func TestLiveEdgeLag(t *testing.T) {
	t.Parallel()
	if os.Getenv("DY_TEST_LIVE_EDGE") == "" {
		t.Skip("DY_TEST_LIVE_EDGE not set")
	}
	for _, room := range []struct {
		name, fps, hlsTime string
		gop                int
	}{{"gop2", "25", "2", 50}, {"gop4", "30000/1001", "4", 120}} {
		t.Run(room.name, func(t *testing.T) {
			s := newLiveEdgeServer(t, room.fps, room.gop, room.hlsTime)
			seg, td := s.durs[5], float64(s.target())
			for _, phase := range []float64{0.1, 0.5, 0.9} {
				r := measureLiveEdge(t, s, phase*seg, 25*time.Second, func(url string) (*Live, error) {
					return OpenNativeWithOptions(t.Context(), url, StreamOptions{}, false)
				})
				t.Logf("segment %.3fs, published %.1fs before open: %v", seg, phase*seg, r)
				if r.stalls > 0 || r.stuck > 0 || r.maxLag-r.minLag > 0.5 {
					t.Errorf("not smooth: %v", r)
				}
				if r.endLag > 3*td+seg+1 {
					t.Errorf("further behind than the hold-back of %.0fs allows: %v", 3*td, r)
				}
			}
		})
	}
}
