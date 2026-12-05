//go:build windows

package media

import (
	"errors"
	"math"
	"os"
	"runtime"
	"time"
	"unsafe"
)

// Loudness levelling on Windows (issue #21): Media Foundation's engine plays
// its sound itself, so ScalarLeveler drives its volume. Without LoudnessMeta
// the leveler follows the peaks WASAPI meters on this process's audio session.

// SetLoudnessNorm turns loudness levelling on or off.
func (l *Live) SetLoudnessNorm(enabled bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.vp == nil {
		return
	}
	l.normEnabled = enabled
	l.applyVolumeLocked()
}

// SetLoudnessMeta adopts the stream's loudness learnt after it opened.
func (l *Live) SetLoudnessMeta(meta LoudnessMeta) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.vp == nil {
		return
	}
	l.meta = meta
	l.leveler.SetMeta(meta)
	l.applyVolumeLocked()
}

// applyVolumeLocked hands the engine the user's volume, levelled when
// levelling is on, and starts or stops the meter to match.
func (l *Live) applyVolumeLocked() {
	l.appliedVol = l.leveler.EffectiveVolume(l.userVol, l.normEnabled)
	l.lastEffVol.Store(math.Float64bits(l.appliedVol))
	l.vp.SetVolume(l.appliedVol)
	if l.split != nil && l.split.p != nil {
		v := l.appliedVol
		if l.muted {
			v = 0
		}
		l.split.p.SetVolume(v)
	}
	l.syncMeterLocked()
}

// levelLocked, from Sync on the thread that shows the player, hands the
// engine what the meter moved the leveler to, once it moved 0.1 dB or more.
func (l *Live) levelLocked() {
	v := l.leveler.EffectiveVolume(l.userVol, true)
	if v != l.appliedVol && (v == 0 || l.appliedVol == 0 || math.Abs(linearToDB(v/l.appliedVol)) >= 0.1) {
		l.applyVolumeLocked()
	}
}

// syncMeterLocked runs the meter only while it has something to learn: a
// levelled stream playing aloud whose loudness is not known.
func (l *Live) syncMeterLocked() {
	want := l.normEnabled && !l.paused && !l.muted && !l.closed && !l.meta.Valid
	switch {
	case want && l.meterStop == nil:
		l.meterStop = make(chan struct{})
		go l.runMeter(l.meterStop)
	case !want && l.meterStop != nil:
		close(l.meterStop)
		l.meterStop = nil
	}
}

const (
	meterEvery      = 50 * time.Millisecond
	meterRetryFirst = 250 * time.Millisecond
	meterRetryMax   = 5 * time.Second
)

// runMeter feeds the leveler the source's peak 20 times a second until stop
// closes. Media Foundation makes the session only once sound starts, so the
// meter looks for it again, backing off, until it finds it; any COM failure
// leaves the volume as it is.
func (l *Live) runMeter(stop <-chan struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitializeEx.Call(0, 0); hr == 0 || hr == 1 { // COINIT_MULTITHREADED: S_OK or S_FALSE
		defer procCoUninitialize.Call()
	}
	var meters []uintptr
	defer func() { releaseAll(meters) }()
	tick := time.NewTicker(meterEvery)
	defer tick.Stop()
	last := time.Now()
	var retryAt time.Time
	backoff := meterRetryFirst
	for {
		select {
		case <-stop:
			return
		case now := <-tick.C:
			dt := now.Sub(last)
			last = now
			if meters == nil {
				if now.Before(retryAt) {
					continue
				}
				m, err := sessionMeters(uint32(os.Getpid()))
				if err != nil {
					retryAt, backoff = now.Add(backoff), min(2*backoff, meterRetryMax)
					continue
				}
				meters, backoff = m, meterRetryFirst
				continue
			}
			peak, err := sessionPeak(meters)
			if err != nil {
				releaseAll(meters)
				meters = nil
				continue
			}
			l.leveler.ObservePeak(recoverSourcePeak(peak, math.Float64frombits(l.lastEffVol.Load())), dt)
		}
	}
}

// recoverSourcePeak is the stream's peak before the volume, from the peak
// the session meters after it. It returns 0, which the leveler takes for
// silence, when the volume is too low to tell.
func recoverSourcePeak(observedPeak, appliedVol float64) float64 {
	if math.IsNaN(observedPeak) || observedPeak <= 0 || math.IsNaN(appliedVol) || appliedVol < 0.01 {
		return 0
	}
	return min(observedPeak/appliedVol, 2)
}

// Verified against the Windows SDK's mmdeviceapi.h, audiopolicy.h and
// endpointvolume.h.
var (
	procCoCreateInstance = dllOle32.NewProc("CoCreateInstance")

	clsidMMDeviceEnumerator   = mfGUID{0xbcde0395, 0xe52f, 0x467c, [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e}}
	iidIMMDeviceEnumerator    = mfGUID{0xa95664d2, 0x9614, 0x4f35, [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6}}
	iidIAudioSessionManager2  = mfGUID{0x77aa99a0, 0x1bd6, 0x484f, [8]byte{0x8b, 0xc7, 0x2c, 0x65, 0x4c, 0x9a, 0x9b, 0x6f}}
	iidIAudioSessionControl2  = mfGUID{0xbfb7ff88, 0x7239, 0x4fc9, [8]byte{0x8f, 0xa2, 0x07, 0xc9, 0x50, 0xbe, 0x9c, 0x6d}}
	iidIAudioMeterInformation = mfGUID{0xc02216f6, 0x8c67, 0x4b5b, [8]byte{0x9d, 0x00, 0xd0, 0x08, 0xe7, 0x3e, 0x00, 0x64}}
)

const (
	clsctxAll = 0x17 // CLSCTX_INPROC_SERVER | INPROC_HANDLER | LOCAL_SERVER | REMOTE_SERVER
	eRender   = 0
	eConsole  = 0

	vtQueryInterface = 0
	// IMMDeviceEnumerator
	vtGetDefaultAudioEndpoint = 4
	// IMMDevice
	vtActivate = 3
	// IAudioSessionManager2 (IAudioSessionManager: 3, 4)
	vtGetSessionEnumerator = 5
	// IAudioSessionEnumerator
	vtSessionGetCount = 3
	vtGetSession      = 4
	// IAudioSessionControl2 (IAudioSessionControl: 3..11)
	vtGetProcessID = 14
	// IAudioMeterInformation
	vtGetPeakValue = 3
)

var errNoAudioSession = errors.New("media: no audio session of this process yet")

// sessionMeters returns the peak meters of pid's sessions on the default
// render device.
func sessionMeters(pid uint32) ([]uintptr, error) {
	var enum, dev, mgr, sessions uintptr
	defer mfRelease(&sessions)
	defer mfRelease(&mgr)
	defer mfRelease(&dev)
	defer mfRelease(&enum)
	if hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum))); mfFailed(hr) {
		return nil, errors.New("media: no MMDeviceEnumerator")
	}
	if hr := mfCall(enum, vtGetDefaultAudioEndpoint, eRender, eConsole, uintptr(unsafe.Pointer(&dev))); mfFailed(hr) {
		return nil, errors.New("media: no default audio endpoint")
	}
	if hr := mfCall(dev, vtActivate, uintptr(unsafe.Pointer(&iidIAudioSessionManager2)), clsctxAll, 0, uintptr(unsafe.Pointer(&mgr))); mfFailed(hr) {
		return nil, errors.New("media: no audio session manager")
	}
	if hr := mfCall(mgr, vtGetSessionEnumerator, uintptr(unsafe.Pointer(&sessions))); mfFailed(hr) {
		return nil, errors.New("media: no audio session enumerator")
	}
	var n int32
	if hr := mfCall(sessions, vtSessionGetCount, uintptr(unsafe.Pointer(&n))); mfFailed(hr) {
		return nil, errors.New("media: cannot count audio sessions")
	}
	var meters []uintptr
	for i := range n {
		var ctl, ctl2, meter uintptr
		var owner uint32
		if hr := mfCall(sessions, vtGetSession, uintptr(i), uintptr(unsafe.Pointer(&ctl))); mfFailed(hr) {
			continue
		}
		if hr := mfCall(ctl, vtQueryInterface, uintptr(unsafe.Pointer(&iidIAudioSessionControl2)), uintptr(unsafe.Pointer(&ctl2))); !mfFailed(hr) &&
			!mfFailed(mfCall(ctl2, vtGetProcessID, uintptr(unsafe.Pointer(&owner)))) && owner == pid &&
			!mfFailed(mfCall(ctl, vtQueryInterface, uintptr(unsafe.Pointer(&iidIAudioMeterInformation)), uintptr(unsafe.Pointer(&meter)))) {
			meters = append(meters, meter)
		}
		mfRelease(&ctl2)
		mfRelease(&ctl)
	}
	if len(meters) == 0 {
		return nil, errNoAudioSession
	}
	return meters, nil
}

// sessionPeak is the highest of the peaks meters report for their last
// device period.
func sessionPeak(meters []uintptr) (float64, error) {
	var peak float32
	for _, m := range meters {
		var p float32
		if hr := mfCall(m, vtGetPeakValue, uintptr(unsafe.Pointer(&p))); mfFailed(hr) {
			return 0, errors.New("media: audio meter failed")
		}
		peak = max(peak, p)
	}
	return float64(peak), nil
}

func releaseAll(objs []uintptr) {
	for i := range objs {
		mfRelease(&objs[i])
	}
}
