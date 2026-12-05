//go:build windows

package media

import (
	"math"
	"testing"
)

// The session meters after the engine's volume, so the leveler must see the
// source's peak, not the turned-down one: a stream peaking at full scale
// behind the leveler's own cut is still loud, and stays cut.
func TestRecoverSourcePeakKeepsLevelStable(t *testing.T) {
	t.Parallel()
	s := NewScalarLeveler(LoudnessMeta{})
	vol := 1.0
	for range 200 { // 10 s at the meter's 20 Hz
		vol = s.EffectiveVolume(1, true)
		s.ObservePeak(recoverSourcePeak(1.0*vol, vol), meterEvery)
	}
	want := dbToLinear(scalarGainDB(-scalarCrestDB))
	if math.Abs(linearToDB(vol/want)) > 0.5 {
		t.Errorf("settled at %.1f dB, want %.1f dB", linearToDB(vol), linearToDB(want))
	}
	for _, c := range []struct{ observed, vol, want float64 }{
		{0.25, 0.5, 0.5},
		{0.9, 0.3, 2},        // held at the leveler's ceiling
		{0.001, 0.005, 0},    // the volume too low to tell
		{math.NaN(), 0.5, 0}, // a meter's garbage
	} {
		if got := recoverSourcePeak(c.observed, c.vol); got != c.want {
			t.Errorf("recoverSourcePeak(%g, %g) = %g, want %g", c.observed, c.vol, got, c.want)
		}
	}
}
