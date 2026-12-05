//go:build windows

package media

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/egoist/mygo/audio"
)

// Music plays a 图文 post's music: sound alone, looped over its part. On
// Windows IMFSourceReader decodes it through the loopback proxy, which adds
// the CDN's Referer, and mygo/audio plays the PCM: no IMFMediaEngine, no
// D3D11 device for a sound without a picture.
type Music struct {
	p       *audio.Player
	norm    *atomic.Bool // 音量均衡, read by the decoder ahead of the player
	release func()

	mu     sync.Mutex
	vol    float64
	muted  bool
	closed bool
}

// OpenMusic opens the music at source paused at start, once Media Foundation
// has read its head. It loops over [start, end), end 0 or before start
// meaning to its end. Play starts it.
func OpenMusic(ctx context.Context, source string, opts StreamOptions, start, end time.Duration) (*Music, error) {
	if source == "" {
		return nil, errors.New("media: empty music address")
	}
	ensureMTAAnchor() // the player's goroutines read the decoder from threads with no COM of their own
	proxyURL, release, err := localProxy.registerOptions(ctx, source, opts, true)
	if err != nil {
		return nil, err
	}
	dec, err := openAudioDecoder(proxyURL)
	if err != nil {
		release()
		return nil, err
	}
	norm := &atomic.Bool{}
	norm.Store(opts.LoudnessNorm)
	proc := NewLoudnessProcessor()
	proc.Reset(sampleRate, 2, opts.Loudness)
	p := audio.NewPlayer(&levelledAudio{AudioDecoder: dec, proc: proc, on: norm})
	start = max(0, start)
	if end <= start {
		end = 0
	}
	if dur := dec.f.Duration; dur > 0 {
		if start >= dur {
			start, end = 0, 0
		} else if end >= dur {
			end = 0
		}
	}
	p.SetLoopRange(start, end)
	if start > 0 {
		p.Seek(start)
	}
	m := &Music{p: p, norm: norm, release: release, vol: 1}
	m.apply()
	return m, nil
}

// openAudioDecoder opens source's first audio stream as float32 48 kHz
// stereo, reading its length, so that the player's first Read does not wait
// for the network.
func openAudioDecoder(source string) (*AudioDecoder, error) {
	reader, err := createSourceReader(source, false)
	if err != nil {
		return nil, err
	}
	var amt uintptr
	hr := mfCall(reader, vtSRGetNativeMediaType, mfFirstAudioStream, 0, uintptr(unsafe.Pointer(&amt)))
	if mfFailed(hr) || amt == 0 {
		mfRelease(&reader)
		return nil, errors.New("media: the music has no audio track")
	}
	mfRelease(&amt)
	f := &File{source: source, hasAudio: true, Duration: presentationDuration(reader)}
	if err := configureAudioReader(reader); err != nil {
		mfRelease(&reader)
		return nil, err
	}
	return &AudioDecoder{f: f, reader: reader}, nil
}

// levelledAudio levels the decoded PCM toward LoudnessTargetLUFS while 音量
// 均衡 is on, as the macOS tap does AVPlayer's.
type levelledAudio struct {
	*AudioDecoder
	proc *LoudnessProcessor
	on   *atomic.Bool
}

func (l *levelledAudio) Read(samples []float32) (int, error) {
	n, err := l.AudioDecoder.Read(samples)
	if n > 0 && l.on.Load() {
		l.proc.ProcessInterleaved(samples[:n], n/2, 2)
	}
	return n, err
}

func (m *Music) apply() {
	v := m.vol
	if m.muted {
		v = 0
	}
	m.p.SetVolume(v)
}

func (m *Music) Play() { m.p.Play() }

func (m *Music) Pause() { m.p.Pause() }

func (m *Music) SetMuted(muted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.muted = muted
	m.apply()
}

// SetVolume sets the music's sound, from 0 to 1.
func (m *Music) SetVolume(v float64) {
	if math.IsNaN(v) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vol = clamp(v, 0, 1)
	m.apply()
}

func (m *Music) SetLoudnessNorm(on bool) { m.norm.Store(on) }

func (m *Music) Position() time.Duration { return m.p.Position() }
func (m *Music) Duration() time.Duration { return m.p.Duration() }
func (m *Music) Playing() bool           { return m.p.Playing() }

// Err is why the music stopped: mygo/audio's output failing, nil otherwise.
func (m *Music) Err() error { return audio.Err() }

// Close stops the music and frees its decoder and proxy route.
func (m *Music) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	m.p.Close() // closes the decoder
	m.release()
}
