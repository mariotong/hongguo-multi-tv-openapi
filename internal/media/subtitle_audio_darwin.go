package media

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var subtitleCM struct {
	sync.Once
	pts func(uintptr) cmTime
}

func decodeSubtitlePCM(ctx context.Context, source string, at time.Duration, emit func(time.Duration, []int16) bool) error {
	norm, local, err := normalizeLocalSource(source)
	if err != nil {
		return errSubtitleCodec
	}
	if !local {
		return decodeRangedSubtitlePCM(ctx, norm, at, emit)
	}
	defer autorelease()()
	subtitleCM.Do(func() {
		h, err := purego.Dlopen("/System/Library/Frameworks/CoreMedia.framework/CoreMedia", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			log.Printf("AI subtitle CoreMedia: %v", err)
			return
		}
		purego.RegisterLibFunc(&subtitleCM.pts, h, "CMSampleBufferGetPresentationTimeStamp")
	})
	if subtitleCM.pts == nil {
		return errors.New("系统 CoreMedia 音频组件不可用")
	}
	path, err := filepath.Abs(norm)
	if err != nil {
		return errSubtitleCodec
	}
	u := objc.ID(clsURL).Send(sel("fileURLWithPath:"), nsString(path))
	asset := objc.ID(clsAsset).Send(sel("URLAssetWithURL:options:"), u, objc.ID(0))
	if asset == 0 {
		return errSubtitleCodec
	}
	stopLoading := cancelNativeSubtitleCall(ctx, func() { asset.Send(sel("cancelLoading")) })
	defer stopLoading()
	tracks := asset.Send(sel("tracksWithMediaType:"), nsString("soun"))
	if err := ctx.Err(); err != nil {
		return err
	}
	if objc.Send[uint](tracks, sel("count")) == 0 {
		return errSubtitleCodec
	}
	track := tracks.Send(sel("objectAtIndex:"), 0)
	settings := nsDict(
		"AVFormatIDKey", nsInt(0x6c70636d),
		"AVLinearPCMBitDepthKey", nsInt(32),
		"AVLinearPCMIsFloatKey", nsBool(true),
		"AVLinearPCMIsBigEndianKey", nsBool(false),
		"AVLinearPCMIsNonInterleaved", nsBool(false),
		"AVSampleRateKey", nsInt(subtitleNativeRate),
		"AVNumberOfChannelsKey", nsInt(2),
	)
	var nativeErr objc.ID
	reader := objc.ID(clsReader).Send(sel("assetReaderWithAsset:error:"), asset, unsafe.Pointer(&nativeErr))
	if reader == 0 {
		VideoDiagf("subtitle AVAssetReader init failed (%d)", objc.Send[int](nativeErr, sel("code")))
		return errSubtitleCodec
	}
	output := objc.ID(clsOutput).Send(sel("assetReaderTrackOutputWithTrack:outputSettings:"), track, settings)
	if !objc.Send[bool](reader, sel("canAddOutput:"), output) {
		return errSubtitleCodec
	}
	reader.Send(sel("addOutput:"), output)
	if at > 0 {
		reader.Send(sel("setTimeRange:"), cmTimeRange{
			Start:    cmTime{Value: int64(at / (time.Second / 1000000)), Timescale: 1000000, Flags: 1},
			Duration: cmTime{Flags: 5},
		})
	}
	defer reader.Send(sel("cancelReading"))
	defer cancelNativeSubtitleCall(ctx, func() { reader.Send(sel("cancelReading")) })()
	if !objc.Send[bool](reader, sel("startReading")) {
		VideoDiagf("subtitle AVAssetReader start failed (%d)", objc.Send[int](reader.Send(sel("error")), sel("code")))
		return errSubtitleCodec
	}

	var downmix subtitleDownmix
	var stereo []float32
	for ctx.Err() == nil {
		sample := uintptr(output.Send(sel("copyNextSampleBuffer")))
		if sample == 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if objc.Send[int](reader, sel("status")) == 3 {
				return errSubtitleCodec
			}
			return nil
		}
		pts := subtitleCM.pts(sample).dur()
		block := cmSampleBufferGetDataBuffer(sample)
		if block == 0 {
			cfRelease(sample)
			continue
		}
		n := int(cmBlockBufferGetDataLength(block) / 4)
		if cap(stereo) < n {
			stereo = make([]float32, n)
		}
		stereo = stereo[:n]
		var rc int32
		if n > 0 {
			rc = cmBlockBufferCopyDataBytes(block, 0, uintptr(n*4), unsafe.Pointer(&stereo[0]))
		}
		cfRelease(sample)
		if rc != 0 {
			return errSubtitleCodec
		}
		if !downmix.emit(pts, stereo, emit) {
			return nil
		}
	}
	return ctx.Err()
}

// Keep Objective-C objects alive until cancellation has finished messaging them.
func cancelNativeSubtitleCall(ctx context.Context, cancel func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		defer autorelease()()
		cancel()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}
