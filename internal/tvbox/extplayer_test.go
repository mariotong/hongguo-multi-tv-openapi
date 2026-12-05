package tvbox

import (
	"slices"
	"strings"
	"testing"
)

func TestBuildExternalPlayerArgsRejectsUnsafeURLsAndHeaders(t *testing.T) {
	players := []ExternalPlayer{
		{ID: "mpv", Path: "/usr/bin/mpv"},
		{ID: "vlc", Path: "/usr/bin/vlc"},
		{ID: "potplayer", Path: `C:\PotPlayer\PotPlayerMini64.exe`},
		{ID: "iina", Path: "/Applications/IINA.app"},
		{ID: CustomPlayerID, Path: "/usr/local/bin/customplayer"},
	}
	badURLs := []string{
		"file:///etc/passwd",
		`C:\Windows\System32\calc.exe`,
		`\\evil\share\movie.mp4`,
		"--sout=#transcode{}",
		"-a",
		"/flag",
		"http://example.com/a.m3u8\r\nX-Inject: 1",
		"http://example.com/a.m3u8\x00",
	}
	for _, p := range players {
		for _, u := range badURLs {
			if _, _, err := BuildExternalPlayerArgs(p, u, "title", nil); err == nil {
				t.Fatalf("player=%s url=%q: expected error, got nil", p.ID, u)
			}
		}
	}

	// RTMP and RTMPS remain playable by both supported external players.
	for _, player := range []ExternalPlayer{
		{ID: "mpv", Path: "/usr/bin/mpv"},
		{ID: "vlc", Path: "/usr/bin/vlc"},
	} {
		for _, streamURL := range []string{
			"rtmp://live.example.com/app/stream1",
			"rtmps://live.example.com/app/stream1",
		} {
			_, args, err := BuildExternalPlayerArgs(player, streamURL, "直播", nil)
			sep := slices.Index(args, "--")
			if err != nil || sep < 0 || sep+1 >= len(args) || args[sep+1] != streamURL {
				t.Fatalf("%s RTMP failed: args=%q err=%v", player.ID, args, err)
			}
		}
	}

	bin, args, err := BuildExternalPlayerArgs(
		ExternalPlayer{ID: "vlc", Path: "/usr/bin/vlc"},
		"https://cdn.example.com/live.m3u8",
		"电影\r\n--evil",
		map[string]string{
			"User-Agent": "GoodUA/1.0",
			"Referer":    "https://bad\r\nInject: 1",
			"X-Good":     "ok",
			"X-Bad":      "val\x00x",
		},
	)
	if err != nil {
		t.Fatalf("vlc valid URL: %v", err)
	}
	if bin != "/usr/bin/vlc" {
		t.Fatalf("bin = %q", bin)
	}
	idx := slices.Index(args, "--")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "https://cdn.example.com/live.m3u8" {
		t.Fatalf("vlc args missing -- before URL: %q", args)
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n\x00") {
			t.Fatalf("arg contains control chars: %q", a)
		}
		if strings.Contains(a, "Inject:") {
			t.Fatalf("dirty Referer header was not dropped: %q", args)
		}
	}
}
