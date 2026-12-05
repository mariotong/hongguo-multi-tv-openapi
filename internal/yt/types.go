// Package yt implements a pure-Go YouTube InnerTube client covering browsing,
// search/suggest, channels, comments, captions + multi-engine translation,
// TV OAuth device-code login, and Watch/SABR playback metadata.
package yt

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"douyin/internal/media"
)

// Config configures a YouTube InnerTube client.
type Config struct {
	ProfileDir string       // directory for youtube-session.json; "" keeps session in memory
	ProxyURL   string       // optional explicit overseas proxy; "" follows OS/env proxy
	PreferH264 bool         // prefer avc1 (H.264) over av01 (AV1) when selecting formats
	AllowAV1   bool         // allow av01 (AV1) for >1080p streams (Apple Silicon M3+)
	HTTPClient *http.Client // optional override for tests
	BaseURL    string       // optional override for https://www.youtube.com
	SuggestURL string       // optional override for https://suggestqueries-clients6.youtube.com
	// WebCookies gives the Cookie header of a YouTube sign-in made in a web
	// page ("" without one). The account's feeds and actions go with it;
	// Watch asks for it only when YouTube wants a sign-in, as its bot check
	// of a flagged proxy exit or an age check.
	WebCookies func() string
}

// TopicChannel defines a built-in YouTube topic channel that works reliably
// without signing in (replacing deprecated FEtrending / FEexplore feeds).
type TopicChannel struct {
	ID   string
	Name string
}

// ExploreChannels lists official YouTube topic channels verified active for
// anonymous browsing.
var ExploreChannels = []TopicChannel{
	{ID: "UC-9-kyTW8ZkZNDHQJ6FgpwQ", Name: "音乐"},
	{ID: "UCYfdidRxbB8Qhf0Nx7ioOYw", Name: "新闻"},
	{ID: "UCtFRv9O2AHqOZjjynzrv-xg", Name: "课程"},
	{ID: "UCEgdi0XIXXZ-qJOFPf4JSKw", Name: "体育"},
	{ID: "UC4R8DWoMoI7CAwX8_LjQHig", Name: "直播"},
}

const (
	LiveChannelID    = "UC4R8DWoMoI7CAwX8_LjQHig"
	BrowseHome       = "FEwhat_to_watch"
	BrowseSubs       = "FEsubscriptions"
	BrowseHistory    = "FEhistory"
	BrowseWatchLater = "VLWL"
	BrowseLiked      = "VLLL"
)

// Video represents a video card across home, explore, search, channel, and
// related recommendation lists.
type Video struct {
	ID           string
	Title        string
	Author       string
	ChannelID    string
	AuthorAvatar string
	Cover        string
	DurationText string
	DurationSec  int
	ViewText     string
	PublishText  string
	Description  string
	IsLive       bool
	IsShort      bool
}

// Format describes one adaptive stream entry from streamingData.adaptiveFormats.
type Format struct {
	Itag          int
	LastModified  uint64
	Xtags         string
	MimeType      string
	Codecs        string
	Width         int
	Height        int
	FPS           int
	Bitrate       int
	QualityLabel  string
	AudioChannels int
	AudioTrackID  string
	IsHDR         bool
	IsDRC         bool
	IsVideo       bool
	IsAudio       bool
	URL           string
}

// Res is the format's resolution as a quality picker names it (1080 for
// 1080p): the short side, so a vertical Short at 1080x1920 is 1080, not 1920.
func (f Format) Res() int {
	if f.Width > 0 && f.Width < f.Height {
		return f.Width
	}
	return f.Height
}

// Chapter marks one timeline section on a video.
type Chapter struct {
	Title    string
	StartSec int
}

// SubtitleTrack describes one caption language advertised by playerResponse.
type SubtitleTrack struct {
	Lang    string
	Name    string
	BaseURL string
	Auto    bool
	// TranslateTo, a language code ("zh-Hans"), has YouTube machine-translate
	// the track into it, as its player's 自动翻译 does; "" is the track as is.
	TranslateTo string
}

// SubtitleCue is one timed subtitle line with optional translated text.
type SubtitleCue struct {
	Start      time.Duration
	End        time.Duration
	Text       string
	Translated string
}

// Comment represents one top-level comment or reply item.
type Comment struct {
	ID         string
	Author     string
	ChannelID  string
	Avatar     string
	Text       string
	TimeText   string
	Likes      string
	ReplyCount int
	ReplyToken string
	Pinned     bool
	Hearted    bool
}

// BotGuardChallenge carries the BotGuard VM program and interpreter location
// extracted from YouTube's watch/home page.
type BotGuardChallenge struct {
	Program        string
	GlobalName     string
	InterpreterURL string
	InterpreterJS  string
}

// WatchSession holds playback metadata, SABR streaming inputs, subtitles, and
// optional BotGuard/player JS metadata. When DetailPending or AccountPending
// is true, Watch returned without waiting for /next or TV OAuth state so
// playback starts immediately and WatchDetail fills the rest asynchronously.
type WatchSession struct {
	VideoID         string
	Detail          VideoDetail
	DetailPending   bool
	AccountPending  bool
	ServerABRURL    string
	UstreamerConfig []byte
	HLSManifestURL  string
	Formats         []Format
	Subtitles       []SubtitleTrack
	ClientNameID    int // 0 or 1 = WEB, 7 = TVHTML5
	ClientVersion   string
	PlayerJSURL     string
	VisitorData     string
	YTCfgRaw        string
	BgChallenge     *BotGuardChallenge
	IsLive          bool
	PlayabilityErr  string
	NeedSignIn      bool               // YouTube wants a sign-in and no web sign-in got past it
	Loudness        media.LoudnessMeta // the track's integrated loudness from playerConfig.audioConfig
}

// VideoDetail holds rich metadata displayed on the 16:9 watch page.
type VideoDetail struct {
	Video
	FullDescription string
	LikesText       string
	SubCountText    string
	Subscribed      bool
	Liked           bool
	Chapters        []Chapter
	Related         []Video
	CommentsToken   string
}

// ChannelInfo holds a YouTube channel header and its initial videos tab.
type ChannelInfo struct {
	ID           string
	Name         string
	Handle       string
	Avatar       string
	Banner       string
	SubCountText string
	Description  string
	Subscribed   bool
	Videos       []Video
	Continuation string
}

// Account holds basic profile info for the signed-in Google/YouTube session.
type Account struct {
	Name      string
	Handle    string
	Avatar    string
	ChannelID string
}

// FeedPage is one paginated batch of video cards.
type FeedPage struct {
	Items        []Video
	Continuation string
	VisitorData  string
	HasMore      bool
}

// CommentPage is one paginated batch of comments or replies.
type CommentPage struct {
	Items        []Comment
	Continuation string
	TotalText    string
	HasMore      bool
}

// DeviceAuthCode holds a freshly issued Google/YouTube OAuth2 Device Flow code.
type DeviceAuthCode struct {
	DeviceCode      string
	UserCode        string
	VerificationURL string
	ActivateURL     string
	ExpiresIn       int
	Interval        int
}

// DeviceAuthStatus describes the polling state of a Google OAuth2 device code.
type DeviceAuthStatus int

const (
	DeviceAuthWaiting DeviceAuthStatus = iota
	DeviceAuthSlowDown
	DeviceAuthExpired
	DeviceAuthDenied
	DeviceAuthSuccess
)

// DeviceAuthPollResult is returned by PollDeviceLogin.
type DeviceAuthPollResult struct {
	Status  DeviceAuthStatus
	Message string
	Account Account
}

// PageSigning is what a YouTube page carries to sign playback with: its
// BotGuard challenge, ytcfg and player script.
type PageSigning struct {
	BgChallenge *BotGuardChallenge
	YTCfgRaw    string
	PlayerJSURL string
}

// Service defines the full YouTube client surface consumed by internal/app.
type Service interface {
	Home(ctx context.Context, continuation string) (FeedPage, error)
	TopicFeed(ctx context.Context, browseID, continuation string) (FeedPage, error)
	Subscriptions(ctx context.Context, continuation string) (FeedPage, error)
	LibraryFeed(ctx context.Context, browseID, continuation string) (FeedPage, error)
	FillOwners(ctx context.Context, items []Video)
	Search(ctx context.Context, query, continuation string) (FeedPage, error)
	Suggest(ctx context.Context, query string) ([]string, error)
	Watch(ctx context.Context, videoID string) (*WatchSession, error)
	WatchDetail(ctx context.Context, videoID, channelID string, needPage bool) (VideoDetail, error)
	SetSigning(playerJSURL string, sts int)
	FastWatchReady() bool
	HomeSigning(ctx context.Context) (PageSigning, error)
	Comments(ctx context.Context, token string) (CommentPage, error)
	Channel(ctx context.Context, channelID, continuation string) (ChannelInfo, error)
	FetchSubtitles(ctx context.Context, track SubtitleTrack) ([]SubtitleCue, error)
	TranslateSubtitles(ctx context.Context, cues []SubtitleCue, targetLang string) ([]SubtitleCue, error)

	SetLiked(ctx context.Context, videoID string, like bool) error
	SetSubscribed(ctx context.Context, channelID string, subscribe bool) error
	AddToWatchLater(ctx context.Context, videoID string) error

	StartDeviceLogin(ctx context.Context) (DeviceAuthCode, error)
	PollDeviceLogin(ctx context.Context, deviceCode string) (DeviceAuthPollResult, error)
	Logout() error
	CurrentAccount() Account
	Account(ctx context.Context) (Account, error)
	HasSession() bool

	SetProxy(raw string) error
	Image(ctx context.Context, rawURL string) ([]byte, error)
	FetchText(ctx context.Context, rawURL string) (string, error)
	WaaCreate(ctx context.Context) (*BotGuardChallenge, error)
	WaaGenerateIT(ctx context.Context, botguardResp, userAgent string) (string, int, error)
	MediaClient() *http.Client
	MediaHeaders() map[string]string
}

var videoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// ExtractVideoID extracts an 11-character YouTube video ID from a bare ID or
// standard YouTube URL (watch, youtu.be, shorts, live, embed).
func ExtractVideoID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if videoIDRe.MatchString(s) {
		return s
	}
	if !strings.Contains(s, "://") && (strings.Contains(s, "youtube.com/") || strings.Contains(s, "youtu.be/")) {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "youtu.be" {
		id := strings.Trim(u.Path, "/")
		if i := strings.IndexByte(id, '/'); i >= 0 {
			id = id[:i]
		}
		if videoIDRe.MatchString(id) {
			return id
		}
		return ""
	}
	if host != "youtube.com" && !strings.HasSuffix(host, ".youtube.com") && host != "youtube-nocookie.com" && !strings.HasSuffix(host, ".youtube-nocookie.com") {
		return ""
	}
	if v := u.Query().Get("v"); videoIDRe.MatchString(v) {
		return v
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 {
		switch parts[0] {
		case "shorts", "live", "embed", "v":
			if videoIDRe.MatchString(parts[1]) {
				return parts[1]
			}
		}
	}
	return ""
}

// QualityLabel formats a height (and optional FPS) for the quality picker.
func QualityLabel(height, fps int) string {
	if height <= 0 {
		return "自动"
	}
	lbl := strconv.Itoa(height) + "P"
	if height >= 2160 {
		lbl = "4K"
	} else if height >= 1440 {
		lbl = "2K"
	}
	if fps > 35 {
		lbl += "60"
	}
	return lbl
}

// isCompatibleVideo checks whether f can be decoded natively by AVFoundation
// or Media Foundation (AVC always; AV1 only when allowAV1 is true).
func isCompatibleVideo(f Format, allowAV1 bool) bool {
	if !f.IsVideo || f.Itag <= 0 {
		return false
	}
	low := strings.ToLower(f.Codecs + " " + f.MimeType)
	if strings.Contains(low, "avc1") || strings.Contains(low, "avc3") {
		return true
	}
	if allowAV1 && strings.Contains(low, "av01") && strings.Contains(low, "mp4") {
		return true
	}
	return false
}

// isCompatibleAudio checks whether f is MP4 AAC audio (mp4a).
func isCompatibleAudio(f Format) bool {
	if !f.IsAudio || f.Itag <= 0 {
		return false
	}
	low := strings.ToLower(f.Codecs + " " + f.MimeType)
	return strings.Contains(low, "mp4a")
}

// AvailableHeights returns sorted descending playable video heights.
func AvailableHeights(formats []Format, allowAV1 bool) []int {
	seen := map[int]bool{}
	var out []int
	for _, f := range formats {
		r := f.Res()
		if !isCompatibleVideo(f, allowAV1) || r <= 0 || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out
}

// PickFormats selects the best compatible video and audio SABR formats.
// wantHeight == 0 selects the highest compatible resolution (preferring 1080p
// AVC when preferH264 is true or AV1 is unavailable).
func PickFormats(formats []Format, wantHeight int, preferH264, allowAV1 bool) (video *Format, audio *Format) {
	var vids []Format
	for _, f := range formats {
		if isCompatibleVideo(f, allowAV1) {
			vids = append(vids, f)
		}
	}
	if len(vids) > 0 {
		score := func(f Format) int64 {
			var s int64
			r := f.Res()
			if wantHeight > 0 {
				if r == wantHeight {
					s += 1_000_000_000
				} else if r < wantHeight {
					s += 500_000_000 - int64(wantHeight-r)*1000
				} else {
					s += 200_000_000 - int64(r-wantHeight)*1000
				}
			} else {
				// Auto: cap default preference at 1080p unless allowAV1 explicitly enables 4K.
				h := r
				if !allowAV1 && h > 1080 {
					h = 1080
				}
				s += int64(h) * 100_000
			}
			isAVC := strings.Contains(strings.ToLower(f.Codecs), "avc")
			if preferH264 && isAVC {
				s += 50_000
			}
			if f.FPS > 35 {
				s += 5_000
			}
			s += int64(f.Bitrate / 1000)
			return s
		}
		sort.Slice(vids, func(i, j int) bool { return score(vids[i]) > score(vids[j]) })
		cp := vids[0]
		video = &cp
	}

	var auds []Format
	for _, f := range formats {
		if isCompatibleAudio(f) {
			auds = append(auds, f)
		}
	}
	if len(auds) > 0 {
		sort.Slice(auds, func(i, j int) bool {
			// Prefer non-DRC standard stereo original track with highest bitrate (itag 140/141).
			if auds[i].IsDRC != auds[j].IsDRC {
				return !auds[i].IsDRC
			}
			return auds[i].Bitrate > auds[j].Bitrate
		})
		cp := auds[0]
		audio = &cp
	}
	return video, audio
}
