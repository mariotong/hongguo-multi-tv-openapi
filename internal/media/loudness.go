package media

import (
	"math"
	"sync"
	"time"
)

// Loudness levelling (issue #21). Two levellers share one model:
//
//   - LoudnessProcessor runs on decoded float32 PCM inside a real-time audio
//     callback: K-weighted (ITU-R BS.1770-4) energy, a smoothed AGC gain and a
//     soft-knee limiter, with no heap allocation and no locks.
//   - ScalarLeveler drives a player whose only control is a [0, 1] volume. It
//     plays at LoudnessScalarHeadroomDB below full volume, so a quiet stream
//     has that much room to be raised.
const (
	LoudnessTargetLUFS       = -16.0
	LoudnessScalarHeadroomDB = 6.0
	LoudnessPCMMaxBoostDB    = 9.0
	LoudnessPCMMaxCutDB      = 18.0
	LoudnessLimiterCeiling   = 0.89125 // -1.0 dBFS: the limiter's knee
	LoudnessSilenceGateDBFS  = -50.0
)

const (
	loudnessMaxChannels = 8
	// loudnessLimiterMax is where the limiter's curve flattens out (-0.1 dBFS),
	// so even a blast far over full scale stays under 0.99.
	loudnessLimiterMax = 0.98855

	loudnessAttack  = 0.150 // seconds, while the gain falls
	loudnessRelease = 1.8   // seconds, while the gain rises
	// loudnessEnergyTau smooths block energy over about the BS.1770 momentary
	// window, so the gain follows the programme rather than each beat.
	loudnessEnergyTau = 0.400

	scalarMinGain     = 0.08
	scalarPeakAttack  = 0.120
	scalarPeakRelease = 2.0
	// scalarCrestDB is the peak-to-loudness ratio ObservePeak assumes for
	// typical programme: a -16 LUFS stream peaks near -4 dBFS.
	scalarCrestDB  = 12.0
	scalarPeakGate = 0.003 // about -50 dBFS
)

// LoudnessMeta is what is known of a stream's loudness before it plays: from
// the service's metadata or from measuring its first decoded audio.
type LoudnessMeta struct {
	Valid bool
	LUFS  float64 // integrated loudness, e.g. -14.0, -7.5
	Peak  float64 // linear sample or true peak in (0, 2]; 0 means unknown
}

// NewLoudnessMeta validates measured values: a loudness outside [-60, 0] LUFS
// is not trusted, and a peak that is not positive is unknown.
func NewLoudnessMeta(lufs, peak float64) LoudnessMeta {
	if math.IsNaN(lufs) || lufs < -60 || lufs > 0 {
		return LoudnessMeta{}
	}
	if math.IsNaN(peak) || peak <= 0 {
		peak = 0
	}
	return LoudnessMeta{Valid: true, LUFS: lufs, Peak: min(peak, 2.0)}
}

// MetadataGainLinear is the gain that brings meta to targetLUFS, held within
// [-maxCutDB, +maxBoostDB] and, when the peak is known, low enough that the
// peak stays under the limiter's knee.
func MetadataGainLinear(meta LoudnessMeta, targetLUFS, maxBoostDB, maxCutDB float64) float64 {
	if !meta.Valid {
		return 1
	}
	g := dbToLinear(clamp(targetLUFS-meta.LUFS, -maxCutDB, maxBoostDB))
	if meta.Peak > 0 && g*meta.Peak > LoudnessLimiterCeiling {
		g = LoudnessLimiterCeiling / meta.Peak
	}
	return g
}

// MeasureLUFSInterleaved measures the integrated loudness (BS.1770-4, with its
// absolute and relative gates) and the sample peak of interleaved PCM. ok is
// false for no audio, an unsupported layout, or audio below the silence gate.
func MeasureLUFSInterleaved(pcm []float32, sampleRate float64, channels int) (lufs float64, peak float64, ok bool) {
	if sampleRate <= 0 || channels < 1 || channels > loudnessMaxChannels {
		return 0, 0, false
	}
	frames := len(pcm) / channels
	if frames == 0 {
		return 0, 0, false
	}
	var f kWeightFilter
	f.init(sampleRate)

	// Energy per 100 ms step; a gating block is four steps (400 ms, 75% overlap).
	step := max(1, int(math.Round(sampleRate/10)))
	steps := make([]float64, 0, frames/step+1)
	var sum float64
	n := 0
	for i := range frames {
		for c := range channels {
			v := pcm[i*channels+c]
			peak = max(peak, math.Abs(float64(v)))
			y := f.process(c, float64(v))
			sum += y * y
		}
		if n++; n == step {
			steps = append(steps, sum)
			sum, n = 0, 0
		}
	}
	var blocks []float64 // mean square per block, summed over channels
	if len(steps) < 4 {
		// Shorter than one gating block: measure all of it as one.
		for _, s := range steps {
			sum += s
		}
		blocks = append(blocks, sum/float64(frames))
	} else {
		for i := 0; i+4 <= len(steps); i++ {
			blocks = append(blocks, (steps[i]+steps[i+1]+steps[i+2]+steps[i+3])/float64(4*step))
		}
	}
	gated := func(threshold float64) float64 {
		var s float64
		var k int
		for _, b := range blocks {
			if b > 0 && msToLUFS(b) > threshold {
				s += b
				k++
			}
		}
		if k == 0 {
			return math.Inf(-1)
		}
		return msToLUFS(s / float64(k))
	}
	lufs = gated(-70)
	if !math.IsInf(lufs, -1) {
		lufs = gated(lufs - 10)
	}
	if lufs < LoudnessSilenceGateDBFS {
		return 0, peak, false
	}
	return lufs, peak, true
}

// LoudnessProcessor levels float32 PCM in place toward LoudnessTargetLUFS. Its
// Process methods are safe to call from a real-time audio thread: they neither
// allocate nor block. One processor serves one stream, from one thread.
type LoudnessProcessor struct {
	sampleRate float64
	filter     kWeightFilter
	gainDB     float64
	energy     float64 // smoothed K-weighted mean square, summed over channels
	primed     bool    // energy holds a measurement
}

func NewLoudnessProcessor() *LoudnessProcessor {
	p := &LoudnessProcessor{}
	p.Reset(48000, 2, LoudnessMeta{})
	return p
}

// Reset readies p for a new stream, starting at the gain meta calls for.
func (p *LoudnessProcessor) Reset(sampleRate float64, channels int, meta LoudnessMeta) {
	if sampleRate <= 0 {
		sampleRate = 48000
	}
	p.sampleRate = sampleRate
	p.filter.init(sampleRate)
	p.gainDB = linearToDB(MetadataGainLinear(meta, LoudnessTargetLUFS, LoudnessPCMMaxBoostDB, LoudnessPCMMaxCutDB))
	p.energy, p.primed = 0, false
}

// CurrentGain is the linear gain applied at the end of the last block.
func (p *LoudnessProcessor) CurrentGain() float64 { return dbToLinear(p.gainDB) }

// ProcessNonInterleaved levels frames samples of each channel slice in place.
func (p *LoudnessProcessor) ProcessNonInterleaved(chans [][]float32, frames int) {
	for _, ch := range chans {
		frames = min(frames, len(ch))
	}
	if frames <= 0 || len(chans) == 0 {
		return
	}
	var ms float64
	for c, ch := range chans[:min(len(chans), loudnessMaxChannels)] {
		var sum float64
		for _, v := range ch[:frames] {
			y := p.filter.process(c, float64(v))
			sum += y * y
		}
		ms += sum / float64(frames)
	}
	from, to := p.advance(ms, frames)
	step := (to - from) / float64(frames)
	for _, ch := range chans {
		for i, v := range ch[:frames] {
			ch[i] = float32(softLimit(float64(v) * (from + step*float64(i+1))))
		}
	}
}

// ProcessInterleaved levels frames frames of interleaved PCM in place.
func (p *LoudnessProcessor) ProcessInterleaved(pcm []float32, frames, channels int) {
	if channels <= 0 {
		return
	}
	frames = min(frames, len(pcm)/channels)
	if frames <= 0 {
		return
	}
	measured := min(channels, loudnessMaxChannels)
	var sum float64
	for i := range frames {
		for c := range measured {
			y := p.filter.process(c, float64(pcm[i*channels+c]))
			sum += y * y
		}
	}
	from, to := p.advance(sum/float64(frames), frames)
	step := (to - from) / float64(frames)
	for i := range frames {
		g := from + step*float64(i+1)
		for c := range channels {
			k := i*channels + c
			pcm[k] = float32(softLimit(float64(pcm[k]) * g))
		}
	}
}

// advance takes one block's K-weighted mean square and moves the gain,
// returning the linear gain before and after the block.
func (p *LoudnessProcessor) advance(ms float64, frames int) (from, to float64) {
	from = dbToLinear(p.gainDB)
	if ms <= 0 || msToLUFS(ms) < LoudnessSilenceGateDBFS {
		return from, from // silence: hold, so the noise floor is never raised
	}
	dt := float64(frames) / p.sampleRate
	if p.primed {
		p.energy += (ms - p.energy) * (1 - math.Exp(-dt/loudnessEnergyTau))
	} else {
		p.energy, p.primed = ms, true
	}
	want := clamp(LoudnessTargetLUFS-msToLUFS(p.energy), -LoudnessPCMMaxCutDB, LoudnessPCMMaxBoostDB)
	p.gainDB = smoothDB(p.gainDB, want, dt, loudnessAttack, loudnessRelease)
	return from, dbToLinear(p.gainDB)
}

// softLimit passes samples up to LoudnessLimiterCeiling untouched and bends
// louder ones smoothly toward loudnessLimiterMax, which they never reach.
func softLimit(y float64) float64 {
	a := math.Abs(y)
	if a <= LoudnessLimiterCeiling {
		return y
	}
	const knee = loudnessLimiterMax - LoudnessLimiterCeiling
	return math.Copysign(LoudnessLimiterCeiling+knee*math.Tanh((a-LoudnessLimiterCeiling)/knee), y)
}

// ScalarLeveler levels a stream through a [0, 1] volume control. Its gain is
// the factor to multiply the user's volume by. It is safe for concurrent use.
type ScalarLeveler struct {
	mu     sync.Mutex
	gainDB float64
}

func NewScalarLeveler(meta LoudnessMeta) *ScalarLeveler {
	s := &ScalarLeveler{}
	s.Reset(meta)
	return s
}

// Reset starts a new stream at the gain meta calls for, or at the nominal
// headroom when meta is not valid.
func (s *ScalarLeveler) Reset(meta LoudnessMeta) {
	g := -LoudnessScalarHeadroomDB
	if meta.Valid {
		g = scalarGainDB(meta.LUFS)
	}
	s.mu.Lock()
	s.gainDB = g
	s.mu.Unlock()
}

// SetMeta adopts metadata that arrived after the stream started: a valid
// measurement of the whole stream outranks what has been observed so far.
func (s *ScalarLeveler) SetMeta(meta LoudnessMeta) {
	if meta.Valid {
		s.Reset(meta)
	}
}

// ObserveLUFS moves the gain toward what a stream measured at lufs over the
// last dt needs. Silence leaves it where it is.
func (s *ScalarLeveler) ObserveLUFS(lufs float64, dt time.Duration) float64 {
	if math.IsNaN(lufs) || lufs < LoudnessSilenceGateDBFS {
		return s.Gain()
	}
	return s.observe(scalarGainDB(lufs), dt, loudnessAttack, loudnessRelease)
}

// ObservePeak moves the gain from the stream's peak before any volume over the
// last dt, for players that can only meter peaks. Silence leaves it as is.
func (s *ScalarLeveler) ObservePeak(preGainPeak float64, dt time.Duration) float64 {
	if math.IsNaN(preGainPeak) || preGainPeak < scalarPeakGate {
		return s.Gain()
	}
	return s.observe(scalarGainDB(linearToDB(preGainPeak)-scalarCrestDB), dt, scalarPeakAttack, scalarPeakRelease)
}

func (s *ScalarLeveler) observe(want float64, dt time.Duration, attack, release float64) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gainDB = smoothDB(s.gainDB, want, dt.Seconds(), attack, release)
	return dbToLinear(s.gainDB)
}

func (s *ScalarLeveler) Gain() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return dbToLinear(s.gainDB)
}

// EffectiveVolume is the volume to hand the player for the user's volume.
func (s *ScalarLeveler) EffectiveVolume(userVol float64, enabled bool) float64 {
	if !enabled {
		return clamp(userVol, 0, 1)
	}
	return clamp(userVol*s.Gain(), 0, 1)
}

// scalarGainDB is the scalar gain, in dB, for a stream at lufs.
func scalarGainDB(lufs float64) float64 {
	return clamp(LoudnessTargetLUFS-lufs-LoudnessScalarHeadroomDB, linearToDB(scalarMinGain), 0)
}

// kWeightFilter is the BS.1770-4 K-weighting: a high shelf for the head's
// acoustic effect, then the RLB high-pass, with state for each channel.
type kWeightFilter struct {
	shelf, highpass biquad
	state           [loudnessMaxChannels][2]biquadState
}

type biquad struct{ b0, b1, b2, a1, a2 float64 }

type biquadState struct{ s1, s2 float64 } // transposed direct form II

// init designs both stages for sampleRate with the bilinear transform; at
// 48 kHz they match the coefficients in BS.1770-4 Tables 1 and 2.
func (f *kWeightFilter) init(sampleRate float64) {
	const (
		shelfF0   = 1681.974450955533
		shelfGain = 3.999843853973347 // dB
		shelfQ    = 0.7071752369554196
		hpF0      = 38.13547087602444
		hpQ       = 0.5003270373238773
	)
	k := math.Tan(math.Pi * shelfF0 / sampleRate)
	vh := math.Pow(10, shelfGain/20)
	vb := math.Pow(vh, 0.4996667741545416)
	a0 := 1 + k/shelfQ + k*k
	f.shelf = biquad{
		b0: (vh + vb*k/shelfQ + k*k) / a0,
		b1: 2 * (k*k - vh) / a0,
		b2: (vh - vb*k/shelfQ + k*k) / a0,
		a1: 2 * (k*k - 1) / a0,
		a2: (1 - k/shelfQ + k*k) / a0,
	}
	k = math.Tan(math.Pi * hpF0 / sampleRate)
	a0 = 1 + k/hpQ + k*k
	f.highpass = biquad{
		b0: 1, b1: -2, b2: 1,
		a1: 2 * (k*k - 1) / a0,
		a2: (1 - k/hpQ + k*k) / a0,
	}
	f.state = [loudnessMaxChannels][2]biquadState{}
}

func (f *kWeightFilter) process(ch int, x float64) float64 {
	st := &f.state[ch]
	return f.highpass.process(&st[1], f.shelf.process(&st[0], x))
}

func (q *biquad) process(s *biquadState, x float64) float64 {
	y := q.b0*x + s.s1
	s.s1 = q.b1*x - q.a1*y + s.s2
	s.s2 = q.b2*x - q.a2*y
	return y
}

// smoothDB moves cur toward want over dt seconds, with the attack time
// constant when the gain falls and the release one when it rises.
func smoothDB(cur, want, dt, attack, release float64) float64 {
	if dt <= 0 {
		return cur
	}
	tau := release
	if want < cur {
		tau = attack
	}
	return cur + (want-cur)*(1-math.Exp(-dt/tau))
}

func msToLUFS(ms float64) float64 { return -0.691 + 10*math.Log10(ms) }

func dbToLinear(db float64) float64 { return math.Pow(10, db/20) }

func linearToDB(g float64) float64 { return 20 * math.Log10(g) }

func clamp(v, lo, hi float64) float64 { return min(max(v, lo), hi) }
