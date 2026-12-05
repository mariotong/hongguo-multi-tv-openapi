package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

var subtitleAT struct {
	sync.Once
	err                        error
	open                       func(uintptr, uintptr, uintptr, uintptr, uintptr, uint32, *uintptr) int32
	close                      func(uintptr) int32
	wrap                       func(uintptr, uint8, *uintptr) int32
	dispose                    func(uintptr) int32
	get                        func(uintptr, uint32, *uint32, unsafe.Pointer) int32
	set                        func(uintptr, uint32, uint32, unsafe.Pointer) int32
	seek                       func(uintptr, int64) int32
	read                       func(uintptr, *uint32, *audioBufferList1) int32
	readCallback, sizeCallback uintptr
}

var subtitleRanges sync.Map
var subtitleRangeID atomic.Uint64

type subtitleRange struct {
	ctx         context.Context
	url         string
	size, start int64
	data        []byte
	err         error
}

func initSubtitleAT() {
	a := &subtitleAT
	h, err := purego.Dlopen("/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		a.err = errors.New("系统 AudioToolbox 音频组件不可用")
		return
	}
	purego.RegisterLibFunc(&a.open, h, "AudioFileOpenWithCallbacks")
	purego.RegisterLibFunc(&a.close, h, "AudioFileClose")
	purego.RegisterLibFunc(&a.wrap, h, "ExtAudioFileWrapAudioFileID")
	purego.RegisterLibFunc(&a.dispose, h, "ExtAudioFileDispose")
	purego.RegisterLibFunc(&a.get, h, "ExtAudioFileGetProperty")
	purego.RegisterLibFunc(&a.set, h, "ExtAudioFileSetProperty")
	purego.RegisterLibFunc(&a.seek, h, "ExtAudioFileSeek")
	purego.RegisterLibFunc(&a.read, h, "ExtAudioFileRead")
	a.readCallback = purego.NewCallback(func(id uintptr, pos int64, count uint32, buf unsafe.Pointer, actual *uint32) int32 {
		value, ok := subtitleRanges.Load(id)
		if !ok {
			return -50
		}
		return value.(*subtitleRange).read(pos, unsafe.Slice((*byte)(buf), int(count)), actual)
	})
	a.sizeCallback = purego.NewCallback(func(id uintptr) int64 {
		value, ok := subtitleRanges.Load(id)
		if !ok {
			return 0
		}
		return value.(*subtitleRange).size
	})
}

func (r *subtitleRange) read(pos int64, data []byte, actual *uint32) int32 {
	*actual = 0
	if pos < 0 || r.ctx.Err() != nil || r.err != nil {
		return -50
	}
	if pos >= r.size || len(data) == 0 {
		return 0
	}
	data = data[:min(int64(len(data)), r.size-pos)]
	for len(data) > 0 {
		if pos < r.start || pos >= r.start+int64(len(r.data)) {
			const block = 128 << 10
			from := pos / block * block
			if err := r.fetch(from, min(from+block-1, r.size-1)); err != nil {
				r.err = err
				return -50
			}
		}
		n := copy(data, r.data[pos-r.start:])
		*actual += uint32(n)
		pos += int64(n)
		data = data[n:]
	}
	return 0
}

func (r *subtitleRange) fetch(from, to int64) error {
	ctx, cancel := context.WithTimeout(r.ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return errSubtitleCodec
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	resp, err := subtitleProxyClient.Do(req)
	if err != nil {
		return errors.New("读取视频音频超时或中断，请检查播放网络")
	}
	defer resp.Body.Close()
	var start, end, total int64
	_, rangeErr := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
	if resp.StatusCode != http.StatusPartialContent || rangeErr != nil || start != from || end < start || end > to || total <= end || r.size > 0 && total != r.size {
		return errors.New("视频服务器未提供有效的字节范围，无法定位音频")
	}
	data := make([]byte, end-start+1)
	if _, err := io.ReadFull(resp.Body, data); err != nil {
		return errors.New("读取视频音频中断，请检查播放网络")
	}
	r.size, r.start, r.data = total, start, data
	return nil
}

func decodeRangedSubtitlePCM(ctx context.Context, source string, at time.Duration, emit func(time.Duration, []int16) bool) error {
	a := &subtitleAT
	a.Do(initSubtitleAT)
	if a.err != nil {
		return a.err
	}
	r := &subtitleRange{ctx: ctx, url: source}
	if err := r.fetch(0, (128<<10)-1); err != nil {
		return err
	}
	id := uintptr(subtitleRangeID.Add(1))
	subtitleRanges.Store(id, r)
	defer subtitleRanges.Delete(id)
	decodeError := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		return errSubtitleCodec
	}
	var audioFile, ext uintptr
	if code := a.open(id, a.readCallback, 0, a.sizeCallback, 0, 0, &audioFile); code != 0 {
		VideoDiagf("subtitle AudioFile open failed (%d)", code)
		return decodeError()
	}
	defer a.close(audioFile)
	if a.wrap(audioFile, 0, &ext) != 0 {
		return decodeError()
	}
	defer a.dispose(ext)
	var fileFormat audioStreamBasicDescription
	formatSize := uint32(unsafe.Sizeof(fileFormat))
	if a.get(ext, 0x66666d74, &formatSize, unsafe.Pointer(&fileFormat)) != 0 || fileFormat.SampleRate <= 0 {
		return decodeError()
	}
	clientFormat := audioStreamBasicDescription{
		SampleRate: SubtitleSampleRate, FormatID: 0x6c70636d, FormatFlags: 4 | 8, // signed packed PCM
		BytesPerPacket: 2, FramesPerPacket: 1, BytesPerFrame: 2, ChannelsPerFrame: 1, BitsPerChannel: 16,
	}
	if a.set(ext, 0x63666d74, formatSize, unsafe.Pointer(&clientFormat)) != 0 {
		return decodeError()
	}
	if at > 0 {
		frame := int64(at.Seconds() * fileFormat.SampleRate)
		if code := a.seek(ext, frame); code != 0 {
			VideoDiagf("subtitle ExtAudioFileSeek failed (%d)", code)
			return decodeError()
		}
		at = time.Duration(float64(frame) / fileFormat.SampleRate * float64(time.Second))
	}
	pcm := make([]int16, SubtitleSampleRate/4)
	for ctx.Err() == nil {
		count := uint32(len(pcm))
		buffers := audioBufferList1{NumberBuffers: 1, NumberChannels: 1, DataByteSize: count * 2, Data: unsafe.Pointer(&pcm[0])}
		if code := a.read(ext, &count, &buffers); code != 0 {
			VideoDiagf("subtitle ExtAudioFileRead failed (%d)", code)
			return decodeError()
		}
		if count == 0 || !emit(at, pcm[:count]) {
			return nil
		}
		at += time.Duration(count) * pcmTick
	}
	return ctx.Err()
}
