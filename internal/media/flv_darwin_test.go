package media

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// AVPlayer plays FLV through the proxy: a live room as short fMP4
// fragments, an HEVC file as fMP4.
func TestFLVPlaysInAVPlayer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	for _, tc := range []struct {
		name, fixture string
		live          bool
	}{
		{"live H.264", "avc_aac.flv", true},
		{"live HEVC", "hevc_aac.flv", true},
		{"HEVC file", "hevc_aac.flv", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := readFLVFixture(t, tc.fixture)
			serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "v.flv", time.Time{}, bytes.NewReader(file))
			})
			if tc.live {
				serve = cdnFLV(file, flvConn{0, 8000, 2000})
			}
			srv := httptest.NewServer(serve)
			defer srv.Close()
			open := OpenVideoWithOptions
			if tc.live {
				open = OpenLiveWithOptions
			}
			l, err := open(t.Context(), srv.URL+"/room.flv", StreamOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			for range 10 {
				f, err := l.Next()
				if err != nil {
					t.Fatal(err)
				}
				if f.Image.Bounds().Dx() != 128 {
					t.Fatalf("picture %v", f.Image.Bounds())
				}
			}
		})
	}
}
