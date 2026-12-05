//go:build windows

package media

import (
	"fmt"
	"sync"
	"time"

	"github.com/egoist/mygo/audio"
)

// splitAudio is the sound of a split stream (StreamOptions.SplitAudio):
// mygo/audio plays it, time-stretched, while Media Foundation plays the
// picture without sound, which then changes speed without a stall (#26).
// The picture keeps the time: the sound follows it, a little faster or
// slower while it is near, from where the picture is when it is not.
type splitAudio struct {
	split *hlsSplit
	base  string // the route's audio.ts
	p     *audio.Player
	mp4   *mp4Sound

	// The picture's and the sound's last positions, and when they moved
	// to them.
	lastV, lastA     time.Duration
	lastVAt, lastAAt time.Time
	speed            float64   // what p plays at
	seekAt           time.Time // when p was last sent where the picture is
}

const (
	splitStall    = 200 * time.Millisecond // the picture stands this long: it waits
	splitResync   = 400 * time.Millisecond // the sound is this far off: it seeks
	splitSettle   = 2 * time.Second        // after a seek, the sound gets this to start
	splitMaxNudge = 0.08                   // the most the sound plays off speed to catch up
)

func (s *splitAudio) state() splitState {
	if s.mp4 != nil {
		return splitOn
	}
	return s.split.current()
}

// syncLocked, from Live.Sync, starts the sound once the proxy split the
// stream, and keeps it with the picture.
func (s *splitAudio) syncLocked(l *Live) {
	if s.p == nil {
		dec := &splitDecoder{split: s.split, base: s.base}
		s.p = audio.NewPlayer(dec)
		s.p.SetPreservesPitch(true)
		s.speed = 0
		l.applyVolumeLocked()
	}
	now := time.Now()
	v := l.vp.Position()
	if s.split != nil {
		s.split.setPlayhead(v)
	}
	if v != s.lastV {
		s.lastV, s.lastVAt = v, now
	}
	if l.paused || l.seeking || l.hasPending || now.Sub(s.lastVAt) > splitStall {
		if s.p.Playing() {
			s.p.Pause()
		}
		return
	}
	d := v - s.p.Position()
	if !s.p.Playing() {
		if s.mp4 != nil && s.mp4.ended.Load() && v >= s.p.Duration()-splitResync {
			return // the sound finished before the video looped
		}
		// Resumed where it paused, it goes on; after a seek, from there.
		if d > splitResync || d < -splitResync {
			s.seek(v, now)
		}
		s.setSpeed(l.speed)
		s.p.Play()
		return
	}
	if a := s.p.Position(); a != s.lastA {
		s.lastA, s.lastAAt = a, now
	}
	// Behind, once it sounds, it skips ahead in what is open, which is
	// quick; ahead, it opens again, and gets time to start.
	sounds := now.Sub(s.lastAAt) < 100*time.Millisecond
	if d > splitResync && sounds || d < -splitResync && now.Sub(s.seekAt) > splitSettle {
		s.seek(v, now)
		return
	}
	nudge := min(max(d.Seconds()*0.5, -splitMaxNudge), splitMaxNudge)
	s.setSpeed(l.speed * (1 + nudge))
}

func (s *splitAudio) seek(v time.Duration, now time.Time) {
	VideoDiagf("split sound to %v from %v", v, s.p.Position())
	s.p.Seek(v)
	s.seekAt = now
	s.lastA, s.lastAAt = s.p.Position(), time.Time{}
}

func (s *splitAudio) setSpeed(r float64) {
	if d := r - s.speed; d > 0.002 || d < -0.002 {
		s.p.SetSpeed(r)
		s.speed = r
	}
}

func (s *splitAudio) close() {
	if s.p != nil {
		s.p.Close()
	}
}

// splitDecoder decodes audio.ts with Media Foundation, from the segment a
// position is in. It keeps what it decoded last, as the player decodes about
// a second ahead of what it plays: catching up with the picture, a seek
// lands in that, or a little ahead, without opening the stream again.
type splitDecoder struct {
	split *hlsSplit
	base  string

	mu      sync.Mutex
	dec     *AudioDecoder
	pos     int64     // the frame Read gives next, counted from the start
	decNext int64     // the frame dec decodes next
	hist    []float32 // the frames up to decNext, from histAt
	histAt  int64
	pending []float32 // of hist, the frames from pos, given before dec's
	buf     []float32
}

const (
	splitSkipMax = 15 * sampleRate // ahead of what is decoded, a seek decodes to it
	splitHistMax = 3 * sampleRate  // frames kept
)

func (d *splitDecoder) SampleRate() int { return sampleRate }
func (d *splitDecoder) Channels() int   { return 2 }
func (d *splitDecoder) Len() int64 {
	return int64(d.split.length().Seconds() * sampleRate)
}

func (d *splitDecoder) SetPosition(frame int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dec != nil && frame >= d.histAt && frame <= d.decNext+splitSkipMax {
		d.pos = frame
		d.pending = nil
		if frame < d.decNext {
			d.pending = append([]float32(nil), d.hist[2*(frame-d.histAt):]...)
		}
		return nil
	}
	return d.openLocked(frame)
}

func (d *splitDecoder) openLocked(frame int64) error {
	if d.dec != nil {
		d.dec.Close()
		d.dec = nil
	}
	ensureMTAAnchor()
	at := time.Duration(frame) * time.Second / sampleRate
	i, start := d.split.locate(at)
	dec, err := openAudioDecoder(fmt.Sprintf("%s?from=%d", d.base, i))
	if err != nil {
		VideoDiagf("split audio open %d: %v", i, err)
		return err
	}
	d.dec = dec
	d.pos = frame
	// The sound may begin before the picture in the segment: what the
	// picture begins with is at at-start past where the sound does.
	d.decNext = frame - max(0, int64((at-start+d.split.leadOf(i)).Seconds()*sampleRate))
	d.hist, d.histAt, d.pending = d.hist[:0], d.decNext, nil
	return nil
}

// decode reads dec into dst, keeping what it read.
func (d *splitDecoder) decode(dst []float32) (int, error) {
	n, err := d.dec.Read(dst)
	d.hist = append(d.hist, dst[:n]...)
	d.decNext += int64(n / 2)
	if over := len(d.hist)/2 - splitHistMax; over > 0 {
		d.hist = append(d.hist[:0], d.hist[2*over:]...)
		d.histAt += int64(over)
	}
	return n, err
}

func (d *splitDecoder) Read(samples []float32) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dec == nil {
		if err := d.openLocked(d.pos); err != nil {
			return 0, err
		}
	}
	if len(d.pending) > 0 {
		n := copy(samples, d.pending)
		n -= n % 2
		d.pending = d.pending[n:]
		d.pos += int64(n / 2)
		return n, nil
	}
	for d.decNext < d.pos {
		if len(d.buf) < 4096 {
			d.buf = make([]float32, 4096)
		}
		if _, err := d.decode(d.buf[:min(int64(len(d.buf)), 2*(d.pos-d.decNext))]); err != nil {
			return 0, err
		}
	}
	n, err := d.decode(samples)
	d.pos += int64(n / 2)
	return n, err
}

func (d *splitDecoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dec != nil {
		d.dec.Close()
		d.dec = nil
	}
	return nil
}
