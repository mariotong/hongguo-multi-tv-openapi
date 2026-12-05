package tvbox

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// CustomPlayerID is the ID of the player program the user picked by hand.
const CustomPlayerID = "custom"

// DetectExternalPlayers lists the desktop players installed on this machine,
// led by custom, the program the user picked, when it still exists.
func DetectExternalPlayers(custom string) []ExternalPlayer {
	var out []ExternalPlayer
	if custom = strings.TrimSpace(custom); custom != "" {
		if _, err := os.Stat(custom); err == nil {
			base := filepath.Base(custom)
			out = append(out, ExternalPlayer{ID: CustomPlayerID, Name: strings.TrimSuffix(base, filepath.Ext(base)) + "（自选）", Path: custom})
		}
	}
	add := func(id, name string, candidates ...string) {
		for _, c := range candidates {
			if c == "" {
				continue
			}
			if !strings.ContainsAny(c, `/\`) {
				if p, err := exec.LookPath(c); err == nil {
					out = append(out, ExternalPlayer{ID: id, Name: name, Path: p})
					return
				}
				continue
			}
			if _, err := os.Stat(c); err == nil {
				out = append(out, ExternalPlayer{ID: id, Name: name, Path: c})
				return
			}
		}
	}
	switch runtime.GOOS {
	case "darwin":
		home, _ := os.UserHomeDir()
		apps := func(name string) []string {
			return []string{"/Applications/" + name, filepath.Join(home, "Applications", name)}
		}
		add("iina", "IINA", apps("IINA.app")...)
		add("mpv", "mpv", "mpv", "/opt/homebrew/bin/mpv", "/usr/local/bin/mpv")
		infuse := apps("Infuse.app")
		if m, _ := filepath.Glob("/Applications/Infuse*.app"); len(m) > 0 {
			infuse = append(infuse, m...)
		}
		add("infuse", "Infuse", infuse...)
		add("vlc", "VLC", apps("VLC.app")...)
		add("movist", "Movist Pro", apps("Movist Pro.app")...)
	case "windows":
		pf, pf86 := os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")
		local, home := os.Getenv("LOCALAPPDATA"), os.Getenv("USERPROFILE")
		join := func(base string, parts ...string) string {
			if base == "" {
				return ""
			}
			return filepath.Join(append([]string{base}, parts...)...)
		}
		add("potplayer", "PotPlayer", "PotPlayerMini64.exe", "PotPlayerMini.exe",
			join(pf, "DAUM", "PotPlayer", "PotPlayerMini64.exe"), join(pf, "PotPlayer", "PotPlayerMini64.exe"),
			join(pf86, "DAUM", "PotPlayer", "PotPlayerMini.exe"))
		add("mpv", "mpv", "mpv.exe", join(pf, "mpv", "mpv.exe"), join(local, "Programs", "mpv", "mpv.exe"),
			join(home, "scoop", "apps", "mpv", "current", "mpv.exe"), join(os.Getenv("ProgramData"), "chocolatey", "bin", "mpv.exe"))
		add("mpvnet", "mpv.net", "mpvnet.exe", join(pf, "mpv.net", "mpvnet.exe"), join(local, "Programs", "mpv.net", "mpvnet.exe"))
		add("vlc", "VLC", "vlc.exe", join(pf, "VideoLAN", "VLC", "vlc.exe"), join(pf86, "VideoLAN", "VLC", "vlc.exe"))
		add("mpc-hc", "MPC-HC", "mpc-hc64.exe", join(pf, "MPC-HC", "mpc-hc64.exe"),
			join(pf86, "K-Lite Codec Pack", "MPC-HC64", "mpc-hc64.exe"))
	default:
		add("mpv", "mpv", "mpv")
		add("vlc", "VLC", "vlc")
	}
	return out
}

func validateExternalStreamURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrNoPlayableURL
	}
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", fmt.Errorf("tvbox: invalid stream URL")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("tvbox: unsupported external player URL scheme")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "rtmp", "rtmps":
	default:
		return "", fmt.Errorf("tvbox: unsupported external player URL scheme")
	}
	return s, nil
}

func cleanCLIValue(s string) string {
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(strings.TrimSpace(s))
}

// BuildExternalPlayerArgs returns the command that opens streamURL in player.
// macOS .app bundles go through `open -a`; mpv, VLC and PotPlayer binaries get
// title and header flags; any other binary gets just the URL.
func BuildExternalPlayerArgs(player ExternalPlayer, streamURL, title string, headers map[string]string) (string, []string, error) {
	if strings.TrimSpace(player.Path) == "" {
		return "", nil, ErrNoExternalPlayer
	}
	streamURL, err := validateExternalStreamURL(streamURL)
	if err != nil {
		return "", nil, err
	}
	if strings.HasSuffix(strings.TrimRight(player.Path, "/"), ".app") {
		return "open", []string{"-a", player.Path, streamURL}, nil
	}
	title = cleanCLIValue(title)
	ua, referer := "", ""
	var other []string
	for k, v := range headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n\x00:") || strings.ContainsAny(v, "\r\n\x00") {
			continue
		}
		switch {
		case strings.EqualFold(k, "User-Agent"):
			ua = v
		case strings.EqualFold(k, "Referer"):
			referer = v
		default:
			other = append(other, k+": "+v)
		}
	}
	var args []string
	switch playerKind(player) {
	case "mpv":
		if title != "" {
			args = append(args, "--force-media-title="+title)
		}
		if ua != "" {
			args = append(args, "--user-agent="+ua)
		}
		if referer != "" {
			args = append(args, "--referrer="+referer)
		}
		slices.Sort(other)
		for _, h := range other {
			args = append(args, "--http-header-fields-append="+h)
		}
		args = append(args, "--", streamURL)
	case "vlc":
		if title != "" {
			args = append(args, "--meta-title="+title)
		}
		if ua != "" {
			args = append(args, "--http-user-agent="+ua)
		}
		if referer != "" {
			args = append(args, "--http-referrer="+referer)
		}
		args = append(args, "--", streamURL)
	case "potplayer":
		args = append(args, streamURL)
		if ua != "" {
			args = append(args, "/user_agent="+ua)
		}
		if referer != "" {
			args = append(args, "/referer="+referer)
		}
	default:
		args = append(args, streamURL)
	}
	return player.Path, args, nil
}

func playerKind(p ExternalPlayer) string {
	id := strings.ToLower(p.ID)
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(p.Path, `\`, "/")))
	for _, k := range []string{"mpv", "vlc", "potplayer"} {
		if id == k || strings.HasPrefix(base, k) {
			return k
		}
	}
	return ""
}

// LaunchExternalPlayer starts the player without waiting for it to exit.
func LaunchExternalPlayer(player ExternalPlayer, streamURL, title string, headers map[string]string) error {
	bin, args, err := BuildExternalPlayerArgs(player, streamURL, title, headers)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tvbox: launch %s: %w", firstNonEmpty(player.Name, player.ID, bin), err)
	}
	go cmd.Wait() // reap; the player outlives this call
	return nil
}

// SuggestExternalPlayerHint explains when the built-in player for goos cannot
// handle the stream's container, so the UI can offer external playback.
func SuggestExternalPlayerHint(streamURL, format, goos string) string {
	ext := ""
	if u, err := url.Parse(streamURL); err == nil {
		ext = strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), "."))
	}
	f := strings.ToLower(format)
	if strings.Contains(f, "matroska") {
		f += " mkv"
	}
	has := func(names ...string) string {
		for _, n := range names {
			if ext == n || strings.Contains(f, n) {
				return n
			}
		}
		return ""
	}
	switch goos {
	case "darwin":
		// MKV and FLV play, remuxed by the media proxy; an MKV that cannot
		// says so as it opens (media.ErrNeedsExternalPlayer).
		if n := has("avi", "rmvb", "wmv"); n != "" {
			return fmt.Sprintf("这个视频是 %s 格式，macOS 系统播放器（AVFoundation）无法直接播放，建议用 IINA / mpv / Infuse 等外部播放器打开。", strings.ToUpper(n))
		}
	case "windows":
		if n := has("rmvb"); n != "" {
			return fmt.Sprintf("这个视频是 %s 格式，Windows 系统解码（Media Foundation）不支持，建议用 PotPlayer / mpv 等外部播放器打开。", strings.ToUpper(n))
		}
	}
	return ""
}
