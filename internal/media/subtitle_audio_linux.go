//go:build linux && !android

package media

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	subtitleGSTNull    = 1
	subtitleGSTPaused  = 3
	subtitleGSTPlaying = 4

	subtitleGSTStateFailure   = 0
	subtitleGSTStateAsync     = 2
	subtitleGSTMessageError   = 1 << 1
	subtitleGSTFormatTime     = 3
	subtitleGSTSeekFlush      = 1 << 0
	subtitleGSTSeekAccurate   = 1 << 1
	subtitleGSTGTypeString    = 16 << 2
	subtitleGSTGTypeObject    = 20 << 2
	subtitleGSTPoll           = 50 * time.Millisecond
	subtitleGSTStall          = 30 * time.Second
	subtitleGSTInstallRuntime = "请安装 GStreamer 1.x 和 gst-plugins-base"
	subtitleGSTInstallCodecs  = "请检查媒体是否包含可解码的音轨，并安装对应的 GStreamer 插件（gst-plugins-good、gst-plugins-bad、gst-plugins-ugly 或 gst-libav）"
)

var subtitleGST struct {
	once          sync.Once
	err           error
	initCheck     func(uintptr, uintptr, **subtitleGSTError) int32
	makeElement   func(string, uintptr) uintptr
	refSink       func(uintptr) uintptr
	unref         func(uintptr)
	miniUnref     func(uintptr)
	getBus        func(uintptr) uintptr
	setState      func(uintptr, int32) int32
	getState      func(uintptr, uintptr, uintptr, uint64) int32
	seekSimple    func(uintptr, int32, uint32, int64) int32
	popBus        func(uintptr, uint64, uint32) uintptr
	parseError    func(uintptr, **subtitleGSTError, uintptr)
	resourceError func() uint32
	setArg        func(uintptr, string, string)
	setProperty   func(uintptr, string, *subtitleGSTValue)
	initValue     func(*subtitleGSTValue, uintptr) uintptr
	unsetValue    func(*subtitleGSTValue)
	setString     func(*subtitleGSTValue, string)
	setObject     func(*subtitleGSTValue, uintptr)
	freeError     func(*subtitleGSTError)
	tryPull       func(uintptr, uint64) uintptr
	isEOS         func(uintptr) int32
	getBuffer     func(uintptr) *subtitleGSTBuffer
	getSegment    func(uintptr) uintptr
	toStreamTime  func(uintptr, int32, uint64) uint64
	getSize       func(*subtitleGSTBuffer) uintptr
	extract       func(*subtitleGSTBuffer, uintptr, unsafe.Pointer, uintptr) uintptr
}

type subtitleGSTValue struct {
	typ  uintptr
	data [2]uint64
}

type subtitleGSTError struct {
	domain  uint32
	code    int32
	message *byte
}

// GstBuffer exposes PTS through a C macro, after its GstMiniObject and pool.
type subtitleGSTBuffer struct {
	_ struct {
		typ                   uintptr
		refCount, lock, flags uint32
		copy, dispose, free   uintptr
		privUint              uint32
		privPointer           uintptr
	}
	_   uintptr
	pts uint64
}

func loadSubtitleGST() error {
	gst := &subtitleGST
	gst.once.Do(func() {
		gst.err = initSubtitleGST()
	})
	return gst.err
}

func initSubtitleGST() error {
	gst := &subtitleGST
	for _, lib := range []struct {
		name  string
		binds map[string]any
	}{
		{"libgstreamer-1.0.so.0", map[string]any{
			"gst_init_check":             &gst.initCheck,
			"gst_element_factory_make":   &gst.makeElement,
			"gst_object_ref_sink":        &gst.refSink,
			"gst_object_unref":           &gst.unref,
			"gst_mini_object_unref":      &gst.miniUnref,
			"gst_element_get_bus":        &gst.getBus,
			"gst_element_set_state":      &gst.setState,
			"gst_element_get_state":      &gst.getState,
			"gst_element_seek_simple":    &gst.seekSimple,
			"gst_bus_timed_pop_filtered": &gst.popBus,
			"gst_message_parse_error":    &gst.parseError,
			"gst_resource_error_quark":   &gst.resourceError,
			"gst_util_set_object_arg":    &gst.setArg,
			"gst_sample_get_buffer":      &gst.getBuffer,
			"gst_sample_get_segment":     &gst.getSegment,
			"gst_segment_to_stream_time": &gst.toStreamTime,
			"gst_buffer_get_size":        &gst.getSize,
			"gst_buffer_extract":         &gst.extract,
			"g_object_set_property":      &gst.setProperty,
			"g_value_init":               &gst.initValue,
			"g_value_unset":              &gst.unsetValue,
			"g_value_set_string":         &gst.setString,
			"g_value_set_object":         &gst.setObject,
			"g_error_free":               &gst.freeError,
		}},
		{"libgstapp-1.0.so.0", map[string]any{
			"gst_app_sink_try_pull_sample": &gst.tryPull,
			"gst_app_sink_is_eos":          &gst.isEOS,
		}},
	} {
		handle, err := purego.Dlopen(lib.name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return fmt.Errorf("字幕音频无法加载 %s，%s：%w", lib.name, subtitleGSTInstallRuntime, err)
		}
		for name, fn := range lib.binds {
			symbol, err := purego.Dlsym(handle, name)
			if err != nil {
				return fmt.Errorf("字幕音频缺少 GStreamer 接口 %s，请升级 GStreamer 1.x 和 gst-plugins-base：%w", name, err)
			}
			purego.RegisterFunc(fn, symbol)
		}
	}
	var nativeErr *subtitleGSTError
	if gst.initCheck(0, 0, &nativeErr) == 0 {
		return fmt.Errorf("字幕音频无法初始化 GStreamer，%s：%s", subtitleGSTInstallRuntime, subtitleGSTErrorText(nativeErr))
	}
	return nil
}

func subtitleGSTErrorText(nativeErr *subtitleGSTError) string {
	if nativeErr == nil {
		return "未知错误"
	}
	defer subtitleGST.freeError(nativeErr)
	if nativeErr.message == nil {
		return "未知错误"
	}
	p := unsafe.Pointer(nativeErr.message)
	n := 0
	for *(*byte)(unsafe.Add(p, n)) != 0 {
		n++
	}
	return string(unsafe.Slice(nativeErr.message, n))
}

type subtitleGSTChunk struct {
	at  time.Duration
	pcm []int16
}

func decodeSubtitlePCM(ctx context.Context, source string, at time.Duration, emit func(time.Duration, []int16) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	viaHTTP := strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
	uri := source
	if !viaHTTP {
		path, err := filepath.Abs(source)
		if err != nil {
			return fmt.Errorf("无法解析字幕音频文件路径：%w", err)
		}
		uri = (&url.URL{Scheme: "file", Path: path}).String()
	}

	// State changes and flushing seeks can enter plugin code synchronously.
	// Keep native ownership on one worker so cancellation does not race teardown.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	chunks := make(chan subtitleGSTChunk)
	result := make(chan error, 1)
	go func() {
		var pipeline subtitleGSTPipeline
		defer pipeline.close()
		result <- pipeline.read(ctx, uri, viaHTTP && at > 0, at, chunks)
	}()

	stall := time.NewTimer(subtitleGSTStall)
	defer stall.Stop()
	for {
		select {
		case chunk := <-chunks:
			if err := ctx.Err(); err != nil {
				return err
			}
			stall.Stop()
			if !emit(chunk.at, chunk.pcm) {
				return ctx.Err()
			}
			stall.Reset(subtitleGSTStall)
		case err := <-result:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-stall.C:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("GStreamer 读取字幕音频超时，请检查媒体文件或网络后重试")
		}
	}
}

type subtitleGSTPipeline struct {
	player uintptr
	bus    uintptr
}

func (p *subtitleGSTPipeline) close() {
	gst := &subtitleGST
	if p.player != 0 {
		gst.setState(p.player, subtitleGSTNull)
		gst.unref(p.player)
	}
	if p.bus != 0 {
		gst.unref(p.bus)
	}
}

func (p *subtitleGSTPipeline) read(ctx context.Context, uri string, download bool, at time.Duration, chunks chan<- subtitleGSTChunk) error {
	if err := loadSubtitleGST(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	gst := &subtitleGST
	p.player = gst.makeElement("playbin", 0)
	if p.player == 0 {
		return fmt.Errorf("GStreamer 缺少 playbin 插件，%s", subtitleGSTInstallRuntime)
	}
	gst.refSink(p.player)
	sink := gst.makeElement("appsink", 0)
	if sink == 0 {
		return fmt.Errorf("GStreamer 缺少 appsink 插件，%s", subtitleGSTInstallRuntime)
	}
	gst.refSink(sink)
	defer gst.unref(sink)

	format := "S16LE"
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		format = "S16BE"
	}
	gst.setArg(sink, "caps", fmt.Sprintf("audio/x-raw,format=%s,layout=interleaved,rate=%d,channels=1", format, SubtitleSampleRate))
	gst.setArg(sink, "sync", "false")
	gst.setArg(sink, "max-buffers", "4")
	gst.setArg(sink, "enable-last-sample", "false")

	flags := "audio"
	if download {
		// Allow pull-mode demuxers to seek through progressive HTTP media.
		flags = "audio+download"
		gst.setArg(p.player, "ring-buffer-max-size", "33554432")
	}
	gst.setArg(p.player, "flags", flags)
	var value subtitleGSTValue
	gst.initValue(&value, subtitleGSTGTypeObject)
	gst.setObject(&value, sink)
	gst.setProperty(p.player, "audio-sink", &value)
	gst.unsetValue(&value)
	gst.initValue(&value, subtitleGSTGTypeString)
	gst.setString(&value, uri)
	gst.setProperty(p.player, "uri", &value)
	gst.unsetValue(&value)

	p.bus = gst.getBus(p.player)
	if p.bus == 0 {
		return errors.New("无法读取 GStreamer 字幕音频管线状态，请检查 GStreamer 安装")
	}
	if at > 0 {
		if gst.setState(p.player, subtitleGSTPaused) == subtitleGSTStateFailure {
			return p.startError()
		}
		if err := p.waitForState(ctx); err != nil {
			return err
		}
		if gst.seekSimple(p.player, subtitleGSTFormatTime, subtitleGSTSeekFlush|subtitleGSTSeekAccurate, int64(at)) == 0 {
			if err := p.busError(); err != nil {
				return err
			}
			return errors.New("GStreamer 无法定位字幕音频，请确认媒体支持拖动进度条且该位置可播放")
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if gst.setState(p.player, subtitleGSTPlaying) == subtitleGSTStateFailure {
		return p.startError()
	}
	if err := p.waitForState(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if err := p.busError(); err != nil {
			return err
		}
		sample := gst.tryPull(sink, uint64(subtitleGSTPoll))
		if sample == 0 {
			if gst.isEOS(sink) != 0 {
				if err := p.busError(); err != nil {
					return err
				}
				return io.EOF
			}
			continue
		}
		chunk, err := readSubtitleGSTSample(sample)
		gst.miniUnref(sample)
		if err != nil {
			return err
		}
		if len(chunk.pcm) > 0 {
			select {
			case chunks <- chunk:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return ctx.Err()
}

func (p *subtitleGSTPipeline) waitForState(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := p.busError(); err != nil {
			return err
		}
		switch subtitleGST.getState(p.player, 0, 0, uint64(subtitleGSTPoll)) {
		case subtitleGSTStateFailure:
			return p.startError()
		case subtitleGSTStateAsync:
			continue
		default:
			return nil
		}
	}
	return ctx.Err()
}

func (p *subtitleGSTPipeline) startError() error {
	if err := p.busError(); err != nil {
		return err
	}
	return fmt.Errorf("GStreamer 无法打开字幕音频，%s", subtitleGSTInstallCodecs)
}

func (p *subtitleGSTPipeline) busError() error {
	gst := &subtitleGST
	msg := gst.popBus(p.bus, 0, subtitleGSTMessageError)
	if msg == 0 {
		return nil
	}
	defer gst.miniUnref(msg)
	var nativeErr *subtitleGSTError
	gst.parseError(msg, &nativeErr, 0)
	if nativeErr != nil && nativeErr.domain == gst.resourceError() {
		return fmt.Errorf("GStreamer 无法读取字幕音频，请检查媒体文件、网络和缓存目录权限：%s", subtitleGSTErrorText(nativeErr))
	}
	return fmt.Errorf("GStreamer 无法解码字幕音频，%s：%s", subtitleGSTInstallCodecs, subtitleGSTErrorText(nativeErr))
}

func readSubtitleGSTSample(sample uintptr) (subtitleGSTChunk, error) {
	gst := &subtitleGST
	buffer := gst.getBuffer(sample)
	if buffer == nil {
		return subtitleGSTChunk{}, nil
	}
	size := gst.getSize(buffer)
	if size == 0 {
		return subtitleGSTChunk{}, nil
	}
	if size%2 != 0 || size > uintptr(^uint(0)>>1) {
		return subtitleGSTChunk{}, errors.New("GStreamer 返回了无效的字幕音频 PCM 数据")
	}
	segment := gst.getSegment(sample)
	if segment == 0 || buffer.pts == ^uint64(0) {
		return subtitleGSTChunk{}, errors.New("媒体缺少有效的字幕音频时间戳")
	}
	pts := gst.toStreamTime(segment, subtitleGSTFormatTime, buffer.pts)
	if pts > uint64(1<<63-1) {
		return subtitleGSTChunk{}, errors.New("GStreamer 无法将字幕音频时间戳转换为媒体时间")
	}
	pcm := make([]int16, size/2)
	if gst.extract(buffer, 0, unsafe.Pointer(unsafe.SliceData(pcm)), size) != size {
		return subtitleGSTChunk{}, errors.New("无法读取 GStreamer 字幕音频 PCM 数据")
	}
	return subtitleGSTChunk{at: time.Duration(pts), pcm: pcm}, nil
}
