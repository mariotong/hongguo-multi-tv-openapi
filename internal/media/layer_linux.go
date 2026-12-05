//go:build linux && !android

package media

import (
	"errors"

	"github.com/egoist/mygo/ui"
)

// Linux frames are painted directly by MyGo's OpenGL compositor.
type Layer struct{}

func (l *Live) NewLayer() (*Layer, error) {
	return nil, errors.New("media: native video layers are unavailable on Linux")
}
func (l *Layer) PlaceIn(window uintptr, picture, clip ui.Rect, cover bool, radius float32) error {
	return errors.New("media: native video layers are unavailable on Linux")
}
func (l *Layer) Ready() bool                   { return false }
func (l *Layer) Hidden() bool                  { return false }
func (l *Layer) VisibleIn(window uintptr) bool { return false }
func (l *Layer) Hide(window uintptr)           {}
func (l *Layer) Close()                        {}
