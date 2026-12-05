package media

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/ebitengine/purego/objc"
)

// Music plays a 图文 post's music: sound alone, looped over its part. On
// macOS AVPlayer plays it, as it plays a video's sound, with no picture
// output and no layer; the loudness tap and the volume are Live's.
type Music struct {
	l          *Live
	start, end time.Duration // the part looped; end 0 for to the end
	stop       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once

	mu  sync.Mutex
	err error
}

// musicReadyWait bounds how long OpenMusic waits for AVPlayer to read the
// music's head, under ctx.
const musicReadyWait = 15 * time.Second

// OpenMusic opens the music at url paused at start, once AVPlayer can play
// it, as long as ctx lets it wait. It loops over [start, end), end 0 or
// before start meaning to its end. Play starts it.
func OpenMusic(ctx context.Context, url string, opts StreamOptions, start, end time.Duration) (*Music, error) {
	l, err := openStreamOptions(ctx, url, opts, true, false)
	if err != nil {
		return nil, err
	}
	l.Pause()
	if end <= start {
		end = 0
	}
	m := &Music{l: l, start: max(0, start), end: end, stop: make(chan struct{}), done: make(chan struct{})}
	wait, cancel := context.WithTimeout(ctx, musicReadyWait)
	defer cancel()
	if err := l.waitAudio(wait); err != nil {
		l.Close()
		return nil, err
	}
	if dur := l.Duration(); dur > 0 {
		if m.start >= dur {
			m.start, m.end = 0, 0
		} else if m.end >= dur {
			m.end = 0
		}
	}
	if m.start > 0 {
		l.Seek(m.start)
	}
	go m.run()
	return m, nil
}

// waitAudio waits for the item to be ready to play, which a stream of sound
// alone is without ever having a picture size (WaitReady's).
func (l *Live) waitAudio(ctx context.Context) error {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		ok, err := l.audioReady()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("media: the music did not load: " + ctx.Err().Error())
		case <-t.C:
		}
	}
}

func (l *Live) audioReady() (bool, error) {
	defer autorelease()()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false, io.EOF
	}
	l.levelLocked()
	switch objc.Send[int](l.item, sel("status")) {
	case 2:
		return false, itemError(l.item)
	case 1:
		return true, nil
	}
	return false, nil
}

// run services the player as Next does a video's, which nothing calls for
// sound alone: seeks finishing, stalls, the tap, and the loop.
func (m *Music) run() {
	defer close(m.done)
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}
		deadline := time.Now().Add(time.Minute)
		_, err, _ := m.l.poll(&deadline)
		switch {
		case err == io.EOF: // played to its end, or closed
			select {
			case <-m.stop:
				return
			default:
			}
			m.l.Seek(m.start)
		case err != nil:
			m.mu.Lock()
			m.err = err
			m.mu.Unlock()
			return
		case m.end > 0 && m.Playing() && !m.l.Seeking() && m.l.Position() >= m.end:
			m.l.Seek(m.start)
		}
	}
}

func (m *Music) Play()                   { m.l.Play() }
func (m *Music) Pause()                  { m.l.Pause() }
func (m *Music) SetMuted(muted bool)     { m.l.SetMuted(muted) }
func (m *Music) SetVolume(v float64)     { m.l.SetVolume(v) }
func (m *Music) SetLoudnessNorm(on bool) { m.l.SetLoudnessNorm(on) }
func (m *Music) Position() time.Duration { return m.l.Position() }
func (m *Music) Duration() time.Duration { return m.l.Duration() }

// Playing reports whether the music plays, not paused or closed.
func (m *Music) Playing() bool {
	m.l.mu.Lock()
	defer m.l.mu.Unlock()
	return !m.l.closed && !m.l.paused
}

// Err is why the music stopped, nil while it plays or after Close.
func (m *Music) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

// Close stops the music and lets AVPlayer go.
func (m *Music) Close() {
	m.closeOnce.Do(func() {
		close(m.stop)
		<-m.done
		m.l.Close()
	})
}
