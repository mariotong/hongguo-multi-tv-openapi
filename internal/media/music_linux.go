//go:build linux && !android

package media

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
)

// Music plays a 图文 post's background audio on Linux through mygo/ui/video
// (GStreamer) and the local loopback proxy.
type Music struct {
	mu      sync.Mutex
	vp      *ui.VideoPlayer
	release func()
	vol     float64
	muted   bool
	closed  bool
	start   time.Duration
}

func OpenMusic(ctx context.Context, source string, opts StreamOptions, start, end time.Duration) (*Music, error) {
	if source == "" {
		return nil, errors.New("media: empty music address")
	}
	proxyURL, release, err := localProxy.registerOptions(ctx, source, opts, true)
	if err != nil {
		return nil, err
	}
	vp, err := video.OpenURL(proxyURL)
	if err != nil {
		release()
		return nil, err
	}
	vp.SetLoop(true)
	vp.Pause()
	start = max(0, start)
	if start > 0 {
		vp.Seek(start)
	}
	m := &Music{vp: vp, release: release, vol: 1, start: start}
	m.applyLocked()
	return m, nil
}

func (m *Music) applyLocked() {
	if m.closed || m.vp == nil {
		return
	}
	m.vp.SetMuted(m.muted)
	m.vp.SetVolume(m.vol)
}

func (m *Music) Play() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return
	}
	m.applyLocked()
	m.vp.Play()
}

func (m *Music) Pause() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return
	}
	m.vp.Pause()
}

func (m *Music) SetMuted(muted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.muted = muted
	m.applyLocked()
}

func (m *Music) SetVolume(v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vol = max(0, min(1, v))
	m.applyLocked()
}

func (m *Music) SetLoudnessNorm(on bool) {}

func (m *Music) Position() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return 0
	}
	return m.vp.Position()
}

func (m *Music) Duration() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return 0
	}
	return m.vp.Duration()
}

func (m *Music) Playing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return false
	}
	return m.vp.Playing()
}

func (m *Music) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vp == nil {
		return nil
	}
	return m.vp.Err()
}

func (m *Music) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	vp := m.vp
	m.vp = nil
	rel := m.release
	m.release = nil
	m.mu.Unlock()
	if rel != nil {
		rel()
	}
	if vp != nil {
		vp.Close()
	}
}
