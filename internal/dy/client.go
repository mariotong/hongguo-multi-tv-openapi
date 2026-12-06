// Package dy talks to Douyin's web API without a browser: requests are signed
// with a_bogus (internal/sign) and carry the cookies saved by the login step.
package dy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"douyin/internal/media"
	"douyin/internal/sign"
)

// ua and the browser_version in baseQuery must agree; the signature carries the UA.
const ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"

const baseQuery = "device_platform=webapp&aid=6383&channel=channel_pc_web&pc_client_type=1&version_code=190500&version_name=19.5.0&cookie_enabled=true&screen_width=1920&screen_height=1080&browser_language=zh-CN&browser_platform=Win32&browser_name=Chrome&browser_version=130.0.0.0&browser_online=true&engine_name=Blink&engine_version=130.0.0.0&os_name=Windows&os_version=10&cpu_core_num=8&device_memory=8&platform=PC"

type Client struct {
	http         *http.Client
	signer       *sign.Signer
	configDir    string
	login        atomic.Pointer[login] // the cookies, which the app's page renews as it writes
	cookieSaveMu sync.Mutex
	savedCookies []byte       // last JSON written to cookies.json, to skip unchanged writes
	web          Web          // the app's Douyin page, which writes go through (write.go)
	imSeq        atomic.Int32 // the IM requests' sequence
	refresh      atomic.Int32 // the feed's page, which two lists of it share
	// replyPageUntil holds a UnixNano deadline while Replies routes through
	// pageGet, and reads Douyin holds back for verification go to the page:
	// after the page passed it, or answered replies the client could not.
	replyPageUntil atomic.Int64
	replyCooldown  time.Duration
	nowFunc        func() time.Time
}

const replyPageCooldown = 10 * time.Minute

func (c *Client) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *Client) cooldown() time.Duration {
	if c.replyCooldown > 0 {
		return c.replyCooldown
	}
	return replyPageCooldown
}

// KeepReplyPage routes Replies through pageGet for the cooldown window, and
// reads held back for verification to the page, e.g. after completing page
// verification: Douyin keeps holding back the client's then, not the page's.
func (c *Client) KeepReplyPage() {
	c.replyPageUntil.Store(c.now().Add(c.cooldown()).UnixNano())
}

// onPage tells whether reads go through the page (KeepReplyPage). Out of
// it, a read held back for verification is ErrVerify without asking the
// page: its hidden view, 0x0, would bring up the captcha at that size,
// which Douyin's captcha keeps and fails as [5014][502] (#34). The app's
// verification asks it from a page laid out instead.
func (c *Client) onPage() bool { return c.now().UnixNano() < c.replyPageUntil.Load() }

// ResetReplyPage lets the next Replies call try the direct Go client again.
func (c *Client) ResetReplyPage() { c.replyPageUntil.Store(0) }

// Video is one entry of a feed: a playable video, a live room (Live), or a
// 图文 post (Album), which has pictures and maybe music in place of PlayURL.
type Video struct {
	ID, Desc, Author string
	AuthorID         string // sec_uid, which Posts takes
	AuthorUID        string // the numeric ID, which Watched takes
	AuthorHandle     string // uniqueId / @handle (TikTok profile fallback)
	AuthorFollow     int    // 0: not following, 1: following, 2: mutual
	Size             int64
	PlayURL          string // carries audio; the bit_rate gears named adapt_* are video-only
	W, H             int
	Duration         time.Duration
	Likes, Comments  int
	Collects, Shares int
	Cover, Avatar    string // image addresses: the video's cover as the list it came in crops it, the author's picture
	Poster           string // its cover at the video's own proportions, 360p: what shows in its place before it plays
	WideCover        string // a 16:9 cover of 1760×990, which 精选 has for most of its videos; "" elsewhere
	Mix              Mix    // the series the video is an episode of, if any
	Live             *Live  // a live room in the list, which has no PlayURL
	Created          time.Time
	Pinned           bool // the author pinned it atop their posts

	Liked, Saved bool // whether the user logged in has liked it and saved it (收藏)
	Recommended  bool // whether the user logged in has recommended it to friends

	AwemeType int         // Douyin's aweme_type: 0 a video, 68 (legacy 2) a 图文 post; the writes about it pass it on
	Album     *PhotoAlbum // a 图文 post's pictures and music; nil for a video or a live room

	Qualities []Quality       // the definitions to choose from, finest first; PlayURL is Douyin's 智能 pick
	Subtitles []SubtitleTrack // optional WebVTT caption tracks (e.g. TikTok subtitleInfos)

	CommentSearch SearchPrompt // the 大家都在搜 word Douyin shows atop the video's comments, if any

	Loudness media.LoudnessMeta // the integrated loudness and peak the service measured, if it gave them
}

// IsAlbum reports whether v is a 图文 post, its pictures in place of a video.
func (v Video) IsAlbum() bool { return v.Album != nil && len(v.Album.Photos) > 0 }

// HasLivePhoto reports whether v is a 图文 post with a 实况 picture.
func (v Video) HasLivePhoto() bool {
	return v.IsAlbum() && slices.ContainsFunc(v.Album.Photos, Photo.IsLive)
}

// PageURL is v's page on www.douyin.com: /note/ for a 图文 post, /video/ else.
func (v Video) PageURL() string {
	if v.IsAlbum() {
		return "https://www.douyin.com/note/" + v.ID
	}
	return "https://www.douyin.com/video/" + v.ID
}

// PhotoAlbum is a 图文 post: its pictures, shown one after another, and the
// music under them, if it has any.
type PhotoAlbum struct {
	Photos     []Photo
	MusicURL   string        // "" for a silent post
	MusicTitle string        // as Douyin names the music
	MusicStart time.Duration // the part of the music the post plays, from image_album_music_info;
	MusicEnd   time.Duration // MusicEnd 0 for all of it
	// MusicVolume is image_album_music_info.volume, 1 to 100; 0 where
	// Douyin gave none (a video's -1). Every 图文 post read on 2026-12-03
	// had 100.
	MusicVolume int
}

// MusicGain is the share of the player's volume the music plays at: all of
// it unless Douyin turned the music down.
func (al PhotoAlbum) MusicGain() float64 {
	if al.MusicVolume > 0 && al.MusicVolume < 100 {
		return float64(al.MusicVolume) / 100
	}
	return 1
}

// Photo is one picture of a 图文 post, its addresses on Douyin's CDN.
type Photo struct {
	URL         string // WebP, the first of url_list
	FallbackURL string // the JPEG of url_list, for a WebP that does not decode
	DownloadURL string // watermark-free download: watermark_free_download_url_list, else the JPEG of url_list
	W, H        int
	// LiveVideoURL is a 实况 (live photo) picture's short clip, if it has
	// one: an H.264 MP4 of 1.4–3 s whose sound track is silent (26 clips
	// measured on 2026-12-03), the post's music its sound.
	LiveVideoURL string
	LiveDuration time.Duration
}

// IsLive reports whether p is a 实况 picture, a clip to play over it.
func (p Photo) IsLive() bool { return p.LiveVideoURL != "" }

// silentMusic is the placeholder Douyin puts in video.play_addr of a 图文
// post without music (2026-12-02): it is no music.
const silentMusic = "images_no_sound_volume_audio_file"

// SearchPrompt is a word Douyin suggests searching, with the label it shows before it.
type SearchPrompt struct {
	Hint string // e.g. 大家都在搜, without a trailing colon
	Word string
}

const searchPromptHint = "大家都在搜"

// SubtitleTrack describes one WebVTT caption track attached to a video.
type SubtitleTrack struct {
	ID       string // optional TikTok claSubtitleID used for native subtitle translation
	Lang     string // normalized BCP-47 / TikTok language code, e.g. "zh-Hant", "en", "ja"
	Label    string // human-readable display label, e.g. "中文 (繁體)", "English"
	URL      string
	Format   string // e.g. "webvtt"
	Original bool   // true when this track is the video's original spoken-language caption
}

// Quality is a definition a video comes in: 4K, 2K, 1080P, 720P or 540P
// with its sound. 1080P and below prefer H.264; 4K and 2K allow HEVC MP4
// because Douyin only serves UHD gears in H.265, and only on a machine that
// decodes HEVC (#127).
type Quality struct {
	Name string
	URL  string
	Size int64
}

// login holds the formatted cookie header and tokens extracted from cookies.json.
type login struct{ cookie, uifid, msToken, verifyFp string }

func loginFromCookies(cs []Cookie) login {
	var l login
	parts := make([]string, len(cs))
	for i, ck := range cs {
		parts[i] = ck.Name + "=" + ck.Value
		switch ck.Name {
		case "UIFID":
			l.uifid = ck.Value
		case "msToken":
			l.msToken = ck.Value
		case "s_v_web_id":
			l.verifyFp = ck.Value
		}
	}
	l.cookie = strings.Join(parts, "; ")
	return l
}

func (c *Client) cookies() login {
	if l := c.login.Load(); l != nil {
		return *l
	}
	return login{}
}

// ErrLiveEnded reports that a live room is no longer on air.
var ErrLiveEnded = errors.New("主播已下播")

// LiveStream is one quality variant advertised for a live room.
type LiveStream struct {
	Name      string // e.g. "原画", "蓝光", "超清", "高清", "标清"
	SDKKey    string // e.g. "origin", "uhd", "hd", "sd", "ld", "md"
	URL       string // primary https HLS URL
	BackupURL string // backup https HLS URL, if advertised
	// FLV and BackupFLV are the same variant as HTTP-FLV, which comes a few
	// seconds nearer the live edge than the HLS (#41).
	FLV, BackupFLV string
	H264           bool
	Level          int
}

// Live is a room broadcasting now: its stream as HLS, which AVFoundation
// plays, over https, which an app's transport security allows.
type Live struct {
	RoomID, WebRID string // WebRID is the room's address on live.douyin.com
	OwnerID        string // numeric account ID of the host
	HLS            string
	H264HLS        string // AVPlayer-compatible HLS variant, when advertised
	DefaultQuality string
	Ended          bool
	Streams        []LiveStream // finest first
	Viewers        string       // as Douyin says it, 41 or 1.2万
}

type rawStreamURL struct {
	HLS            string            `json:"hls_pull_url"`
	HLSMap         map[string]string `json:"hls_pull_url_map"`
	FLVMap         map[string]string `json:"flv_pull_url"`
	ResolutionName map[string]string `json:"resolution_name"`
	SDK            struct {
		Pull struct {
			Options struct {
				DefaultQuality struct {
					Name   string `json:"name"`
					SDKKey string `json:"sdk_key"`
				} `json:"default_quality"`
				Qualities []struct {
					Name   string `json:"name"`
					SDKKey string `json:"sdk_key"`
					Level  int    `json:"level"`
				} `json:"qualities"`
			} `json:"options"`
			Data string `json:"stream_data"`
		} `json:"pull_data"`
	} `json:"live_core_sdk_data"`
}

func httpsURL(u string) string {
	if strings.HasPrefix(u, "http://") {
		return "https://" + u[len("http://"):]
	}
	return u
}

// liveStreamName is a live URL's file name less its extension: the stream
// and its variant, which its HLS and FLV share.
func liveStreamName(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	base := path.Base(p.Path)
	return strings.TrimSuffix(base, path.Ext(base))
}

func liveKeyRank(key string) int {
	switch strings.ToLower(key) {
	case "origin", "origion":
		return 6
	case "uhd", "full_hd1":
		return 5
	case "hd", "hd1":
		return 4
	case "sd", "sd2":
		return 3
	case "ld", "sd1":
		return 2
	case "md":
		return 1
	default:
		return 0
	}
}

func liveSDKName(key string) string {
	switch strings.ToLower(key) {
	case "origin":
		return "原画"
	case "uhd":
		return "蓝光"
	case "hd":
		return "超清"
	case "sd":
		return "高清"
	case "ld":
		return "标清"
	case "md":
		return "流畅"
	default:
		return ""
	}
}

func liveMapName(key string, res map[string]string) string {
	if name := res[key]; name != "" {
		return name
	}
	switch strings.ToUpper(key) {
	case "ORIGION", "ORIGIN":
		return "原画"
	case "FULL_HD1":
		return "蓝光"
	case "HD1":
		return "超清"
	case "SD2":
		return "高清"
	case "SD1":
		return "标清"
	default:
		return ""
	}
}

func sdkParamsH264(paramsJSON string) bool {
	var params struct{ VCodec string }
	return json.Unmarshal([]byte(paramsJSON), &params) == nil && strings.EqualFold(params.VCodec, "h264")
}

func parseLiveStreams(stream rawStreamURL) (streams []LiveStream, qualities []Quality, defaultQuality, hls, h264 string) {
	type rawVariant struct {
		HLS    string `json:"hls"`
		FLV    string `json:"flv"`
		Params string `json:"sdk_params"`
	}
	var sdk struct {
		Data map[string]struct {
			Main   rawVariant `json:"main"`
			Backup rawVariant `json:"backup"`
		} `json:"data"`
	}
	if stream.SDK.Pull.Data != "" {
		_ = json.Unmarshal([]byte(stream.SDK.Pull.Data), &sdk)
	}
	// flvOf is the FLV of the variant whose HLS is hls, as flv_pull_url lists
	// it: the same stream name, .flv for .m3u8.
	flvOf := func(hls string) string {
		name := liveStreamName(hls)
		for _, u := range stream.FLVMap {
			if name != "" && liveStreamName(u) == name {
				return httpsURL(u)
			}
		}
		return ""
	}
	makeStream := func(name, key string, level int, main, backup rawVariant) (LiveStream, bool) {
		primary, secondary := httpsURL(main.HLS), httpsURL(backup.HLS)
		if primary == "" && secondary == "" {
			return LiveStream{}, false
		}
		isH264 := sdkParamsH264(main.Params)
		if primary == "" {
			primary, secondary = secondary, ""
			if !isH264 {
				isH264 = sdkParamsH264(backup.Params)
			}
		} else if secondary == primary {
			secondary = ""
		}
		flv, backupFLV := cmp.Or(httpsURL(main.FLV), flvOf(primary)), cmp.Or(httpsURL(backup.FLV), flvOf(secondary))
		if flv == "" || flv == backupFLV {
			flv, backupFLV = backupFLV, ""
		}
		return LiveStream{
			Name:      name,
			SDKKey:    key,
			URL:       primary,
			BackupURL: secondary,
			FLV:       flv,
			BackupFLV: backupFLV,
			H264:      isH264,
			Level:     level,
		}, true
	}

	if len(stream.SDK.Pull.Options.Qualities) > 0 && len(sdk.Data) > 0 {
		for _, q := range stream.SDK.Pull.Options.Qualities {
			if strings.EqualFold(q.SDKKey, "ao") {
				continue
			}
			d, ok := sdk.Data[q.SDKKey]
			if !ok {
				continue
			}
			name := q.Name
			if name == "" {
				name = liveSDKName(q.SDKKey)
			}
			if name == "" {
				name = q.SDKKey
			}
			if st, ok := makeStream(name, q.SDKKey, q.Level, d.Main, d.Backup); ok {
				streams = append(streams, st)
			}
		}
	}
	if len(streams) == 0 && len(sdk.Data) > 0 {
		for key, d := range sdk.Data {
			if strings.EqualFold(key, "ao") {
				continue
			}
			name := liveSDKName(key)
			if name == "" {
				name = key
			}
			if st, ok := makeStream(name, key, liveKeyRank(key), d.Main, d.Backup); ok {
				streams = append(streams, st)
			}
		}
	}
	if len(streams) == 0 && len(stream.HLSMap) > 0 {
		for key, u := range stream.HLSMap {
			if u == "" || strings.EqualFold(key, "ao") {
				continue
			}
			name := liveMapName(key, stream.ResolutionName)
			if name == "" {
				name = key
			}
			streams = append(streams, LiveStream{
				Name:   name,
				SDKKey: key,
				URL:    httpsURL(u),
				FLV:    flvOf(httpsURL(u)),
				Level:  liveKeyRank(key),
			})
		}
	}

	sort.SliceStable(streams, func(i, j int) bool {
		if streams[i].Level != streams[j].Level {
			return streams[i].Level > streams[j].Level
		}
		ri, rj := liveKeyRank(streams[i].SDKKey), liveKeyRank(streams[j].SDKKey)
		if ri != rj {
			return ri > rj
		}
		return streams[i].Name < streams[j].Name
	})

	dedup := streams[:0]
	seen := make(map[string]int, len(streams))
	for _, st := range streams {
		if idx, ok := seen[st.Name]; ok {
			if !dedup[idx].H264 && st.H264 {
				dedup[idx] = st
			}
			continue
		}
		seen[st.Name] = len(dedup)
		dedup = append(dedup, st)
	}
	streams = dedup

	if len(streams) > 0 {
		qualities = make([]Quality, len(streams))
		for i, st := range streams {
			qualities[i] = Quality{Name: st.Name, URL: st.URL}
		}
	}

	defOpt := stream.SDK.Pull.Options.DefaultQuality
	if defOpt.Name != "" || defOpt.SDKKey != "" {
		for _, st := range streams {
			if (defOpt.Name != "" && st.Name == defOpt.Name) || (defOpt.SDKKey != "" && st.SDKKey == defOpt.SDKKey) {
				defaultQuality = st.Name
				hls = st.URL
				break
			}
		}
		if defaultQuality == "" {
			defaultQuality = defOpt.Name
		}
	}

	for _, st := range streams {
		if st.H264 && st.URL != "" {
			h264 = st.URL
			break
		}
	}
	if h264 == "" {
		h264 = liveH264(stream.SDK.Pull.Data)
	}

	if hls == "" {
		hls = stream.HLS
		for _, q := range []string{"SD2", "HD1"} { // HD1 last: the finest a 1080p screen needs
			if u := stream.HLSMap[q]; u != "" {
				hls = u
			}
		}
		hls = httpsURL(hls)
	}
	if hls == "" && len(streams) > 0 {
		hls = streams[0].URL
	}
	if hls == "" {
		hls = h264
	}
	return streams, qualities, defaultQuality, hls, h264
}

// room decodes a live room. A feed's entry may be a room that has ended,
// whose status is not 2; the live list's say 0 and are all on air.
func room(raw []byte, onAir bool) (Video, bool) {
	v, ok := decodeRoom(raw, onAir)
	if !ok || v.Live.HLS == "" {
		return Video{}, false
	}
	return v, true
}

// decodeRoom also accepts room previews without a stream. Clicking them
// fetches the current stream by WebRID through LiveRoom.
func decodeRoom(raw []byte, onAir bool) (v Video, ok bool) {
	var r struct {
		ID     string `json:"id_str"`
		Status int
		Title  string
		Cover  addr
		Owner  struct {
			ID       string `json:"id_str"`
			Nickname string
			SecUID   string `json:"sec_uid"`
			WebRID   string `json:"web_rid"`
			Avatar   addr   `json:"avatar_thumb"`
			Follow   struct {
				Status int `json:"follow_status"`
			} `json:"follow_info"`
		}
		Stats struct {
			Viewers string `json:"user_count_str"`
		}
		Stream rawStreamURL `json:"stream_url"`
	}
	if json.Unmarshal(raw, &r) != nil || (r.Status != 2 && !(onAir && r.Status == 0)) {
		return v, false
	}
	streams, qualities, defaultQuality, hls, h264 := parseLiveStreams(r.Stream)
	return Video{ID: "live:" + r.ID, Desc: r.Title, Author: r.Owner.Nickname, AuthorID: r.Owner.SecUID,
		AuthorUID: r.Owner.ID, AuthorFollow: r.Owner.Follow.Status,
		Cover: r.Cover.first(), Poster: r.Cover.first(), Avatar: r.Owner.Avatar.first(), Qualities: qualities,
		Live: &Live{RoomID: r.ID, WebRID: r.Owner.WebRID, OwnerID: r.Owner.ID,
			HLS: hls, H264HLS: h264, DefaultQuality: defaultQuality, Streams: streams, Viewers: r.Stats.Viewers}}, true
}

func liveH264(streamData string) string {
	var sdk struct {
		Data map[string]struct {
			Main struct {
				HLS    string
				Params string `json:"sdk_params"`
			}
			Backup struct {
				HLS    string
				Params string `json:"sdk_params"`
			}
		}
	}
	if json.Unmarshal([]byte(streamData), &sdk) != nil {
		return ""
	}
	// Douyin often sends HEVC in MPEG-TS, which AVPlayer treats as audio-only.
	// The SDK lists the video codec per quality. The "ao" variant is audio-only.
	for _, q := range []string{"origin", "uhd", "hd", "sd", "ld", "md"} {
		d, ok := sdk.Data[q]
		if !ok {
			continue
		}
		if d.Main.HLS != "" && sdkParamsH264(d.Main.Params) {
			return httpsURL(d.Main.HLS)
		}
		if d.Backup.HLS != "" && (sdkParamsH264(d.Backup.Params) || sdkParamsH264(d.Main.Params)) {
			return httpsURL(d.Backup.HLS)
		}
	}
	return ""
}

// Mix is a series of videos an author groups (合集), and the episode a video is of it.
type Mix struct {
	ID, Name         string
	Episode, Updated int // this video's episode, and how many there are so far
}

// New loads the cookies the login step saved; without them the client is anonymous.
func New() (*Client, error) {
	dir, err := defaultConfigDir()
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	}
	return NewAt(dir, tr)
}

func NewAt(configDir string, tr *http.Transport) (*Client, error) {
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	c := &Client{http: &http.Client{Timeout: 60 * time.Second, Transport: tr}, signer: sign.New(ua), configDir: configDir}
	err := c.ReloadCookies()
	if errors.Is(err, os.ErrNotExist) {
		return c, c.anonymous()
	}
	return c, err
}

func defaultConfigDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Douyin"), nil
}

// cookieFile is where the login's cookies are kept, as the app's page has them.
func cookieFile() (string, error) {
	dir, err := defaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "cookies.json"), nil
}

func (c *Client) cookieFilePath() (string, error) {
	if c.configDir != "" {
		return filepath.Join(c.configDir, "cookies.json"), nil
	}
	return cookieFile()
}

// ReloadCookies reads the login's cookies again, as SaveCookies leaves them.
func (c *Client) ReloadCookies() error {
	path, err := c.cookieFilePath()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cookies []Cookie
	if err := json.Unmarshal(raw, &cookies); err != nil {
		return err
	}
	l := loginFromCookies(cookies)
	c.login.Store(&l)
	return nil
}

// anonymous registers a device cookie (ttwid), which is all a logged-out feed needs.
func (c *Client) anonymous() error {
	body := `{"region":"cn","aid":1768,"needFid":false,"service":"www.ixigua.com","migrate_info":{"ticket":"","source":"node"},"cbUrlProtocol":"https","union":true}`
	resp, err := c.http.Post("https://ttwid.bytedance.com/ttwid/union/register/", "application/json", strings.NewReader(body))
	if err != nil {
		return err
	}
	resp.Body.Close()
	for _, ck := range resp.Cookies() {
		if ck.Name == "ttwid" {
			c.login.Store(&login{cookie: "ttwid=" + ck.Value})
			return nil
		}
	}
	return errors.New("dy: no ttwid in response")
}

func randString(n int, set string) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = set[rand.IntN(len(set))]
	}
	return string(b)
}

const (
	alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	token = alnum + "-_"
)

// Get calls a GET endpoint of www.douyin.com with extra (already encoded) query
// parameters, and returns the body.
func (c *Client) Get(path, extra string) ([]byte, error) {
	return c.call("GET", path, extra, "")
}

// call is Get with any method and a form body, which a_bogus signs too, and
// any headers more.
func (c *Client) call(method, path, extra, body string, more ...http.Header) ([]byte, error) {
	return c.callWithLogin(c.cookies(), method, path, extra, body, more...)
}

func (c *Client) callWithLogin(l login, method, path, extra, body string, more ...http.Header) ([]byte, error) {
	q := baseQuery
	if len(more) == 0 {
		// A request signed with the ticket guard (guard.go) comes back empty with a made-up verifyFp.
		fp := l.verifyFp
		if fp == "" {
			fp = "verify_" + strconv.FormatInt(time.Now().UnixMilli(), 36) + "_" + randString(8, alnum) + "_" + randString(4, alnum) + "_" + randString(4, alnum) + "_" + randString(4, alnum) + "_" + randString(12, alnum)
		}
		q += "&verifyFp=" + url.QueryEscape(fp) + "&fp=" + url.QueryEscape(fp)
	}
	if extra != "" {
		q += "&" + extra
	}
	ms := l.msToken
	if ms == "" {
		ms = randString(107, token)
	}
	q += "&msToken=" + url.QueryEscape(ms)
	q += "&a_bogus=" + url.QueryEscape(c.signer.Sign(q, body))
	req, err := http.NewRequest(method, "https://www.douyin.com"+path+"?"+q, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", "https://www.douyin.com/")
	req.Header.Set("Cookie", l.cookie)
	if l.uifid != "" {
		// Douyin's gateway (ArgusSecurityPlugin) refuses a user's posts with 403
		// "Uifid Not Found" without uifid, then "Signature Not Found" without x-tt-argus.
		// shortcut: the gateway does not check x-tt-argus's value yet (as MediaCrawler
		// found); once it does, compute x-secsdk-web-signature instead.
		req.Header.Set("uifid", l.uifid)
		req.Header.Set("x-tt-argus", "1")
	}
	for _, h := range more {
		for k, v := range h {
			req.Header[k] = v
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
	case resp.StatusCode != 200:
		err = fmt.Errorf("dy: %s %s", path, resp.Status)
	case resp.Header.Get("X-Vc-Bdturing-Parameters") != "":
		err = ErrVerify
	}
	return b, err
}

// CheckLogin asks Douyin over HTTP whether cs holds a live login, without
// opening a browser page. A non-nil error means the check was inconclusive.
func (c *Client) CheckLogin(cs []Cookie) (bool, error) {
	b, err := c.callWithLogin(loginFromCookies(cs), "GET", "/aweme/v1/web/user/profile/self/", "", "")
	if err != nil {
		return false, err
	}
	if len(b) == 0 {
		return false, errors.New("dy: empty login check reply")
	}
	var r struct {
		Code *int `json:"status_code"`
		User *struct {
			SecUID string `json:"sec_uid"`
		} `json:"user"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return false, err
	}
	if r.Code == nil {
		return false, errors.New("dy: login check missing status_code")
	}
	switch {
	case *r.Code == 0 && r.User != nil && r.User.SecUID != "":
		return true, nil
	case *r.Code == 8 || (*r.Code == 0 && (r.User == nil || r.User.SecUID == "")):
		return false, nil
	default:
		return false, fmt.Errorf("dy: login check status %d", *r.Code)
	}
}

// ErrVerify is an answer held back until the device passes Douyin's
// verification, a captcha its page shows (X-Vc-Bdturing-Parameters, of
// type verify; comment replies got it, 2026-11-17): neither signing again
// nor logging in again passes it. The answer is empty, or, as search's
// after some ten searches in a row, status 0 with nothing found
// (search_nil_type verify_check, 2026-11-29).
var ErrVerify = errors.New("抖音要求先完成验证")

type addr struct {
	URLs []string `json:"url_list"`
	W    int      `json:"width"`
	H    int      `json:"height"`
	Size int64    `json:"data_size"`
}

type qualityClass struct {
	name      string
	minShort  int
	minLong   int
	allowH265 bool
}

var qualityClasses = []qualityClass{
	{name: "4K", minShort: 2000, minLong: 3840, allowH265: true},
	{name: "2K", minShort: 1400, minLong: 2560, allowH265: true},
	{name: "1080P", minShort: 1080},
	{name: "720P", minShort: 720},
	{name: "540P", minShort: 540},
}

func matchQualityClass(w, h int) (qualityClass, bool) {
	short, long := min(w, h), max(w, h)
	for _, cl := range qualityClasses {
		if short >= cl.minShort || (cl.minLong > 0 && long >= cl.minLong) {
			return cl, true
		}
	}
	return qualityClass{}, false
}

// playURL is the address of an H.264 stream with audio for 智能, plus the
// selectable definitions (4K, 2K, 1080P, 720P, 540P). The top play_addr can
// be 1080p and 100 MB+ for a long video, so 智能 picks the smallest H.264 mp4
// of at least 540p; dash gears have no audio. 4K and 2K accept muxed H.265 mp4
// when no H.264 gear exists for that resolution and hevc says this machine
// decodes it: without a decoder Windows fails it with 0xc00d5212 (#127).
func playURL(top addr, gears []struct {
	Name   string `json:"gear_name"`
	H265   int    `json:"is_h265"`
	Format string // "dash" for a picture without its sound
	Addr   addr   `json:"play_addr"`
}, hevc bool) (u string, best addr, qs []Quality) {
	find := func(a addr) string {
		for _, u := range a.URLs {
			if strings.Contains(u, "aweme/v1/play") {
				return u
			}
		}
		return ""
	}
	smaller := func(cand, have addr) bool {
		if have.Size == 0 {
			return cand.Size > 0
		}
		return cand.Size > 0 && cand.Size < have.Size
	}
	bestSize := int64(0)
	h264ByClass := map[string]addr{}
	h265ByClass := map[string]addr{}
	for _, g := range gears {
		// A dash gear is the picture alone without audio.
		if g.Format == "dash" || find(g.Addr) == "" {
			continue
		}
		cl, ok := matchQualityClass(g.Addr.W, g.Addr.H)
		if !ok {
			continue
		}
		if g.H265 == 0 {
			if strings.HasPrefix(g.Name, "adapt") {
				continue
			}
			if bestSize == 0 || (g.Addr.Size > 0 && g.Addr.Size < bestSize) {
				best, bestSize = g.Addr, g.Addr.Size
			}
			if have, exists := h264ByClass[cl.name]; !exists || smaller(g.Addr, have) {
				h264ByClass[cl.name] = g.Addr
			}
		} else if hevc && cl.allowH265 && g.Format == "mp4" {
			if have, exists := h265ByClass[cl.name]; !exists || smaller(g.Addr, have) {
				h265ByClass[cl.name] = g.Addr
			}
		}
	}
	if bestSize == 0 {
		best = top
	}
	for _, cl := range qualityClasses {
		if a, ok := h264ByClass[cl.name]; ok {
			qs = append(qs, Quality{cl.name, find(a), a.Size})
		} else if a, ok := h265ByClass[cl.name]; ok {
			qs = append(qs, Quality{cl.name, find(a), a.Size})
		}
	}
	return find(best), best, qs
}

type aweme struct {
	ID   string `json:"aweme_id"`
	Room *struct {
		Raw string `json:"rawdata"`
	} `json:"cell_room"` // a live room, in place of a video
	Type   int `json:"aweme_type"`
	Images []struct {
		addr                    // url_list: WebP, WebP, JPEG (2026-12-02, 470 of 470)
		CleanDownload []string  `json:"watermark_free_download_url_list"`
		Video         *struct { // a 实况 picture's clip
			PlayAddr addr `json:"play_addr"`
			Duration int  `json:"duration"`
			Gears    []struct {
				H265    int  `json:"is_h265"`
				ByteVC1 int  `json:"is_bytevc1"`
				Addr    addr `json:"play_addr"`
			} `json:"bit_rate"`
		} `json:"video"`
	} `json:"images"` // a 图文 post's pictures
	Music *struct {
		Title   string
		PlayURL addr `json:"play_url"`
	} `json:"music"`
	AlbumMusic *struct {
		Begin  int `json:"begin_time"` // ms
		End    int `json:"end_time"`
		Volume int `json:"volume"` // 100 on 图文 posts, -1 on videos
	} `json:"image_album_music_info"`
	Desc        string
	Created     int64 `json:"create_time"`
	Digged      int   `json:"user_digged"`
	Saved       int   `json:"collect_stat"`
	Recommended int   `json:"user_recommend_status"` // 2: recommended by the signed-in user
	Top         int   `json:"is_top"`
	Author      struct {
		Nickname     string
		UID          string `json:"uid"`
		SecUID       string `json:"sec_uid"`
		Avatar       addr   `json:"avatar_thumb"`
		FollowStatus int    `json:"follow_status"`
	}
	Video struct {
		Duration int    `json:"duration"`
		Meta     string `json:"meta"` // JSON in a string; see parseVideoMetaLoudness
		Cover    addr   `json:"cover"`
		Origin   addr   `json:"origin_cover"`
		Wide     addr   `json:"universal_cover_horizontal169_big"`
		PlayAddr addr   `json:"play_addr"`
		Gears    []struct {
			Name   string `json:"gear_name"`
			H265   int    `json:"is_h265"`
			Format string
			Addr   addr `json:"play_addr"`
		} `json:"bit_rate"`
	}
	Mix *struct {
		ID     string `json:"mix_id"`
		Name   string `json:"mix_name"`
		Statis struct {
			Episode int `json:"current_episode"`
			Updated int `json:"updated_to_episode"`
		} `json:"statis"`
	} `json:"mix_info"`
	Stats struct {
		Likes    int `json:"digg_count"`
		Comments int `json:"comment_count"`
		Collects int `json:"collect_count"`
		Shares   int `json:"share_count"`
	} `json:"statistics"`
	SuggestWords struct {
		List []struct {
			Hint  string `json:"hint_text"`
			Scene string
			Words []struct{ Word string }
		} `json:"suggest_words"`
	} `json:"suggest_words"`
}

// commentSearchPrompt is the word suggested atop the comments (scene
// comment_top_rec), else the first one labelled 大家都在搜.
func (a aweme) commentSearchPrompt() SearchPrompt {
	var fallback SearchPrompt
	for _, s := range a.SuggestWords.List {
		var p SearchPrompt
		for _, w := range s.Words {
			if p.Word = strings.TrimSpace(w.Word); p.Word != "" {
				break
			}
		}
		if p.Word == "" {
			continue
		}
		p.Hint = firstNonEmpty(strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s.Hint), "：:")), searchPromptHint)
		if s.Scene == "comment_top_rec" {
			return p
		}
		if fallback.Word == "" && strings.Contains(s.Hint, searchPromptHint) {
			fallback = p
		}
	}
	return fallback
}

// first is an address's first URL, or "".
func (a addr) first() string {
	if len(a.URLs) == 0 {
		return ""
	}
	return a.URLs[0]
}

// videos keeps the entries that play: videos with a play address, 图文
// posts and live rooms; ads have none.
func videos(list []aweme) []Video {
	var out []Video
	for _, a := range list {
		if a.Room != nil {
			if v, ok := room([]byte(a.Room.Raw), false); ok {
				out = append(out, v)
			}
			continue
		}
		var mix Mix
		if a.Mix != nil {
			mix = Mix{a.Mix.ID, a.Mix.Name, a.Mix.Statis.Episode, a.Mix.Statis.Updated}
		}
		v := Video{Mix: mix, ID: a.ID, AwemeType: a.Type, Desc: a.Desc, Author: a.Author.Nickname, AuthorID: a.Author.SecUID, AuthorUID: a.Author.UID, AuthorFollow: a.Author.FollowStatus,
			Likes: a.Stats.Likes, Comments: a.Stats.Comments, Collects: a.Stats.Collects, Shares: a.Stats.Shares,
			Cover: a.Video.Cover.first(), Poster: firstNonEmpty(a.Video.Origin.first(), a.Video.Cover.first()), WideCover: a.Video.Wide.first(),
			Avatar: a.Author.Avatar.first(), Created: time.Unix(a.Created, 0),
			Liked: a.Digged == 1, Saved: a.Saved == 1, Recommended: a.Recommended == 2, Pinned: a.Top == 1, CommentSearch: a.commentSearchPrompt()}
		if album := a.album(); album != nil {
			first := album.Photos[0]
			v.Album, v.W, v.H = album, first.W, first.H
			v.Cover, v.Poster = firstNonEmpty(v.Cover, first.URL), firstNonEmpty(v.Poster, first.URL)
			out = append(out, v)
			continue
		}
		play, pa, qs := playURL(a.Video.PlayAddr, a.Video.Gears, media.SupportsHEVCHardware())
		if play == "" {
			continue
		}
		v.PlayURL, v.W, v.H, v.Size, v.Qualities = play, pa.W, pa.H, pa.Size, qs
		v.Duration = time.Duration(a.Video.Duration) * time.Millisecond
		v.Loudness = parseVideoMetaLoudness(a.Video.Meta)
		out = append(out, v)
	}
	return out
}

// album is a's pictures and music if it is a 图文 post (images non-empty),
// else nil. A post without music (music null) has Douyin's silent
// placeholder in video.play_addr, which is no music either.
func (a aweme) album() *PhotoAlbum {
	var photos []Photo
	for _, im := range a.Images {
		if len(im.URLs) == 0 {
			continue
		}
		p := Photo{URL: im.URLs[0], W: im.W, H: im.H, FallbackURL: im.URLs[len(im.URLs)-1]}
		for _, u := range im.URLs {
			if strings.Contains(u, ".jpeg") || strings.Contains(u, ".jpg") {
				p.FallbackURL = u
				break
			}
		}
		// download_url_list carries Douyin's watermark (~tplv-dy-water-v10);
		// url_list's JPEG is watermark-free at full resolution.
		p.DownloadURL = firstNonEmpty(append(slices.Clone(im.CleanDownload), p.FallbackURL, p.URL)...)
		// A 实况 picture is one with a clip: live_photo_type, 1 on most, is
		// missing on some (clip_type 3), which tells nothing more.
		if im.Video != nil {
			p.LiveVideoURL = im.Video.PlayAddr.first()
			for _, g := range im.Video.Gears { // H.264 first, as videos play it: HEVC needs hardware Windows may lack
				if g.H265 == 0 && g.ByteVC1 == 0 && g.Addr.first() != "" {
					p.LiveVideoURL = g.Addr.first()
					break
				}
			}
			p.LiveDuration = time.Duration(im.Video.Duration) * time.Millisecond
		}
		photos = append(photos, p)
	}
	if len(photos) == 0 {
		return nil
	}
	al := &PhotoAlbum{Photos: photos}
	if a.Music != nil {
		al.MusicTitle = a.Music.Title
		for _, u := range slices.Concat(a.Music.PlayURL.URLs, a.Video.PlayAddr.URLs) {
			if u != "" && !strings.Contains(u, silentMusic) {
				al.MusicURL = u
				break
			}
		}
	}
	if m := a.AlbumMusic; m != nil && al.MusicURL != "" {
		if m.End > m.Begin && m.Begin >= 0 {
			al.MusicStart, al.MusicEnd = time.Duration(m.Begin)*time.Millisecond, time.Duration(m.End)*time.Millisecond
		}
		if m.Volume > 0 && m.Volume <= 100 {
			al.MusicVolume = m.Volume
		}
	}
	return al
}

// metaFloat is a number Douyin sends bare or in a string ("-11.7"); ok tells
// a value that came from one that was absent or unreadable.
type metaFloat struct {
	v  float64
	ok bool
}

func (f *metaFloat) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64); err == nil {
		*f = metaFloat{v, true}
	}
	return nil
}

func (f metaFloat) or(g metaFloat) metaFloat {
	if f.ok {
		return f
	}
	return g
}

// parseVideoMetaLoudness reads the loudness Douyin measured from video.meta,
// which the feed sends as JSON in a string, with numbers in strings:
//
//	{"loudness":"-11.7","peak":"1","volume_info":"{\"Loudness\":-11.7,\"Peak\":1,\"Metrics\":{\"Loudness\":{\"Integrated\":-11.66}}}"}
//
// volume_info, JSON in a string or an object, is the finer measure and wins.
// Its Metrics.RMSStats.Peak is on another scale and is not read.
func parseVideoMetaLoudness(raw string) media.LoudnessMeta {
	if !strings.Contains(raw, "oudness") { // loudness, Loudness
		return media.LoudnessMeta{}
	}
	var m struct {
		Loudness   metaFloat       `json:"loudness"`
		Peak       metaFloat       `json:"peak"`
		VolumeInfo json.RawMessage `json:"volume_info"`
	}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return media.LoudnessMeta{}
	}
	var vi struct {
		Loudness metaFloat `json:"Loudness"`
		Peak     metaFloat `json:"Peak"`
		Metrics  struct {
			Loudness struct {
				Integrated metaFloat `json:"Integrated"`
			} `json:"Loudness"`
		} `json:"Metrics"`
	}
	if b := m.VolumeInfo; len(b) > 0 {
		if b[0] == '"' {
			var s string
			if json.Unmarshal(b, &s) == nil {
				b = []byte(s)
			}
		}
		_ = json.Unmarshal(b, &vi) // a broken volume_info leaves the top-level fields
	}
	lufs := vi.Metrics.Loudness.Integrated.or(vi.Loudness).or(m.Loudness)
	if !lufs.ok {
		return media.LoudnessMeta{}
	}
	return media.NewLoudnessMeta(lufs.v, vi.Peak.or(m.Peak).v)
}

// getJSON calls Get and decodes the body into v, which must carry status_code.
func (c *Client) getJSON(path, extra string, v interface{ code() int }) error {
	return c.callJSON("GET", path, extra, "", v)
}

// getJSONOrPage is getJSON that asks the app's page (pageGet) when the client
// is answered empty, or held back for Douyin's verification while reads go
// through the page (onPage).
func (c *Client) getJSONOrPage(path, q string, v interface{ code() int }) error {
	b, err := c.call("GET", path, q, "")
	if (errors.Is(err, ErrVerify) && c.onPage() || (err == nil && len(b) == 0)) && c.web != nil {
		b, err = c.pageGet(path, q)
	}
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return fmt.Errorf("dy: %s: empty reply (signature or login refused)", path)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("dy: %s: %w", path, err)
	}
	if s := v.code(); s != 0 {
		if s == 8 || (s == 5 && strings.Contains(path, "/listcollection/")) {
			return ErrNeedLogin
		}
		return fmt.Errorf("dy: %s: status %d", path, s)
	}
	return nil
}

// callJSON is getJSON with another method, an empty body.
// callJSON calls an endpoint with a form body, if any, and decodes the reply into v.
func (c *Client) callJSON(method, path, extra, body string, v interface{ code() int }) error {
	b, err := c.call(method, path, extra, body)
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return fmt.Errorf("dy: %s: empty reply (signature or login refused)", path)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("dy: %s: %w", path, err)
	}
	if s := v.code(); s != 0 {
		if s == 8 || (s == 5 && strings.Contains(path, "/listcollection/")) {
			return ErrNeedLogin
		}
		return fmt.Errorf("dy: %s: status %d", path, s)
	}
	return nil
}

type status struct {
	Code int `json:"status_code"`
}

func (s status) code() int { return s.Code }

type awemeList struct {
	status
	List []aweme `json:"aweme_list"`
}

// CommentSearchPrompt asks Douyin for a word to suggest atop a video's
// comments, for a video whose feed entry carried none. The reply has no
// status_code, which decodes as 0.
func (c *Client) CommentSearchPrompt(videoID string) (SearchPrompt, error) {
	var r struct {
		status
		Data []struct{ Words []struct{ Word string } }
	}
	if err := c.getJSON("/aweme/v1/web/api/suggest_words/", fmt.Sprintf("business_id=30068&from_group_id=%s&count=5", url.QueryEscape(videoID)), &r); err != nil {
		return SearchPrompt{}, err
	}
	for _, d := range r.Data {
		for _, w := range d.Words {
			if word := strings.TrimSpace(w.Word); word != "" {
				return SearchPrompt{Hint: searchPromptHint, Word: word}, nil
			}
		}
	}
	return SearchPrompt{}, nil
}

// Feed returns the next page of the recommend feed: about 6 videos when
// logged in, 2 on the first call. Ads are dropped. It carries no 图文
// posts, whatever video_type_select says: Douyin's own page gets none either
// (#69).
func (c *Client) Feed() ([]Video, error) {
	n := c.refresh.Add(1)
	var r awemeList
	if err := c.getJSON("/aweme/v1/web/tab/feed/", fmt.Sprintf("count=10&refresh_index=%d&video_type_select=1&aweme_pc_rec_raw_data=%%7B%%7D&globalwid=&pull_type=0", n), &r); err != nil {
		return nil, err
	}
	return videos(r.List), nil
}

// A Pager returns the next page of a list each call, and an empty page after
// the last. Pages are fetched until one has an entry, as ads and photo posts
// are dropped and can make up a whole page.
type Pager[T any] func() ([]T, error)

// pager makes a Pager of fetch, which returns a page and whether more follow.
func pager[T any](fetch func() ([]T, bool, error)) Pager[T] {
	done := false
	return func() ([]T, error) {
		for !done {
			page, more, err := fetch()
			if err != nil {
				return nil, err
			}
			done = !more
			if len(page) > 0 {
				return page, nil
			}
		}
		return nil, nil
	}
}

const searchPath = "/aweme/v1/web/search/item/"

// statusSearchNeedsLogin is the status Search gets with no login's cookies
// (seen 2026-11-30: the same search with them returns videos).
const statusSearchNeedsLogin = 2483

func searchQuery(keyword string, offset int) string {
	return fmt.Sprintf("search_channel=aweme_video_web&keyword=%s&search_source=normal_search&query_correct_type=1&is_filter_search=0&offset=%d&count=10", url.QueryEscape(keyword), offset)
}

// SearchVerifyPath is Search's first page as the app's page asks it, to pass
// Douyin's verification on when Search gives ErrVerify.
func SearchVerifyPath(keyword string) string {
	return pagePath(searchPath, searchQuery(keyword, 0))
}

// Search pages through the videos found for keyword. Held back for Douyin's
// verification, it asks the app's page, as Comments does, and is ErrVerify
// while the page is held back too.
func (c *Client) Search(keyword string) Pager[Video] {
	type entry struct {
		Aweme *aweme `json:"aweme_info"`
	}
	return searchPager(c, searchPath, func(offset int) string { return searchQuery(keyword, offset) }, func(es []entry) []Video {
		var list []aweme
		for _, e := range es {
			if e.Aweme != nil {
				list = append(list, *e.Aweme)
			}
		}
		return videos(list)
	})
}

const liveSearchPath = "/aweme/v1/web/live/search/"

func liveSearchQuery(keyword string, offset int) string {
	return fmt.Sprintf("search_channel=aweme_live&keyword=%s&search_source=normal_search&query_correct_type=1&is_filter_search=0&from_group_id=&offset=%d&count=15&list_type=single", url.QueryEscape(keyword), offset)
}

// SearchLiveVerifyPath is SearchLive's first page as the app's page asks it.
func SearchLiveVerifyPath(keyword string) string {
	return pagePath(liveSearchPath, liveSearchQuery(keyword, 0))
}

// SearchLive pages through the rooms on air found for keyword, as the search
// page's 直播 tab lists them: each entry's rawdata is the room as the live
// list has it, stream_url included (seen 2026-12-03). It needs a login and
// passes verification as Search does.
func (c *Client) SearchLive(keyword string) Pager[Video] {
	type entry struct {
		Type  int
		Lives struct {
			Raw string `json:"rawdata"`
		}
	}
	return searchPager(c, liveSearchPath, func(offset int) string { return liveSearchQuery(keyword, offset) }, func(es []entry) []Video {
		var out []Video
		for _, e := range es {
			if e.Type != 1 {
				continue
			}
			if v, ok := room([]byte(e.Lives.Raw), false); ok {
				out = append(out, v)
			}
		}
		return out
	})
}

// searchPager pages through a search endpoint by the cursor each page gives
// the next; later pages carry the search_id the first one returned. keep
// turns a page's entries into what it shows.
func searchPager[T any](c *Client, path string, query func(offset int) string, keep func([]T) []Video) Pager[Video] {
	offset, id := 0, ""
	return pager(func() ([]Video, bool, error) {
		var r struct {
			status
			Data    []T
			HasMore int `json:"has_more"`
			Cursor  int `json:"cursor"`
			Extra   struct {
				LogID string `json:"logid"`
			}
			Nil struct {
				Type string `json:"search_nil_type"`
			} `json:"search_nil_info"`
		}
		q := query(offset)
		if id != "" {
			q += "&search_id=" + url.QueryEscape(id)
		}
		if err := c.getJSONOrPage(path, q, &r); err != nil {
			if r.Code == statusSearchNeedsLogin {
				return nil, false, ErrNeedLogin
			}
			return nil, false, err
		}
		if r.Nil.Type == "verify_check" {
			return nil, false, ErrVerify
		}
		more := r.HasMore != 0 && r.Cursor > offset
		offset = r.Cursor
		if id == "" {
			id = r.Extra.LogID
		}
		return keep(r.Data), more, nil
	})
}

// SearchUsers returns the first accounts found for keyword, as 综合's row of
// users atop the videos.
func (c *Client) SearchUsers(keyword string) ([]User, error) {
	var r struct {
		status
		List []struct {
			U profile `json:"user_info"`
		} `json:"user_list"`
	}
	q := "search_channel=aweme_user_web&search_source=normal_search&query_correct_type=1&is_filter_search=0&from_group_id=&offset=0&count=10&keyword=" + url.QueryEscape(keyword)
	if err := c.getJSON("/aweme/v1/web/discover/search/", q, &r); err != nil {
		return nil, err
	}
	out := make([]User, len(r.List))
	for i, x := range r.List {
		out[i] = x.U.user()
	}
	return out, nil
}

// Suggest returns what the search box suggests for what is typed in it.
func (c *Client) Suggest(keyword string) ([]string, error) {
	var r struct {
		status
		List []struct{ Content string } `json:"sug_list"`
	}
	if err := c.getJSON("/aweme/v1/web/search/sug/", "source=aweme_video_web&history_list=&keyword="+url.QueryEscape(keyword), &r); err != nil {
		return nil, err
	}
	var out []string
	for _, s := range r.List {
		if s.Content != "" {
			out = append(out, s.Content)
		}
	}
	return out, nil
}

// Profile reads the account with the given sec_uid: its counts, 抖音号 and region.
func (c *Client) Profile(secUID string) (User, error) {
	var r struct {
		status
		User profile
	}
	q := "publish_video_strategy_type=2&source=channel_pc_web&personal_center_strategy=1&sec_user_id=" + url.QueryEscape(secUID)
	if err := c.getJSON("/aweme/v1/web/user/profile/other/", q, &r); err != nil {
		return User{}, err
	}
	if r.User.SecUID == "" {
		return User{}, errors.New("dy: no such account")
	}
	return r.User.user(), nil
}

// profile is an account as the profile and the user search give it.
type profile struct {
	SecUID       string `json:"sec_uid"`
	Nickname     string
	Signature    string
	Avatar       addr `json:"avatar_thumb"`
	Following    int  `json:"following_count"`
	Followers    int  `json:"follower_count"`
	Liked        int  `json:"total_favorited"`
	Works        int  `json:"aweme_count"`
	Saves        int  `json:"favoriting_count"`
	UID          string
	UniqueID     string          `json:"unique_id"`
	ShortID      string          `json:"short_id"`
	Place        string          `json:"ip_location"`
	FollowStatus int             `json:"follow_status"`
	LiveStatus   int             `json:"live_status"`
	RoomID       string          `json:"room_id_str"`
	RoomData     json.RawMessage `json:"room_data"`
}

func (p profile) user() User {
	handle := p.UniqueID
	if handle == "" {
		handle = p.ShortID
	}
	u := User{ID: p.SecUID, Name: p.Nickname, Signature: p.Signature, Avatar: p.Avatar.first(), Works: p.Works, Saves: p.Saves,
		Following: p.Following, Followers: p.Followers, Liked: p.Liked, UID: p.UID,
		Handle: handle, Place: strings.TrimPrefix(p.Place, "IP属地："), FollowStatus: p.FollowStatus}
	if p.LiveStatus != 1 || len(p.RoomData) == 0 {
		return u
	}
	raw := []byte(p.RoomData)
	if raw[0] == '"' {
		var data string
		if json.Unmarshal(raw, &data) != nil {
			return u
		}
		raw = []byte(data)
	}
	if v, ok := decodeRoom(raw, false); ok && v.Live.WebRID != "" {
		if v.Live.RoomID == "" && p.RoomID != "0" {
			v.Live.RoomID = p.RoomID
		}
		v.ID = "live:" + firstNonEmpty(v.Live.RoomID, v.Live.WebRID)
		v.Author, v.AuthorID, v.AuthorUID, v.Avatar = u.Name, u.ID, u.UID, u.Avatar
		v.AuthorFollow = u.FollowStatus
		u.Live = &v
	}
	return u
}

// Posts pages through a user's videos, with their pinned posts first.
func (c *Client) Posts(secUID string) Pager[Video] {
	return c.posts(secUID, "&publish_video_strategy_type=2")
}

// MyPosts pages through the logged-in user's own videos, whose secUID it
// takes: with the strategy the web page asks others' with, they come back
// none (8 against 0 on 2026-11-16).
func (c *Client) MyPosts(secUID string) Pager[Video] { return c.posts(secUID, "") }

func (c *Client) posts(secUID, strategy string) Pager[Video] {
	var cursor int64
	return pager(func() ([]Video, bool, error) {
		var r struct {
			awemeList
			HasMore int   `json:"has_more"`
			Cursor  int64 `json:"max_cursor"`
		}
		q := fmt.Sprintf("sec_user_id=%s&max_cursor=%d&count=18&locate_query=false&show_live_replay_strategy=1&need_time_list=1&time_list_query=0&whale_cut_token=&cut_version=1%s", url.QueryEscape(secUID), cursor, strategy)
		if err := c.getJSON("/aweme/v1/web/aweme/post/", q, &r); err != nil {
			return nil, false, err
		}
		more := r.HasMore != 0 && r.Cursor != cursor
		cursor = r.Cursor
		return videos(r.List), more, nil
	})
}

// User is an account in a list such as the ones a user follows.
type User struct {
	ID, Name, Signature string // ID is the sec_uid
	Avatar              string // the picture's address

	Following, Followers, Liked int    // the counts of a profile, which Self and Profile fill in
	Works, Saves                int    // its videos and its 收藏, which the same fill in
	UID                         string // the numeric ID, which Self and Profile fill in
	Handle, Place               string // 抖音号 and IP属地, which the same fill in
	FollowStatus                int    // 0: not following, 1: following, 2: mutual
	Live                        *Video // a room the account is broadcasting in now
}

// Self returns the logged-in user.
func (c *Client) Self() (User, error) {
	var r struct {
		status
		User profile // the same profile another account's is read from
	}
	if err := c.getJSON("/aweme/v1/web/user/profile/self/", "", &r); err != nil {
		return User{}, err
	}
	if r.User.SecUID == "" {
		return User{}, ErrNeedLogin
	}
	return r.User.user(), nil
}

// Following pages through the accounts secUID follows.
func (c *Client) Following(secUID string) Pager[User] {
	offset := 0
	return pager(func() ([]User, bool, error) {
		var r struct {
			status
			List    []profile `json:"followings"`
			HasMore bool      `json:"has_more"`
		}
		q := fmt.Sprintf("user_id=&sec_user_id=%s&offset=%d&min_time=0&max_time=0&count=20&source_type=4&gps_access=0&address_book_access=0", url.QueryEscape(secUID), offset)
		if err := c.getJSON("/aweme/v1/web/user/following/list/", q, &r); err != nil {
			return nil, false, err
		}
		out := make([]User, len(r.List))
		for i, u := range r.List {
			out[i] = u.user()
		}
		offset += len(out)
		return out, r.HasMore && len(out) > 0, nil
	})
}

// Followers pages through the accounts following secUID, newest first, each
// page from the min_time the last one answered. The first page can come back
// empty with more to come (seen 2026-12-02): its min_time is where the list
// starts.
func (c *Client) Followers(secUID string) Pager[User] {
	var maxTime int64
	sourceType := 2
	return pager(func() ([]User, bool, error) {
		var r struct {
			status
			List    []profile `json:"followers"`
			HasMore bool      `json:"has_more"`
			MinTime int64     `json:"min_time"`
		}
		q := fmt.Sprintf("user_id=&sec_user_id=%s&offset=0&min_time=0&max_time=%d&count=20&source_type=%d&gps_access=0&address_book_access=0", url.QueryEscape(secUID), maxTime, sourceType)
		if err := c.getJSON("/aweme/v1/web/user/follower/list/", q, &r); err != nil {
			return nil, false, err
		}
		out := make([]User, len(r.List))
		for i, p := range r.List {
			out[i] = p.user()
		}
		more := r.HasMore && r.MinTime != 0 && r.MinTime != maxTime
		maxTime, sourceType = r.MinTime, 1
		return out, more, nil
	})
}

// CommentPic is a picture or sticker carried by a comment.
type CommentPic struct {
	Thumb   string // medium or thumbnail URL for the comment list
	Origin  string // full-resolution (or animated) URL for viewing
	Sticker bool
}

// Full returns Origin if present, otherwise Thumb.
func (p CommentPic) Full() string {
	if p.Origin != "" {
		return p.Origin
	}
	return p.Thumb
}

// Comment is a comment on a video, or a reply to one.
type Comment struct {
	ID, Author, Text, Place string // Place is the region Douyin shows, as 广东
	AuthorID                string // the commenter's sec_uid, for opening their profile
	AuthorHandle            string // uniqueId / @handle (TikTok profile fallback)
	Avatar                  string // the author's picture
	ReplyTo                 string // in a reply to a reply, whom it answers
	ReplyToID               string // the answered user's sec_uid, when Douyin includes it
	Likes, Replies          int
	Time                    time.Time
	Liked                   bool         // the user logged in has liked it
	Pics                    []CommentPic // pictures it carries, its images then its sticker; Text has its [表情] (Emojis)
	Links                   []CommentLink
}

// comment is a comment as the lists give it.
type comment struct {
	CID   string
	Text  string
	Extra []commentExtra `json:"text_extra"`
	User  struct {
		Nickname string
		SecUID   string `json:"sec_uid"`
		Avatar   addr   `json:"avatar_thumb"`
	}
	Likes         int    `json:"digg_count"`
	Replies       int    `json:"reply_comment_total"`
	Time          int64  `json:"create_time"`
	Place         string `json:"ip_label"`
	ReplyTo       string `json:"reply_to_username"`
	ReplyToSecUID string `json:"reply_to_user_sec_id"`
	Digged        int    `json:"user_digged"`
	Images        []struct {
		Medium addr `json:"medium_url"`
		Thumb  addr `json:"thumb_url"`
		Origin addr `json:"origin_url"`
	} `json:"image_list"`
	Sticker *struct {
		Static  addr `json:"static_url"` // a GIF, animated or not
		Animate addr `json:"animate_url"`
	}
}

func (x comment) comment() Comment {
	cm := Comment{ID: x.CID, Author: x.User.Nickname, AuthorID: x.User.SecUID, Avatar: x.User.Avatar.first(), Text: x.Text, Place: x.Place,
		ReplyTo: x.ReplyTo, ReplyToID: x.ReplyToSecUID,
		Likes: x.Likes, Replies: x.Replies, Time: time.Unix(x.Time, 0), Liked: x.Digged != 0, Links: x.links()}
	for _, im := range x.Images {
		thumb := firstNonEmpty(im.Medium.first(), im.Thumb.first(), im.Origin.first())
		origin := firstNonEmpty(im.Origin.first(), thumb)
		if thumb != "" {
			cm.Pics = append(cm.Pics, CommentPic{Thumb: thumb, Origin: origin})
		}
	}
	if x.Sticker != nil {
		thumb := firstNonEmpty(x.Sticker.Static.first(), x.Sticker.Animate.first())
		origin := firstNonEmpty(x.Sticker.Animate.first(), thumb)
		if thumb != "" {
			cm.Pics = append(cm.Pics, CommentPic{Thumb: thumb, Origin: origin, Sticker: true})
		}
	}
	return cm
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// Emoji is a Douyin inline text emoji, as [微笑], in official display order.
type Emoji struct {
	Name string
	URL  string
}

// EmojiList returns Douyin's emojis in official order.
func (c *Client) EmojiList() ([]Emoji, error) {
	var r struct {
		status
		List []struct {
			Name string `json:"display_name"`
			URL  addr   `json:"emoji_url"`
		} `json:"emoji_list"`
	}
	if err := c.getJSON("/aweme/v1/web/emoji/list", "", &r); err != nil {
		return nil, err
	}
	out := make([]Emoji, 0, len(r.List))
	seen := make(map[string]bool, len(r.List))
	for _, e := range r.List {
		if u := e.URL.first(); e.Name != "" && u != "" && !seen[e.Name] {
			seen[e.Name] = true
			out = append(out, Emoji{Name: e.Name, URL: u})
		}
	}
	return out, nil
}

// Emojis are Douyin's emoji, the pictures of the names comments write them
// with, as [微笑].
func (c *Client) Emojis() (map[string]string, error) {
	list, err := c.EmojiList()
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(list))
	for _, e := range list {
		m[e.Name] = e.URL
	}
	return m, nil
}

// Comments pages through a video's comments, as Douyin orders them.
func (c *Client) Comments(videoID string) Pager[Comment] {
	const path = "/aweme/v1/web/comment/list/"
	cursor := 0
	return pager(func() ([]Comment, bool, error) {
		var r struct {
			status
			List    []comment `json:"comments"`
			Cursor  int       `json:"cursor"`
			HasMore int       `json:"has_more"`
		}
		q := fmt.Sprintf("aweme_id=%s&cursor=%d&count=20&item_type=0&insert_ids=&whale_cut_token=&cut_version=1&rcFT=", videoID, cursor)
		if err := c.getJSONOrPage(path, q, &r); err != nil {
			return nil, false, err
		}
		out := make([]Comment, len(r.List))
		for i, x := range r.List {
			out[i] = x.comment()
		}
		more := r.HasMore != 0 && r.Cursor > cursor
		cursor = r.Cursor
		return out, more, nil
	})
}

// Replies pages through the replies to a comment of a video. Their endpoint
// wants the ticket guard's headers (guard.go): without the material, or
// with it gone stale (an empty answer), the app's page gives it again and
// the endpoint is asked once more; if it still answers empty, it falls back
// to pageGet in the WebView. Held back for verification, it is ErrVerify
// (onPage).
func (c *Client) Replies(videoID, commentID string) Pager[Comment] {
	const path = "/aweme/v1/web/comment/list/reply/"
	cursor := 0
	return pager(func() ([]Comment, bool, error) {
		q := fmt.Sprintf("item_id=%s&comment_id=%s&cut_version=1&cursor=%d&count=20&item_type=0", videoID, commentID, cursor)
		var b []byte
		for try := 0; try < 2 && len(b) == 0; try++ {
			if c.onPage() {
				var err error
				if b, err = c.pageGet(path, q); err != nil {
					return nil, false, err
				}
				break
			}
			h, err := c.guardHeaders(path, c.now())
			if err == nil {
				if b, err = c.call("GET", path, q, "", h); err != nil {
					return nil, false, err
				}
			} else if !errors.Is(err, errNoGuard) {
				return nil, false, err
			}
			if len(b) == 0 && try == 0 {
				if err := c.RefreshGuard(); err != nil {
					if c.web != nil {
						c.KeepReplyPage()
						if b, err = c.pageGet(path, q); err != nil {
							return nil, false, err
						}
						break
					}
					return nil, false, err
				}
			}
		}
		if len(b) == 0 && c.web != nil {
			c.KeepReplyPage()
			var err error
			if b, err = c.pageGet(path, q); err != nil {
				return nil, false, err
			}
		}
		if len(b) == 0 {
			return nil, false, errors.New("抖音没给回复，可能要重新扫码登录")
		}
		var r struct {
			status
			List    []comment `json:"comments"`
			Cursor  int       `json:"cursor"`
			HasMore int       `json:"has_more"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, false, fmt.Errorf("dy: %s: %w", path, err)
		}
		if r.Code != 0 {
			return nil, false, fmt.Errorf("dy: %s: status %d", path, r.Code)
		}
		out := make([]Comment, len(r.List))
		for i, x := range r.List {
			out[i] = x.comment()
		}
		more := r.HasMore != 0 && r.Cursor > cursor
		cursor = r.Cursor
		return out, more, nil
	})
}

// Tab is a category of 精选, as its row of tabs names them.
type Tab struct {
	ID   int
	Name string
}

// Tabs are 精选's categories, in the page's order: the page has them in its
// code, with no endpoint to ask.
// shortcut: copied from www.douyin.com/jingxuan on 2026-11-15; read them from the page if they change often.
var Tabs = []Tab{{0, "全部"}, {100000, "公开课"}, {300205, "游戏"}, {300206, "二次元"}, {300209, "音乐"},
	{300215, "影视"}, {300204, "美食"}, {300213, "知识"}, {300214, "小剧场"}, {300216, "生活vlog"},
	{300207, "体育"}, {300221, "旅行"}, {300217, "亲子"}, {300220, "动物"}, {300219, "三农"},
	{300218, "汽车"}, {300222, "美妆穿搭"}}

// Picks pages through 精选's videos of the tab with the given ID, 0 for all.
func (c *Client) Picks(tab int) Pager[Video] {
	n := 0
	return pager(func() ([]Video, bool, error) {
		n++
		q := fmt.Sprintf("module_id=3003101&count=20&refresh_index=%d&refer_type=10&pull_type=%d&awemePcRecRawData=%%7B%%22is_client%%22%%3Afalse%%7D", n, min(n-1, 1)*2)
		if tab != 0 {
			q += "&tag_id=" + strconv.Itoa(tab)
		}
		var r struct {
			awemeList
			HasMore int `json:"has_more"`
		}
		if err := c.callJSON("POST", "/aweme/v2/web/module/feed/", q, "", &r); err != nil {
			return nil, false, err
		}
		return videos(r.List), r.HasMore != 0, nil
	})
}

// Danmaku is a bullet comment, shown At into its video.
type Danmaku struct {
	At   time.Duration
	Text string
}

// Danmaku returns the bullet comments of the video with the given ID and
// length that show from from to to; Douyin's page asks 32 seconds at a time.
func (c *Client) Danmaku(videoID string, length, from, to time.Duration) ([]Danmaku, error) {
	var r struct {
		status
		List []struct {
			Offset int64 `json:"offset_time"` // ms
			Text   string
		} `json:"danmaku_list"`
	}
	q := fmt.Sprintf("app_name=aweme&format=json&group_id=%s&item_id=%s&start_time=%d&end_time=%d&duration=%d",
		videoID, videoID, from.Milliseconds(), to.Milliseconds(), length.Milliseconds())
	if err := c.getJSON("/aweme/v1/web/danmaku/get_v2/", q, &r); err != nil {
		return nil, err
	}
	var out []Danmaku
	for _, d := range r.List {
		// The reply strays past the window now and then, which the next window brings again.
		if at := time.Duration(d.Offset) * time.Millisecond; at >= from && at < to {
			out = append(out, Danmaku{at, d.Text})
		}
	}
	return out, nil
}

// Notice is something someone did to the logged-in user: liked, commented,
// replied or followed. Text is what they wrote, or what they liked.
type Notice struct {
	User    User
	Action  string // as Douyin words it: 赞了你的作品, 关注了你…
	Text    string
	VideoID string
	Time    time.Time
}

type noticeUser struct {
	SecUID   string `json:"sec_uid"`
	Nickname string
	Avatar   addr `json:"avatar_thumb"`
}

func (u noticeUser) user() User {
	return User{ID: u.SecUID, Name: u.Nickname, Avatar: u.Avatar.first()}
}

// Notices pages through the logged-in user's notifications, newest first,
// leaving them unread.
func (c *Client) Notices() Pager[Notice] {
	var before int64 // 0: from now
	return pager(func() ([]Notice, bool, error) {
		var r struct {
			status
			List []struct {
				Type    int    `json:"type"`
				Time    int64  `json:"create_time"`
				VideoID string `json:"aweme_id"`
				Digg    struct {
					Type    int          `json:"digg_type"` // 1 a video, 3 a comment
					From    []noticeUser `json:"from_user"`
					Comment struct{ Text string }
					Aweme   struct{ Desc string }
				}
				Comment struct {
					Type    int `json:"comment_type"` // 2 a reply
					Comment struct {
						Text string
						User noticeUser
					}
				}
				Follow struct {
					From noticeUser `json:"from_user"`
				}
			} `json:"notice_list_v2"`
			HasMore int   `json:"has_more"`
			MaxTime int64 `json:"max_time"` // the oldest here: the next page's start
		}
		q := fmt.Sprintf("is_new_notice=1&is_mark_read=0&notice_group=960&count=20&min_time=0&max_time=%d", before)
		if err := c.getJSON("/aweme/v1/web/notice/", q, &r); err != nil {
			return nil, false, err
		}
		var out []Notice
		for _, x := range r.List {
			n := Notice{VideoID: x.VideoID, Time: time.Unix(x.Time, 0)}
			switch x.Type {
			case 41:
				if len(x.Digg.From) > 0 {
					n.User = x.Digg.From[0].user()
				}
				n.Action, n.Text = "赞了你的作品", x.Digg.Aweme.Desc
				if x.Digg.Type == 3 {
					n.Action, n.Text = "赞了你的评论", x.Digg.Comment.Text
				}
			case 31:
				n.User, n.Text = x.Comment.Comment.User.user(), x.Comment.Comment.Text
				n.Action = "评论了你的作品"
				if x.Comment.Type == 2 {
					n.Action = "回复了你的评论"
				}
			case 33:
				n.User, n.Action = x.Follow.From.user(), "关注了你"
			default: // others (mentions, system notices) wait until a client shows them
				continue
			}
			out = append(out, n)
		}
		more := r.HasMore != 0 && r.MaxTime != 0 && (before == 0 || r.MaxTime < before)
		before = r.MaxTime
		return out, more, nil
	})
}

// Unread counts the notifications not yet seen.
func (c *Client) Unread() (int, error) {
	var r struct {
		status
		Groups []struct{ Count int } `json:"notice_count"`
	}
	if err := c.getJSON("/aweme/v1/web/notice/count/", "is_new_notice=1&need_social_count=1", &r); err != nil {
		return 0, err
	}
	n := 0
	for _, g := range r.Groups {
		n += g.Count
	}
	return n, nil
}

// Hot is a term of Douyin's hot search list, and how hot it is; the list's
// first, pinned, has none.
type Hot struct {
	Word  string
	Value int
}

// HotSearch returns the hot search list, hottest first.
func (c *Client) HotSearch() ([]Hot, error) {
	var r struct {
		status
		Data struct {
			Words []struct {
				Word  string
				Value float64 `json:"hot_value"`
			} `json:"word_list"`
		}
	}
	if err := c.getJSON("/aweme/v1/web/hot/search/list/", "detail_list=1&source=6&main_billboard_count=5", &r); err != nil {
		return nil, err
	}
	out := make([]Hot, len(r.Data.Words))
	for i, w := range r.Data.Words {
		out[i] = Hot{w.Word, int(w.Value)}
	}
	return out, nil
}

// Liked pages through the videos the user with the given sec_uid has liked,
// the latest first: the logged-in user's own, or anyone's who shows them.
func (c *Client) Liked(secUID string) Pager[Video] {
	var cursor int64
	return pager(func() ([]Video, bool, error) {
		var r struct {
			awemeList
			Cursor  int64 `json:"max_cursor"`
			HasMore int   `json:"has_more"`
		}
		q := fmt.Sprintf("sec_user_id=%s&max_cursor=%d&min_cursor=0&whale_cut_token=&cut_version=1&count=18&publish_video_strategy_type=2", url.QueryEscape(secUID), cursor)
		if err := c.getJSON("/aweme/v1/web/aweme/favorite/", q, &r); err != nil {
			return nil, false, err
		}
		more := r.HasMore != 0 && r.Cursor != cursor
		cursor = r.Cursor
		return videos(r.List), more, nil
	})
}

// Related pages through the videos Douyin relates to the one with the given ID.
func (c *Client) Related(videoID string) Pager[Video] {
	var seen []string // asked not to come again
	n := 0
	return pager(func() ([]Video, bool, error) {
		n++
		var r struct {
			awemeList
			HasMore int `json:"has_more"`
		}
		q := fmt.Sprintf("aweme_id=%s&count=20&filterGids=%s&awemePcRecRawData=%%7B%%7D&sub_channel_id=0&refresh_index=%d",
			videoID, url.QueryEscape(strings.Join(seen, ",")), n)
		if err := c.getJSON("/aweme/v1/web/aweme/related/", q, &r); err != nil {
			return nil, false, err
		}
		vs := videos(r.List)
		for _, v := range vs {
			seen = append(seen, v.ID)
		}
		return vs, r.HasMore != 0 && len(r.List) > 0 && n < 10, nil
	})
}

// MixVideos pages through a series' videos, from its first episode.
func (c *Client) MixVideos(mixID string) Pager[Video] { return c.MixVideosFrom(mixID, 0) }

// MixVideosFrom pages through a series' videos from cursor, the number of
// episodes to skip.
func (c *Client) MixVideosFrom(mixID string, cursor int64) Pager[Video] {
	cursor = max(cursor, 0)
	return pager(func() ([]Video, bool, error) {
		var r struct {
			awemeList
			Cursor  int64 `json:"cursor"`
			HasMore int   `json:"has_more"`
		}
		if err := c.getJSON("/aweme/v1/web/mix/aweme/", fmt.Sprintf("mix_id=%s&cursor=%d&count=20", mixID, cursor), &r); err != nil {
			return nil, false, err
		}
		more := r.HasMore != 0 && r.Cursor != cursor
		cursor = r.Cursor
		return videos(r.List), more, nil
	})
}

// ResolveShortLink is where a v.douyin.com share link points, read off its
// redirects without loading the page at their end.
func (c *Client) ResolveShortLink(ctx context.Context, rawURL string) (string, error) {
	hc := *c.http
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u := rawURL
	for range 5 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", ua)
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		resp.Body.Close()
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			return u, nil
		}
		next, err := resp.Request.URL.Parse(loc)
		if err != nil {
			return "", err
		}
		if u = next.String(); !IsShortLink(u) {
			return u, nil
		}
	}
	return u, nil
}

// IsShortLink reports whether raw is a Douyin share short link (v.douyin.com).
func IsShortLink(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Host, "v.douyin.com")
}

// Video reads one video as it is now, the user's like and save of it included.
func (c *Client) Video(id string) (Video, error) {
	var r struct {
		status
		Aweme *aweme `json:"aweme_detail"`
	}
	if err := c.getJSON("/aweme/v1/web/aweme/detail/", "aweme_id="+id, &r); err != nil {
		return Video{}, err
	}
	if r.Aweme == nil {
		return Video{}, fmt.Errorf("dy: video %s not found", id)
	}
	vs := videos([]aweme{*r.Aweme})
	if len(vs) == 0 {
		return Video{}, fmt.Errorf("dy: video %s has nothing to play", id)
	}
	return vs[0], nil
}

// FollowFeed pages through the videos of the accounts the user follows, the
// latest first, as 关注 shows them.
func (c *Client) FollowFeed() Pager[Video] {
	return c.socialFeed("GET", "/aweme/v1/web/follow/feed/",
		"level=1&count=20&pull_type=0&aweme_ids=&room_ids=&webcast_sdk_version=170400&webcast_version_code=170400")
}

// FriendFeed pages through the videos of the user's friends, those who
// follow back, as 朋友 shows them.
// shortcut: its entries are read as 关注's are (data[].aweme); the account it was mapped on had no friends' videos to show the shape.
func (c *Client) FriendFeed() Pager[Video] {
	return c.socialFeed("POST", "/aweme/v1/web/familiar/feed/", "level=1&pull_type=0&address_book_access=2&gps_access=2")
}

// socialFeed pages through a feed of entries that each hold a video, by
// the cursor each page gives the next.
func (c *Client) socialFeed(method, path, query string) Pager[Video] {
	var cursor int64
	empty := 0
	return pager(func() ([]Video, bool, error) {
		var r struct {
			status
			Data []struct {
				Aweme *aweme
			}
			Cursor  int64
			HasMore int `json:"has_more"`
		}
		if err := c.callJSON(method, path, fmt.Sprintf("cursor=%d&%s", cursor, query), "", &r); err != nil {
			return nil, false, err
		}
		var list []aweme
		for _, d := range r.Data {
			if d.Aweme != nil {
				list = append(list, *d.Aweme)
			}
		}
		// A page can come empty with more said to come; a few of those in a row is the end.
		if len(list) == 0 {
			empty++
		} else {
			empty = 0
		}
		more := r.HasMore != 0 && r.Cursor != cursor && empty < 3
		cursor = r.Cursor
		return videos(list), more, nil
	})
}

// WatchLater pages through the videos the user put in 稍后再看, the latest
// first.
func (c *Client) WatchLater() Pager[Video] {
	offset := 0
	return pager(func() ([]Video, bool, error) {
		var r struct {
			status
			Items   []aweme
			HasMore bool `json:"has_more"`
		}
		if err := c.getJSON("/aweme/v1/web/watchlater/list/", fmt.Sprintf("offset=%d&list_type=0&operate_type=0", offset), &r); err != nil {
			return nil, false, err
		}
		offset += len(r.Items)
		return videos(r.Items), r.HasMore && len(r.Items) > 0, nil
	})
}

// Collected pages through the videos the user saved (收藏), the latest first.
func (c *Client) Collected() Pager[Video] {
	var cursor int64
	return pager(func() ([]Video, bool, error) {
		var r struct {
			awemeList
			Cursor  int64
			HasMore int `json:"has_more"`
		}
		if err := c.callJSON("POST", "/aweme/v1/web/aweme/listcollection/", "publish_video_strategy_type=2", fmt.Sprintf("count=10&cursor=%d", cursor), &r); err != nil {
			return nil, false, err
		}
		more := r.HasMore != 0 && r.Cursor != cursor
		cursor = r.Cursor
		return videos(r.List), more, nil
	})
}

// History pages through the videos the user watched (观看历史), the latest first.
func (c *Client) History() Pager[Video] {
	var cursor int64
	return pager(func() ([]Video, bool, error) {
		var r struct {
			awemeList
			Cursor  int64 `json:"max_cursor"`
			HasMore int   `json:"has_more"`
		}
		if err := c.getJSON("/aweme/v1/web/history/read/", fmt.Sprintf("max_cursor=%d&count=20", cursor), &r); err != nil {
			return nil, false, err
		}
		more := r.HasMore != 0 && r.Cursor != cursor
		cursor = r.Cursor
		return videos(r.List), more, nil
	})
}

// LiveRoom fetches fresh live room details and H.264 HLS streams for webRID
// from live.douyin.com/webcast/room/web/enter/.
func (c *Client) LiveRoom(ctx context.Context, webRID string) (Video, error) {
	if webRID == "" {
		return Video{}, errors.New("dy: empty live web_rid")
	}
	encoded := "aid=6383&app_name=douyin_web&live_id=1&device_platform=web&language=zh-CN&enter_from=web_live&cookie_enabled=true&screen_width=1920&screen_height=1080&browser_language=zh-CN&browser_platform=MacIntel&browser_name=Chrome&browser_version=131.0.0.0&web_rid=" + url.QueryEscape(webRID)
	address := "https://live.douyin.com/webcast/room/web/enter/?" + encoded + "&a_bogus=" + url.QueryEscape(c.signer.Sign(encoded, ""))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return Video{}, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", "https://live.douyin.com/"+webRID)
	if ck := c.cookies().cookie; ck != "" {
		req.Header.Set("Cookie", ck)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Video{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return Video{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Video{}, fmt.Errorf("dy: /webcast/room/web/enter/ %s", resp.Status)
	}
	if len(b) == 0 {
		return Video{}, errors.New("dy: /webcast/room/web/enter/: empty reply")
	}
	var r struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			RoomStatus int               `json:"room_status"`
			Data       []json.RawMessage `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return Video{}, fmt.Errorf("dy: /webcast/room/web/enter/: %w", err)
	}
	if r.StatusCode != 0 {
		return Video{}, fmt.Errorf("dy: /webcast/room/web/enter/: status %d", r.StatusCode)
	}
	if r.Data.RoomStatus != 0 {
		return Video{Live: &Live{WebRID: webRID, Ended: true}}, ErrLiveEnded
	}
	if len(r.Data.Data) == 0 {
		return Video{}, errors.New("dy: /webcast/room/web/enter/: missing room data")
	}
	var st struct {
		Status int `json:"status"`
	}
	if err := json.Unmarshal(r.Data.Data[0], &st); err != nil {
		return Video{}, fmt.Errorf("dy: /webcast/room/web/enter/: %w", err)
	}
	if st.Status != 2 {
		return Video{Live: &Live{WebRID: webRID, Ended: true}}, ErrLiveEnded
	}
	v, ok := room(r.Data.Data[0], true)
	if !ok {
		return Video{}, errors.New("dy: /webcast/room/web/enter/: no playable stream")
	}
	if v.Live.WebRID == "" {
		v.Live.WebRID = webRID
	}
	return v, nil
}

// FollowLive returns the live room previews shown above the followed feed.
func (c *Client) FollowLive() ([]Video, error) {
	var r struct {
		status
		Data []struct {
			WebRID string          `json:"web_rid"`
			Room   json.RawMessage `json:"data"`
		}
	}
	const body = "follow_session_id=0&need_pinned_info=0&enter_source=homepage_pc_followtop&source_key=web_homepage_follow_top&need_map=1"
	if err := c.callJSON("POST", "/webcast/feed/follow_top/", "webcast_sdk_version=170400&webcast_version_code=170400", body, &r); err != nil {
		return nil, err
	}
	var rooms []Video
	seen := make(map[string]bool, len(r.Data))
	for _, entry := range r.Data {
		v, ok := decodeRoom(entry.Room, true)
		if !ok {
			continue
		}
		v.Live.WebRID = firstNonEmpty(entry.WebRID, v.Live.WebRID)
		if v.Live.WebRID == "" || v.Author == "" || seen[v.Live.WebRID] {
			continue
		}
		seen[v.Live.WebRID] = true
		v.ID = "live:" + firstNonEmpty(v.Live.RoomID, v.Live.WebRID)
		rooms = append(rooms, v)
	}
	return rooms, nil
}

// LiveRooms pages through the rooms on air that the live list recommends.
// Each page is a fresh pick, which may repeat a room shown before; those
// are left out. Logged in, each page of 20 is all new; with no login the
// picks keep coming back to one pool and bring 1 to 6 new rooms a page
// (measured 2026-12-03), so a page of repeats does not end the list: three
// in a row do.
func (c *Client) LiveRooms() Pager[Video] {
	seen := map[string]bool{}
	stale := 0
	return pager(func() ([]Video, bool, error) {
		var r struct {
			status
			Data []struct {
				Type   int
				Pseudo bool            `json:"is_pseudo_living"`
				Room   json.RawMessage `json:"data"`
			}
		}
		q := "app_name=douyin_web&live_id=1&request_tag_from=web&need_map=1&liveid=1&is_draw=1&inner_from_drawer=0&custom_count=30" +
			"&action=load_more&action_type=loadmore&enter_source=web_homepage_hot_web_live_card&source_key=web_homepage_hot_web_live_card&maxtime=0"
		if err := c.getJSON("/webcast/feed/", q, &r); err != nil {
			return nil, false, err
		}
		var out []Video
		for _, d := range r.Data {
			if d.Type != 1 || d.Pseudo {
				continue
			}
			if v, ok := room(d.Room, true); ok && !seen[v.ID] {
				seen[v.ID] = true
				out = append(out, v)
			}
		}
		if len(out) > 0 {
			stale = 0
		} else {
			stale++
		}
		return out, stale < 3, nil
	})
}

// Image fetches a picture Douyin serves (a cover, an avatar), whose CDN wants
// the page's Referer as its videos' does.
func (c *Client) Image(u string) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", "https://www.douyin.com/")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("dy: image %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// Download saves a video to dst, telling progress, when not nil, how much
// of total (-1 unknown) it has. The CDN refuses a request without the
// Referer.
func (c *Client) Download(u, dst string, progress func(done, total int64)) error {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", "https://www.douyin.com/")
	var tr http.RoundTripper
	if c.http != nil {
		tr = c.http.Transport
	}
	resp, err := (&http.Client{Timeout: 5 * time.Minute, Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("dy: download %s", resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	_, err = CopyProgress(f, resp.Body, resp.ContentLength, progress)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst + ".part")
		return err
	}
	return os.Rename(dst+".part", dst)
}

// CopyProgress copies src to dst as io.Copy does, telling progress, when not
// nil, how much of total it has copied after each write.
func CopyProgress(dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	if progress == nil {
		return io.Copy(dst, src)
	}
	return io.Copy(io.MultiWriter(dst, &progressWriter{total: total, progress: progress}), src)
}

type progressWriter struct {
	done, total int64
	progress    func(done, total int64)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.done += int64(len(p))
	w.progress(w.done, w.total)
	return len(p), nil
}
