//go:build darwin || windows || (linux && !android)

package media

func (l *Live) subtitleSource() subtitleLocation {
	if l == nil {
		return subtitleLocation{}
	}
	return l.subtitleInput
}
