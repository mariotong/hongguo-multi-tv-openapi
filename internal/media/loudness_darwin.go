package media

import (
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Loudness levelling on macOS (issue #21) has two engines, as AVPlayer allows:
//
//   - A progressive MP4 gets an MTAudioProcessingTap on its audio track, which
//     hands LoudnessProcessor the decoded PCM: the player's volume stays the
//     user's.
//   - AVPlayer never runs a tap on HLS, so there ScalarLeveler drives the
//     player's volume, from LoudnessMeta or, without it, from the loudness of
//     segments the loopback proxy serves, decoded with AudioToolbox.
//   - Dolby (E-)AC-3 and surround audio get no tap either: ScalarLeveler
//     levels them on the player's volume, as on HLS (see spatialAudio).

var (
	loudnessOnce sync.Once
	loudnessErr  error

	mtTapCreate         func(alloc uintptr, callbacks unsafe.Pointer, flags uint32, tapOut *uintptr) int32
	mtTapGetSourceAudio func(tap, frames, bufferList, flagsOut, timeRangeOut, framesOut uintptr) int32
	mtTapGetStorage     func(tap uintptr) uintptr

	acNew        func(in, out *audioStreamBasicDescription, conv *uintptr) int32
	acDispose    func(conv uintptr) int32
	acSetProp    func(conv uintptr, id, size uint32, data unsafe.Pointer) int32
	acFillBuffer func(conv, proc, userData uintptr, packets *uint32, out *audioBufferList1, descs uintptr) int32

	cmFormatSubType func(desc uintptr) uint32
	cmAudioASBD     func(desc uintptr) uintptr // *audioStreamBasicDescription

	tapCallbacks   [52]byte // MTAudioProcessingTapCallbacks, packed to 4 bytes but for clientInfo
	acInputProcPtr uintptr
)

const (
	fourccLPCM = 0x6c70636d // 'lpcm'
	fourccAAC  = 0x61616320 // 'aac '

	audioFlagIsFloat        = 1 << 0
	audioFlagIsPacked       = 1 << 3
	audioFlagNonInterleaved = 1 << 5

	tapCreationPreEffects = 1 << 0
	acMagicCookieProperty = 0x646d6763 // 'dmgc'
	acNoMoreInput         = 0x7a65726f // 'zero', our own status for the input's end
)

type audioStreamBasicDescription struct {
	SampleRate       float64
	FormatID         uint32
	FormatFlags      uint32
	BytesPerPacket   uint32
	FramesPerPacket  uint32
	BytesPerFrame    uint32
	ChannelsPerFrame uint32
	BitsPerChannel   uint32
	Reserved         uint32
}

// audioBufferList1 is an AudioBufferList with its one buffer.
type audioBufferList1 struct {
	NumberBuffers  uint32
	_              uint32
	NumberChannels uint32
	DataByteSize   uint32
	Data           unsafe.Pointer
}

type audioStreamPacketDescription struct {
	StartOffset            int64
	VariableFramesInPacket uint32
	DataByteSize           uint32
}

func loudnessInit() {
	mt, err := purego.Dlopen("/System/Library/Frameworks/MediaToolbox.framework/MediaToolbox", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		loudnessErr = err
		return
	}
	at, err := purego.Dlopen("/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		loudnessErr = err
		return
	}
	cm, err := purego.Dlopen("/System/Library/Frameworks/CoreMedia.framework/CoreMedia", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		loudnessErr = err
		return
	}
	purego.RegisterLibFunc(&cmFormatSubType, cm, "CMFormatDescriptionGetMediaSubType")
	purego.RegisterLibFunc(&cmAudioASBD, cm, "CMAudioFormatDescriptionGetStreamBasicDescription")
	purego.RegisterLibFunc(&mtTapCreate, mt, "MTAudioProcessingTapCreate")
	purego.RegisterLibFunc(&mtTapGetSourceAudio, mt, "MTAudioProcessingTapGetSourceAudio")
	purego.RegisterLibFunc(&mtTapGetStorage, mt, "MTAudioProcessingTapGetStorage")
	purego.RegisterLibFunc(&acNew, at, "AudioConverterNew")
	purego.RegisterLibFunc(&acDispose, at, "AudioConverterDispose")
	purego.RegisterLibFunc(&acSetProp, at, "AudioConverterSetProperty")
	purego.RegisterLibFunc(&acFillBuffer, at, "AudioConverterFillComplexBuffer")

	// version 0 at 0; clientInfo, init, finalize, prepare, unprepare and
	// process at 4, 12, ... 44: the header packs the struct to 4 bytes.
	for i, fn := range []uintptr{
		purego.NewCallback(tapInit), purego.NewCallback(tapFinalize), purego.NewCallback(tapPrepare),
		purego.NewCallback(tapUnprepare), purego.NewCallback(tapProcess),
	} {
		binary.LittleEndian.PutUint64(tapCallbacks[12+8*i:], uint64(fn))
	}
	acInputProcPtr = purego.NewCallback(aacInputProc)
}

// ptrAt turns an address C gave into a pointer to T.
func ptrAt[T any](addr uintptr) *T { return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))) }

// tapState is one tap's levelling, which the tap's callbacks find through
// the id in its storage: C never holds a Go pointer.
type tapState struct {
	id      uint64
	proc    *LoudnessProcessor
	enabled atomic.Bool // levelling, rather than passing the audio through
	active  atomic.Bool // the tap has had audio: it, not the volume, levels
	meta    atomic.Pointer[LoudnessMeta]

	// Set by prepare, read by process; prepared orders them.
	prepared    atomic.Bool
	format      bool // float32 PCM with at most loudnessMaxChannels channels
	channels    int
	interleaved bool
	chans       [loudnessMaxChannels][]float32

	callbacks atomic.Int64
	durations [256]atomic.Int64 // nanoseconds of the last process calls
}

// The taps alive, copied on write so process looks one up without a lock or
// an allocation.
var (
	tapMu    sync.Mutex
	tapTable atomic.Pointer[map[uint64]*tapState]
	tapLast  atomic.Uint64
)

func tapPut(id uint64, st *tapState) {
	tapMu.Lock()
	defer tapMu.Unlock()
	m := map[uint64]*tapState{}
	if old := tapTable.Load(); old != nil {
		for k, v := range *old {
			m[k] = v
		}
	}
	if st == nil {
		delete(m, id)
	} else {
		m[id] = st
	}
	tapTable.Store(&m)
}

func tapFind(tap uintptr) *tapState {
	if m := tapTable.Load(); m != nil {
		return (*m)[uint64(mtTapGetStorage(tap))]
	}
	return nil
}

func tapsAlive() int {
	if m := tapTable.Load(); m != nil {
		return len(*m)
	}
	return 0
}

// newLoudnessTap makes a tap levelling with meta's start, which the caller
// hands to an AVMutableAudioMixInputParameters and then CFReleases.
func newLoudnessTap(meta LoudnessMeta, enabled bool) (*tapState, uintptr, error) {
	loudnessOnce.Do(loudnessInit)
	if loudnessErr != nil {
		return nil, 0, loudnessErr
	}
	st := &tapState{id: tapLast.Add(1), proc: NewLoudnessProcessor()}
	st.enabled.Store(enabled)
	st.meta.Store(&meta)
	tapPut(st.id, st)
	cb := tapCallbacks
	binary.LittleEndian.PutUint64(cb[4:], st.id) // clientInfo
	var tap uintptr
	if status := mtTapCreate(0, unsafe.Pointer(&cb[0]), tapCreationPreEffects, &tap); status != 0 || tap == 0 {
		tapPut(st.id, nil)
		return nil, 0, errors.New("media: MTAudioProcessingTapCreate failed")
	}
	return st, tap, nil
}

func tapInit(tap, clientInfo, storageOut uintptr) {
	*ptrAt[uintptr](storageOut) = clientInfo
}

func tapFinalize(tap uintptr) {
	if st := tapFind(tap); st != nil {
		tapPut(st.id, nil)
	}
}

func tapPrepare(tap, maxFrames, format uintptr) {
	st := tapFind(tap)
	if st == nil {
		return
	}
	f := ptrAt[audioStreamBasicDescription](format)
	st.channels = int(f.ChannelsPerFrame)
	st.interleaved = f.FormatFlags&audioFlagNonInterleaved == 0
	st.format = f.FormatID == fourccLPCM && f.FormatFlags&audioFlagIsFloat != 0 && f.BitsPerChannel == 32 &&
		st.channels >= 1 && st.channels <= loudnessMaxChannels
	st.proc.Reset(f.SampleRate, st.channels, *st.meta.Load())
	st.prepared.Store(true)
}

func tapUnprepare(tap uintptr) {
	if st := tapFind(tap); st != nil {
		st.prepared.Store(false)
	}
}

// tapProcess runs on the audio thread: it neither allocates nor waits.
func tapProcess(tap, frames, flags, bufferList, framesOut, flagsOut uintptr) {
	start := time.Now()
	if mtTapGetSourceAudio(tap, frames, bufferList, flagsOut, 0, framesOut) != 0 {
		return
	}
	st := tapFind(tap)
	if st == nil {
		return
	}
	n := int(*ptrAt[int64](framesOut))
	if n > 0 {
		st.active.Store(true)
	}
	if n > 0 && st.enabled.Load() && st.prepared.Load() && st.format {
		buffers := int(*ptrAt[uint32](bufferList))
		for i := range min(buffers, loudnessMaxChannels) {
			b := ptrAt[struct {
				channels, size uint32
				data           unsafe.Pointer
			}](bufferList + 8 + uintptr(i)*16)
			st.chans[i] = unsafe.Slice((*float32)(b.data), b.size/4)
		}
		if st.interleaved && buffers >= 1 {
			st.proc.ProcessInterleaved(st.chans[0], n, st.channels)
		} else if !st.interleaved && buffers == st.channels {
			st.proc.ProcessNonInterleaved(st.chans[:buffers], n)
		}
	}
	c := st.callbacks.Add(1)
	st.durations[c%int64(len(st.durations))].Store(int64(time.Since(start)))
}

// attachLoudnessTap puts a levelling tap on item's audio track once the item
// is ready, without waiting for it. It returns nil when it is not ready yet;
// done is true when it never will be: the item has no audio track or the tap
// would not attach.
func attachLoudnessTap(item objc.ID, meta LoudnessMeta, enabled bool) (st *tapState, done bool) {
	if objc.Send[int](item, sel("status")) != 1 {
		return nil, false
	}
	var track objc.ID
	tracks := item.Send(sel("tracks"))
	for i := range objc.Send[int](tracks, sel("count")) {
		at := tracks.Send(sel("objectAtIndex:"), i).Send(sel("assetTrack"))
		if at != 0 && objc.Send[bool](at.Send(sel("mediaType")), sel("isEqualToString:"), nsString("soun")) {
			track = at
			break
		}
	}
	if track == 0 || spatialAudio(track) {
		return nil, true
	}
	st, tap, err := newLoudnessTap(meta, enabled)
	if err != nil {
		return nil, true
	}
	params := objc.ID(objc.GetClass("AVMutableAudioMixInputParameters")).Send(sel("audioMixInputParametersWithTrack:"), track)
	params.Send(sel("setAudioTapProcessor:"), tap)
	mix := objc.ID(objc.GetClass("AVMutableAudioMix")).Send(sel("audioMix"))
	mix.Send(sel("setInputParameters:"), objc.ID(objc.GetClass("NSArray")).Send(sel("arrayWithObject:"), params))
	item.Send(sel("setAudioMix:"), mix)
	cfRelease(tap)
	return st, true
}

// spatialAudio reports an audio track a tap must leave alone. A tap makes
// AVPlayer decode the track to PCM ahead of it, which flattens Dolby Atmos'
// objects in E-AC-3 and keeps a surround mix from being rendered spatially.
func spatialAudio(track objc.ID) bool {
	subtype, channels := trackAudioFormat(track)
	switch subtype {
	case "ac-3", "ec-3", "ec+3", "ac-4":
		return true
	}
	return channels > 2
}

// trackAudioFormat returns the codec FourCC and channel count of an audio
// track's first format description, or "" and 0.
func trackAudioFormat(track objc.ID) (string, uint32) {
	loudnessOnce.Do(loudnessInit)
	if loudnessErr != nil {
		return "", 0
	}
	descs := track.Send(sel("formatDescriptions"))
	if descs == 0 || objc.Send[int](descs, sel("count")) == 0 {
		return "", 0
	}
	desc := uintptr(descs.Send(sel("objectAtIndex:"), 0))
	var fourcc [4]byte
	binary.BigEndian.PutUint32(fourcc[:], cmFormatSubType(desc))
	var channels uint32
	if asbd := cmAudioASBD(desc); asbd != 0 {
		channels = ptrAt[audioStreamBasicDescription](asbd).ChannelsPerFrame
	}
	return string(fourcc[:]), channels
}

// segmentProbe passes the segments the proxy samples to the Live playing
// them, holding the last one until the Live exists.
type segmentProbe struct {
	mu   sync.Mutex
	live *Live
	data []byte
	kind string
}

func (p *segmentProbe) feed(data []byte, kind string) {
	p.mu.Lock()
	l := p.live
	if l == nil {
		p.data, p.kind = data, kind
	}
	p.mu.Unlock()
	if l != nil {
		l.observeSegmentAudio(data, kind)
	}
}

func (p *segmentProbe) attach(l *Live) {
	p.mu.Lock()
	p.live = l
	data, kind := p.data, p.kind
	p.data = nil
	p.mu.Unlock()
	if data != nil {
		go l.observeSegmentAudio(data, kind)
	}
}

// segmentProbeFrames is how much audio a sampled segment gives the
// measurement: about 0.85 s at 48 kHz.
const segmentProbeFrames = 40

// segmentLoudness measures the AAC audio at the start of an HLS segment.
func segmentLoudness(data []byte, kind string) (float64, bool) {
	var cfg aacConfigInfo
	var frames [][]byte
	switch kind {
	case "ts":
		cfg, frames = tsADTSFrames(data, segmentProbeFrames)
	case "adts":
		cfg, frames = adtsFrames(data, segmentProbeFrames)
	}
	if len(frames) == 0 || cfg.sampleRate == 0 {
		return 0, false
	}
	pcm, err := decodeAAC(cfg, frames)
	if err != nil {
		return 0, false
	}
	lufs, _, ok := MeasureLUFSInterleaved(pcm, float64(cfg.sampleRate), int(cfg.channels))
	return lufs, ok
}

// tsADTSFrames collects up to limit raw AAC frames from the AAC stream of an
// MPEG-TS buffer.
func tsADTSFrames(data []byte, limit int) (aacConfigInfo, [][]byte) {
	var cfg aacConfigInfo
	var frames [][]byte
	start := findTSSync(data)
	if start < 0 {
		return cfg, nil
	}
	var pmtPID, audioPID uint16
	var pes []byte
	flush := func() {
		if _, _, payload, ok := parsePES(pes); ok {
			var c aacConfigInfo
			c, frames = appendADTS(frames, payload, limit)
			if cfg.sampleRate == 0 {
				cfg = c
			}
		}
		pes = nil // frames point into it
	}
	for off := start; off+tsPacketSize <= len(data) && len(frames) < limit; off += tsPacketSize {
		pkt := data[off : off+tsPacketSize]
		if pkt[0] != 0x47 {
			break
		}
		pusi := pkt[1]&0x40 != 0
		pid := uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
		afc := pkt[3] >> 4 & 3
		if afc&1 == 0 {
			continue
		}
		payload := pkt[4:]
		if afc == 3 {
			if 5+int(pkt[4]) >= tsPacketSize {
				continue
			}
			payload = pkt[5+int(pkt[4]):]
		}
		switch {
		case pid == tsPIDPAT:
			if p := parsePAT(payload, pusi); p != 0 {
				pmtPID = p
			}
		case pid == pmtPID && audioPID == 0:
			_, audioPID, _, _ = parsePMT(payload, pusi)
		case audioPID != 0 && pid == audioPID:
			if pusi {
				flush()
			}
			if pusi || len(pes) > 0 {
				pes = append(pes, payload...)
			}
		}
	}
	if len(frames) < limit {
		flush()
	}
	return cfg, frames
}

// adtsFrames collects up to limit raw AAC frames from an ADTS stream.
func adtsFrames(data []byte, limit int) (aacConfigInfo, [][]byte) {
	return appendADTS(nil, data, limit)
}

// appendADTS appends the raw AAC frames of the ADTS stream in b to frames,
// up to limit, returning the first frame's configuration.
func appendADTS(frames [][]byte, b []byte, limit int) (aacConfigInfo, [][]byte) {
	var first aacConfigInfo
	for off := 0; off+7 <= len(b) && len(frames) < limit; {
		if b[off] != 0xff || b[off+1]&0xf0 != 0xf0 {
			off++
			continue
		}
		cfg, hdr, n, ok := parseADTSHeader(b[off:])
		if !ok || off+n > len(b) {
			break
		}
		if first.sampleRate == 0 {
			first = cfg
		}
		if cfg.sampleRate == first.sampleRate && cfg.channels == first.channels && n > hdr {
			frames = append(frames, b[off+hdr:off+n])
		}
		off += n
	}
	return first, frames
}

// aacFeed is what the converter's input procedure reads from, found by id.
type aacFeed struct {
	frames   [][]byte
	next     int
	channels uint32
	desc     audioStreamPacketDescription
}

var (
	aacFeeds    sync.Map // uint64 -> *aacFeed
	aacFeedLast atomic.Uint64
)

// decodeAAC decodes raw AAC frames to interleaved float32 PCM in memory.
func decodeAAC(cfg aacConfigInfo, frames [][]byte) ([]float32, error) {
	loudnessOnce.Do(loudnessInit)
	if loudnessErr != nil {
		return nil, loudnessErr
	}
	ch := uint32(cfg.channels)
	in := audioStreamBasicDescription{
		SampleRate: float64(cfg.sampleRate), FormatID: fourccAAC,
		FramesPerPacket: aacFrameSamples, ChannelsPerFrame: ch,
	}
	out := audioStreamBasicDescription{
		SampleRate: float64(cfg.sampleRate), FormatID: fourccLPCM,
		FormatFlags:    audioFlagIsFloat | audioFlagIsPacked,
		BytesPerPacket: 4 * ch, FramesPerPacket: 1, BytesPerFrame: 4 * ch,
		ChannelsPerFrame: ch, BitsPerChannel: 32,
	}
	var conv uintptr
	if status := acNew(&in, &out, &conv); status != 0 || conv == 0 {
		return nil, errors.New("media: AudioConverterNew failed")
	}
	defer acDispose(conv)
	cookie := buildESDS(cfg.asc)[12:] // the ES descriptor, without its box header
	acSetProp(conv, acMagicCookieProperty, uint32(len(cookie)), unsafe.Pointer(&cookie[0]))

	id := aacFeedLast.Add(1)
	feed := &aacFeed{frames: frames, channels: ch}
	aacFeeds.Store(id, feed)
	defer aacFeeds.Delete(id)

	pcm := make([]float32, 0, len(frames)*aacFrameSamples*int(ch))
	chunk := make([]float32, 4*aacFrameSamples*int(ch))
	for {
		packets := uint32(len(chunk)) / ch
		abl := audioBufferList1{NumberBuffers: 1, NumberChannels: ch, DataByteSize: uint32(len(chunk)) * 4, Data: unsafe.Pointer(&chunk[0])}
		status := acFillBuffer(conv, acInputProcPtr, uintptr(id), &packets, &abl, 0)
		pcm = append(pcm, chunk[:packets*ch]...)
		if status != 0 || packets == 0 {
			if status != 0 && status != acNoMoreInput && len(pcm) == 0 {
				return nil, errors.New("media: AAC decode failed")
			}
			return pcm, nil
		}
	}
}

// aacInputProc hands the converter one AAC frame at a time.
func aacInputProc(conv, packets, bufferList, descOut, userData uintptr) int32 {
	v, ok := aacFeeds.Load(uint64(userData))
	if !ok {
		*ptrAt[uint32](packets) = 0
		return acNoMoreInput
	}
	f := v.(*aacFeed)
	if f.next >= len(f.frames) {
		*ptrAt[uint32](packets) = 0
		return acNoMoreInput
	}
	frame := f.frames[f.next]
	f.next++
	abl := ptrAt[audioBufferList1](bufferList)
	abl.NumberBuffers = 1
	abl.NumberChannels = f.channels
	abl.DataByteSize = uint32(len(frame))
	abl.Data = unsafe.Pointer(&frame[0])
	*ptrAt[uint32](packets) = 1
	if descOut != 0 {
		f.desc = audioStreamPacketDescription{DataByteSize: uint32(len(frame))}
		*ptrAt[uintptr](descOut) = uintptr(unsafe.Pointer(&f.desc))
	}
	return 0
}
