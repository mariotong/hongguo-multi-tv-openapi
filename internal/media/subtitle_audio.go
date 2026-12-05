package media

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"douyin/internal/netproxy"
)

const SubtitleSampleRate = 16000
const subtitleNativeRate = 48000
const pcmTick = time.Second / SubtitleSampleRate

var errSubtitleCodec = errors.New("无法解码此音轨，请切换到系统支持的音频编码（如 AAC）；DTS、TrueHD 等编码可能不可用")

// SubtitlePCM holds signed 16-bit mono PCM and its half-open media time interval.
type SubtitlePCM struct {
	Start, End time.Duration
	Samples    []int16
}

// SubtitleAudio reads one stream on the caller's worker. Close releases its
// optional private proxy route and cancels any decoder waiting for more PCM.
type SubtitleAudio struct {
	ctx           context.Context
	cancel        context.CancelFunc
	release       func()
	source        string
	hls           *subtitleHLS
	cancelDecoder context.CancelFunc
	blocks        <-chan subtitleBlock
	pending       subtitleBlock
	cursor        time.Duration
	previous      SubtitlePCM
}

type subtitleLocation struct {
	url     string
	headers map[string]string
}

type subtitleBlock struct {
	at  time.Duration
	pcm []int16
	err error
}

// OpenSubtitleAudio reuses the active playback route when one exists. Its
// signed child URLs preserve the original headers, decryption and caches.
func OpenSubtitleAudio(ctx context.Context, active any, source string, opts StreamOptions, live bool) (*SubtitleAudio, error) {
	ctx, cancel := context.WithCancel(ctx)
	a := &SubtitleAudio{ctx: ctx, cancel: cancel}
	if p, ok := active.(interface{ subtitleSource() subtitleLocation }); ok {
		if input := p.subtitleSource(); input.url != "" {
			source = input.url
			if input.headers != nil {
				opts.Headers = input.headers
			}
		}
	}
	if source == "" {
		cancel()
		return nil, errors.New("当前播放器没有可读取的音频来源，请等待视频加载后重新打开 AI 字幕")
	}
	norm, local, err := normalizeLocalSource(source)
	if err == nil {
		a.source = norm
		if !local && subtitleRoute(norm) == nil {
			if opts.Client == nil {
				opts.Client = subtitleMediaClient
			}
			a.source, a.release, err = localProxy.registerOptions(ctx, norm, opts, !live)
		}
	}
	if err != nil {
		cancel()
		return nil, errors.New("无法打开视频音频，请检查播放地址和网络连接")
	}
	route := subtitleRoute(a.source)
	if isPlaylistResponse(a.source, "") {
		if route == nil {
			a.Close()
			return nil, errors.New("AI 字幕需要通过播放器代理读取 HLS 音频")
		}
		a.hls = &subtitleHLS{root: a.source, live: live, cache: make(map[string][]byte), timeline: make(map[int64]time.Duration)}
		if route.sabr != nil && route.sabr.audio != nil || route.dash != nil && route.dash.audio != nil {
			a.hls.media = a.source[:strings.LastIndexByte(a.source, '/')+1] + "audio.m3u8"
		}
	} else if route != nil && route.mp4 != nil && route.mp4.active.Load() {
		a.source = a.source[:strings.LastIndexByte(a.source, '/')+1] + mp4SplitAudio
	}
	return a, nil
}

func subtitleRoute(source string) *proxyRoute {
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "http" || !strings.HasPrefix(u.Path, "/s/") {
		return nil
	}
	route := localProxy.routeOf(source)
	if route != nil && u.Host == route.addr {
		return route
	}
	return nil
}

func (a *SubtitleAudio) Close() {
	a.cancel()
	if a.release != nil {
		a.release()
	}
}

// Read returns up to length of PCM from at. It may return a final partial
// chunk with io.EOF. Calls that move away from the decoder cursor seek anew.
func (a *SubtitleAudio) Read(ctx context.Context, at, length time.Duration) (SubtitlePCM, error) {
	if length < pcmTick {
		return SubtitlePCM{}, io.EOF
	}
	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.ctx, cancel)
	defer stop()
	defer cancel()
	if a.hls != nil {
		return a.hls.read(readCtx, at, length)
	}
	chunk, err := a.readProgressive(readCtx, at, length)
	if err == nil {
		a.previous = chunk
	} else {
		a.previous = SubtitlePCM{}
	}
	return chunk, err
}

func (a *SubtitleAudio) readProgressive(ctx context.Context, at, length time.Duration) (SubtitlePCM, error) {
	out := newSubtitlePCM(at, length)
	if a.blocks != nil && at >= a.previous.Start && at < a.previous.End && at+length >= a.cursor {
		out.appendAt(a.previous.Start, a.previous.Samples)
	}
	at = out.End
	if a.blocks == nil || a.cursor != at {
		a.resetDecoder()
		decodeCtx, cancel := context.WithCancel(a.ctx)
		a.cancelDecoder = cancel
		blocks := make(chan subtitleBlock, 1)
		a.blocks = blocks
		go func() {
			defer close(blocks)
			err := decodeSubtitlePCM(decodeCtx, a.source, at, func(pts time.Duration, samples []int16) bool {
				select {
				case blocks <- subtitleBlock{at: pts, pcm: append([]int16(nil), samples...)}:
					return true
				case <-decodeCtx.Done():
					return false
				}
			})
			if err != nil {
				select {
				case blocks <- subtitleBlock{err: err}:
				case <-decodeCtx.Done():
				}
			}
		}()
	}
	for len(out.Samples) < cap(out.Samples) {
		if len(a.pending.pcm) == 0 {
			select {
			case <-ctx.Done():
				a.resetDecoder()
				return SubtitlePCM{}, ctx.Err()
			case b, ok := <-a.blocks:
				if !ok || b.err != nil {
					a.resetDecoder()
					if b.err != nil {
						return out, b.err
					}
					return out, io.EOF
				}
				a.pending = b
			}
		}
		consumed := out.appendAt(a.pending.at, a.pending.pcm)
		a.pending.at += time.Duration(consumed) * pcmTick
		a.pending.pcm = a.pending.pcm[consumed:]
	}
	a.cursor = out.End
	return out, nil
}

func (a *SubtitleAudio) resetDecoder() {
	if a.cancelDecoder != nil {
		a.cancelDecoder()
	}
	a.blocks, a.pending = nil, subtitleBlock{}
}

func newSubtitlePCM(at, length time.Duration) SubtitlePCM {
	return SubtitlePCM{Start: at, End: at, Samples: make([]int16, 0, length/pcmTick)}
}

// Insert samples on the playback clock, trimming preroll and preserving gaps.
func (b *SubtitlePCM) appendAt(at time.Duration, samples []int16) int {
	offset := int((at - b.End).Round(pcmTick) / pcmTick)
	skip := min(len(samples), max(0, -offset))
	b.pad(min(max(offset, 0), cap(b.Samples)-len(b.Samples)))
	n := min(len(samples)-skip, cap(b.Samples)-len(b.Samples))
	b.Samples = append(b.Samples, samples[skip:skip+n]...)
	b.End = b.Start + time.Duration(len(b.Samples))*pcmTick
	return skip + n
}

func (b *SubtitlePCM) pad(n int) {
	if n > 0 {
		from := len(b.Samples)
		b.Samples = b.Samples[:from+n]
		clear(b.Samples[from:])
		b.End = b.Start + time.Duration(len(b.Samples))*pcmTick
	}
}

// Windows and macOS negotiate the same 48 kHz stereo float format as the
// existing media decoders. Preserve phase across sample buffers.
type subtitleDownmix struct {
	count int
	sum   float64
	at    time.Duration
	next  time.Duration
	pcm   []int16
}

func (d *subtitleDownmix) emit(at time.Duration, samples []float32, emit func(time.Duration, []int16) bool) bool {
	if (at - d.next).Abs() > time.Millisecond {
		d.count, d.sum = 0, 0
	}
	d.pcm = d.pcm[:0]
	first := at
	for i := 0; i+1 < len(samples); i += 2 {
		if d.count == 0 {
			d.at = at + time.Duration(i/2)*time.Second/subtitleNativeRate
		}
		d.sum += (float64(samples[i]) + float64(samples[i+1])) / 2
		d.count++
		if d.count == subtitleNativeRate/SubtitleSampleRate {
			if len(d.pcm) == 0 {
				first = d.at
			}
			v := d.sum / float64(d.count)
			if math.IsNaN(v) {
				v = 0
			}
			d.pcm = append(d.pcm, int16(max(-32768, min(32767, math.Round(v*32768)))))
			d.count, d.sum = 0, 0
		}
	}
	d.next = at + time.Duration(len(samples)/2)*time.Second/subtitleNativeRate
	return len(d.pcm) == 0 || emit(first, d.pcm)
}

var subtitleMediaClient = &http.Client{Transport: netproxy.NewTransport((*netproxy.Resolver)(nil).Proxy)}

var subtitleProxyClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
