package media

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// AVPlayer plays a live MPEG-TS, which it cannot fetch itself, through the
// proxy, whether its address has no extension or .ts (#30).
func TestTSLivePlaysInAVPlayer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow integration test in short mode")
	}
	t.Parallel()
	for _, tc := range []struct{ path, fixture string }{
		{"/live/user/pass/88", "avc_aac.ts"},
		{"/live/88.ts", "avc_aac.ts"},
		{"/live/91", "avc_recovery_mp2.ts"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			file := readTSFixture(t, tc.fixture)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				http.ServeContent(w, r, "channel.ts", time.Time{}, bytes.NewReader(file))
			}))
			defer srv.Close()
			l, err := OpenLiveWithOptions(t.Context(), srv.URL+tc.path, StreamOptions{Client: srv.Client()})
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
