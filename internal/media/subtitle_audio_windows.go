package media

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"time"
	"unsafe"
)

func decodeSubtitlePCM(ctx context.Context, source string, at time.Duration, emit func(time.Duration, []int16) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureMF(); err != nil {
		return errors.New("系统 Media Foundation 不可用，请检查 Windows 媒体功能是否已安装")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := procCoInitializeEx.Call(0, 0)
	if hr == 0 || hr == 1 {
		defer procCoUninitialize.Call()
	} else if uint32(hr) != 0x80010106 { // RPC_E_CHANGED_MODE: COM is already initialized
		return errors.New("无法初始化 Windows 音频解码，重启播放器后可重试")
	}
	reader, err := createSourceReaderOnThread(source, false)
	if err != nil {
		return errSubtitleCodec
	}
	defer mfRelease(&reader)
	if err := configureAudioReader(reader); err != nil {
		return errSubtitleCodec
	}
	if at > 0 {
		pv := propVariant{vt: vtI8, val: at.Nanoseconds() / 100}
		hr := mfCall(reader, vtSRSetCurrentPosition, uintptr(unsafe.Pointer(&guidNull)), uintptr(unsafe.Pointer(&pv)))
		if mfFailed(hr) {
			return errSubtitleCodec
		}
	}
	var downmix subtitleDownmix
	var stereo []float32
	for ctx.Err() == nil {
		var flags uint32
		var ts int64
		var sample uintptr
		hr := mfCall(reader, vtSRReadSample, mfFirstAudioStream, 0,
			0, uintptr(unsafe.Pointer(&flags)), uintptr(unsafe.Pointer(&ts)), uintptr(unsafe.Pointer(&sample)))
		if mfFailed(hr) || flags&(mfStreamFlagError|mfStreamFlagCurrentTypeChanged) != 0 {
			mfRelease(&sample)
			return errSubtitleCodec
		}
		if sample != 0 {
			var buffer uintptr
			hr = mfCall(sample, vtSampleConvertToContiguousBuf, uintptr(unsafe.Pointer(&buffer)))
			mfRelease(&sample)
			if mfFailed(hr) || buffer == 0 {
				return errSubtitleCodec
			}
			var ptr uintptr
			var size uint32
			hr = mfCall(buffer, vtBufLock, uintptr(unsafe.Pointer(&ptr)), 0, uintptr(unsafe.Pointer(&size)))
			if mfFailed(hr) {
				mfRelease(&buffer)
				return errSubtitleCodec
			}
			if size > 0 && ptr == 0 {
				mfCall(buffer, vtBufUnlock)
				mfRelease(&buffer)
				return errSubtitleCodec
			}
			raw := unsafe.Slice((*byte)(mfCPtr(ptr)), int(size))
			n := (len(raw) / 4) &^ 1
			if cap(stereo) < n {
				stereo = make([]float32, n)
			}
			stereo = stereo[:n]
			for i := range stereo {
				stereo[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
			}
			mfCall(buffer, vtBufUnlock)
			mfRelease(&buffer)
			if !downmix.emit(time.Duration(ts)*100, stereo, emit) {
				return nil
			}
		}
		if flags&mfStreamFlagEOS != 0 {
			return nil
		}
	}
	return ctx.Err()
}
