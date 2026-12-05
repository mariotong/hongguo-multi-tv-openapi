//go:build linux && !android

package media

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

func (l *Live) applyVolumeLocked() {
	l.appliedVol = l.leveler.EffectiveVolume(l.userVol, l.normEnabled)
	l.vp.SetVolume(l.appliedVol)
}
