package media

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// MYDOUYIN_VIDEO_DIAG=1 logs how videos load and play, for finding where a
// picture stalls on a user's machine (#40): the loopback proxy's VOD reads,
// the Windows player's Open, Play, Pause and Seek, and the app's stalls.
// The lines go to mydouyin-video-diag.log in the temporary folder, as the
// Windows build has no console.
var videoDiag struct {
	on  atomic.Bool
	mu  sync.Mutex
	log *log.Logger // nil until the first line
}

func init() { videoDiag.on.Store(os.Getenv("MYDOUYIN_VIDEO_DIAG") == "1") }

// VideoDiag reports whether MYDOUYIN_VIDEO_DIAG=1 asked for VideoDiagf's lines.
func VideoDiag() bool { return videoDiag.on.Load() }

// VideoDiagf logs a line of MYDOUYIN_VIDEO_DIAG's, when it is on.
func VideoDiagf(format string, args ...any) {
	if !videoDiag.on.Load() {
		return
	}
	videoDiag.mu.Lock()
	defer videoDiag.mu.Unlock()
	if videoDiag.log == nil {
		var w io.Writer = os.Stderr
		if f, err := os.OpenFile(filepath.Join(os.TempDir(), "mydouyin-video-diag.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			w = f
		}
		videoDiag.log = log.New(w, "", log.LstdFlags|log.Lmicroseconds)
	}
	videoDiag.log.Printf(format, args...)
}
