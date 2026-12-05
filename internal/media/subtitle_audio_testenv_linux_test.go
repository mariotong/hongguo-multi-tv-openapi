//go:build linux && !android

package media

import "testing"

func requireSubtitleDecoder(t *testing.T) {
	t.Helper()
	if err := loadSubtitleGST(); err != nil {
		t.Skip(err)
	}
	if decoder := subtitleGST.makeElement("avdec_aac", 0); decoder == 0 {
		t.Skip("GStreamer gst-libav AAC decoder is unavailable")
	} else {
		subtitleGST.refSink(decoder)
		subtitleGST.unref(decoder)
	}
}
