// Package bili implements a pure-Go client for Bilibili's Web APIs:
// buvid device fingerprint persistence, WBI 32-char signing, QR login with
// RSA-OAEP cookie auto-refresh, homepage recommend and v2 partition feeds,
// popular/ranking lists, search/suggest/hot words, video details (multi-P and
// UGC seasons), DASH + durl playback resolution, segmented protobuf danmaku
// decoding, AI/CC subtitles + chapters, comments, and full user interactions.
package bili

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"douyin/internal/media"
)

// flexInt64 unmarshals Bilibili JSON integer fields that may arrive as a JSON
// number, float, quoted numeric string ("1735000000"), Chinese count ("1.2万"),
// placeholder ("--", ""), or null without failing the entire response.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			*f = 0
			return nil
		}
		s = strings.TrimSpace(s)
		if s == "" || s == "-" || s == "--" {
			*f = 0
			return nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(n)
			return nil
		}
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			*f = flexInt64(v)
			return nil
		}
		*f = flexInt64(parseCNCount(s))
		return nil
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	if v, err := strconv.ParseFloat(string(b), 64); err == nil {
		*f = flexInt64(v)
		return nil
	}
	*f = 0
	return nil
}

// flexString unmarshals Bilibili JSON fields that may arrive as either a JSON
// string or a JSON number (e.g. PGC ratings like 9.7 vs "9.7").
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			*f = ""
			return nil
		}
		*f = flexString(s)
		return nil
	}
	*f = flexString(string(b))
	return nil
}

// Config configures a Bilibili Web API client.
type Config struct {
	ProfileDir  string       // directory for persistent bilibili-device.json & bilibili-session.json; "" keeps in memory
	Direct      bool         // bypass system proxy (recommended for CN Bilibili access)
	PreferH264  bool         // prefer H.264 AVC over HEVC/AV1 in DASH selection (Windows default)
	HTTPClient  *http.Client // optional override for tests
	BaseURL     string       // optional override for https://api.bilibili.com
	SuggestURL  string       // optional override for https://s.search.bilibili.com
	PassportURL string       // optional override for https://passport.bilibili.com
	WebURL      string       // optional override for https://www.bilibili.com
	LiveBaseURL string       // optional override for https://api.live.bilibili.com
}

// Partition describes a Bilibili homepage feed tab.
// ID == 0 represents the main personalized/public recommend feed; positive IDs
// are Bilibili v2 partition IDs used with /x/web-interface/region/feed/rcmd.
type Partition struct {
	ID   int
	Name string
}

// HomePartitions lists the Bilibili original web homepage partition tabs.
var HomePartitions = []Partition{
	{ID: 0, Name: "推荐"},
	{ID: 1005, Name: "动画"},
	{ID: 1008, Name: "游戏"},
	{ID: 1010, Name: "知识"},
	{ID: 1012, Name: "科技数码"},
	{ID: 1020, Name: "美食"},
	{ID: 1003, Name: "音乐"},
	{ID: 1007, Name: "鬼畜"},
	{ID: 1001, Name: "影视"},
	{ID: 1002, Name: "娱乐"},
	{ID: 1004, Name: "舞蹈"},
	{ID: 1009, Name: "资讯"},
	{ID: 1018, Name: "体育运动"},
	{ID: 1013, Name: "汽车"},
	{ID: 1014, Name: "时尚美妆"},
	{ID: 1024, Name: "动物"},
	{ID: 1029, Name: "vlog"},
	{ID: 1011, Name: "人工智能"},
	{ID: 1006, Name: "绘画"},
	{ID: 1021, Name: "小剧场"},
	{ID: 1019, Name: "手工"},
	{ID: 1022, Name: "旅游出行"},
	{ID: 1031, Name: "生活经验"},
}

// RankCategories lists Bilibili /x/web-interface/ranking/v2 partition boards.
var RankCategories = []Partition{
	{ID: 0, Name: "全站"},
	{ID: 1, Name: "动画"},
	{ID: 4, Name: "游戏"},
	{ID: 36, Name: "知识"},
	{ID: 188, Name: "科技"},
	{ID: 211, Name: "美食"},
	{ID: 3, Name: "音乐"},
	{ID: 129, Name: "舞蹈"},
	{ID: 160, Name: "生活"},
	{ID: 119, Name: "鬼畜"},
	{ID: 181, Name: "影视"},
	{ID: 5, Name: "娱乐"},
	{ID: 234, Name: "运动"},
	{ID: 223, Name: "汽车"},
	{ID: 217, Name: "动物圈"},
	{ID: 155, Name: "时尚"},
}

// Account holds the signed-in Bilibili user profile.
type Account struct {
	MID      int64   `json:"mid"`
	Name     string  `json:"name"`
	Avatar   string  `json:"avatar"`
	Level    int     `json:"level"`
	VIPType  int     `json:"vip_type"`
	VIPLabel string  `json:"vip_label"`
	Coins    float64 `json:"coins"`
}

// IsVIP reports whether the account holds an active Bilibili Big VIP tier.
func (a Account) IsVIP() bool {
	return a.VIPType > 0
}

// Session persists authenticated Bilibili Web cookies and refresh token.
type Session struct {
	SESSDATA      string  `json:"sessdata"`
	BiliJCT       string  `json:"bili_jct"`
	DedeUserID    string  `json:"dede_user_id"`
	DedeUserIDMd5 string  `json:"dede_user_id_ckmd5"`
	RefreshToken  string  `json:"refresh_token"`
	Account       Account `json:"account"`
}

// QRCode holds a freshly generated Web login QR code.
type QRCode struct {
	URL string
	Key string
}

// QRStatus describes the polling state of a Web login QR code.
type QRStatus int

const (
	QRWaiting QRStatus = iota // 86101: waiting for scan
	QRScanned                 // 86090: scanned, waiting confirmation on phone
	QRExpired                 // 86038: expired
	QRSuccess                 // 0: authenticated
)

// QRPollResult is returned by QRPoll.
type QRPollResult struct {
	Status  QRStatus
	Message string
	Account Account
}

// Author is a Bilibili uploader (UP主).
type Author struct {
	MID    int64
	Name   string
	Avatar string
}

// Stat holds video engagement counters.
type Stat struct {
	View     int64
	Danmaku  int64
	Reply    int64
	Like     int64
	Coin     int64
	Favorite int64
	Share    int64
}

// Video represents one Bilibili video card or archive metadata.
type Video struct {
	AID        int64
	BVID       string
	CID        int64
	Title      string
	Cover      string
	Duration   time.Duration
	PubDate    time.Time
	PubText    string // optional human time fallback (e.g. "2小时前") when PubDate is zero
	Owner      Author
	Stat       Stat
	Desc       string
	TName      string
	RcmdReason string
}

// Page is one part (分P) of a multi-part Bilibili video.
type Page struct {
	CID      int64
	Index    int
	Part     string
	Duration time.Duration
	Width    int
	Height   int
}

// SeasonEpisode is one video inside a UGC collection (合集).
type SeasonEpisode struct {
	AID      int64
	BVID     string
	CID      int64
	Title    string
	Cover    string
	Duration time.Duration
}

// Season represents a Bilibili UGC collection (ugc_season).
type Season struct {
	ID       int64
	Title    string
	Episodes []SeasonEpisode
}

// VideoDetail is the full metadata returned by /x/web-interface/wbi/view.
type VideoDetail struct {
	Video
	Pages  []Page
	Season *Season
}

// QualityOption is one selectable stream definition advertised by playurl.
type QualityOption struct {
	QN        int
	Label     string
	NeedLogin bool
	NeedVIP   bool
}

// DASHMedia describes one DASH video or audio track from playurl.
type DASHMedia struct {
	ID         int
	URLs       []string // ordered primary + backup CDN URLs
	Bandwidth  int
	Codecs     string
	CodecID    int // 7=AVC, 12=HEVC, 13=AV1
	Width      int
	Height     int
	FrameRate  string
	InitRange  string
	IndexRange string
}

// DASHStream holds the selected split-track video and optional audio streams.
type DASHStream struct {
	Video DASHMedia
	Audio *DASHMedia
}

// Playback is a resolved playable media stream for one video part.
type Playback struct {
	BVID            string
	CID             int64
	Quality         int
	QualityLabel    string
	AcceptQualities []QualityOption
	URL             string
	BackupURLs      []string
	DASH            *DASHStream
	FallbackDASH    []*DASHStream // ordered fallback codec/quality candidates if primary DASH fails
	DurlURL         string        // optional single-file MP4/FLV fallback when present alongside DASH
	DurlBackupURLs  []string
	Duration        time.Duration
	MediaHeaders    map[string]string
	Loudness        media.LoudnessMeta // from playurl's volume (measured_i, measured_tp)
}

// Danmaku is one bullet comment decoded from /x/v2/dm/web/seg.so.
type Danmaku struct {
	ID    int64
	At    time.Duration
	Mode  int    // 1/2/3 scrolling, 4 bottom, 5 top
	Color uint32 // 0xRRGGBB
	Text  string
}

// SubtitleTrack is one AI/CC subtitle track advertised by /x/player/wbi/v2.
type SubtitleTrack struct {
	ID    int64
	Lang  string
	Label string
	URL   string
}

// SubtitleCue is one timed subtitle line.
type SubtitleCue struct {
	From time.Duration
	To   time.Duration
	Text string
}

// Chapter is one video chapter marker (view_point) on the progress bar.
type Chapter struct {
	From  time.Duration
	To    time.Duration
	Title string
	Image string
}

// PlayerInfo holds subtitles, chapters, and cloud resume time from /x/player/wbi/v2.
type PlayerInfo struct {
	Subtitles         []SubtitleTrack
	NeedLoginSubtitle bool
	Chapters          []Chapter
	LastPlayTime      time.Duration
}

// VideoRelation reports the signed-in user's like, coin, and favorite state.
type VideoRelation struct {
	Liked     bool
	Coins     int
	Favorited bool
}

// FavFolder is one user favorite collection folder.
type FavFolder struct {
	ID       int64
	Title    string
	Count    int
	Contains bool
}

// Comment is a Bilibili video comment or reply.
type Comment struct {
	RPID   int64
	MID    int64
	Author string
	Avatar string
	Level  int
	VIP    bool // an active 大会员, whose name Bilibili shows in pink
	Pinned bool // the uploader pinned it above the others
	// ReplyTo is whom a reply answers ("回复 @name :"), which Content no
	// longer starts with.
	ReplyTo        string
	ReplyToMID     int64
	Content        string
	Segments       []CommentSegment // Content split into text, emotes and mentions; empty for plain text
	Pictures       []CommentPicture
	Likes          int64
	Liked          bool
	ReplyCount     int64
	Created        time.Time
	Location       string
	PreviewReplies []Comment
}

type CommentSegmentKind uint8

const (
	SegmentText CommentSegmentKind = iota
	SegmentEmote
	SegmentMention
	SegmentURL    // a web address or video Text names, where URL points when set
	SegmentSearch // a word Bilibili links to its search, Text being it
)

// CommentSegment is a run of a comment's text: plain, an emote such as
// [doge] drawn from URL, or an @mention of the user MID.
type CommentSegment struct {
	Kind CommentSegmentKind
	Text string
	URL  string
	MID  int64
}

// CommentPicture is a picture attached to a comment.
type CommentPicture struct {
	URL           string
	Width, Height int
}

// CommentPage is a cursor- or page-paginated slice of comments.
type CommentPage struct {
	Items        []Comment
	NextOffset   string
	HasMore      bool
	Total        int64
	GuestLimited bool
}

// HotWord is one trending search query from /x/web-interface/wbi/search/square.
type HotWord struct {
	Keyword  string
	ShowName string
}

// --- Phase 3 Types: Dynamic, Library, Space, Live, and PGC ---

// DynamicPage is a cursor-paginated page of followed uploaders' video updates.
type DynamicPage struct {
	Items      []Video
	NextOffset string
	HasMore    bool
}

// HistoryCursor tracks Bilibili watch history pagination.
type HistoryCursor struct {
	Max      int64
	ViewAt   int64
	Business string
}

// HistoryItem is one entry from /x/web-interface/history/cursor.
type HistoryItem struct {
	Video     Video
	Progress  time.Duration // < 0 means finished watching
	ViewAt    time.Time
	PartTitle string
	Business  string // "archive" or "pgc"
	SeasonID  int64
	EPID      int64
}

// HistoryPage is one page of watch history items.
type HistoryPage struct {
	Items   []HistoryItem
	Next    HistoryCursor
	HasMore bool
}

// SpaceProfile holds an uploader's public profile card and stats.
type SpaceProfile struct {
	MID          int64
	Name         string
	Avatar       string
	Sign         string
	Level        int
	VIPLabel     string
	Official     string
	Fans         int64
	Following    int64
	Likes        int64
	ArchiveCount int64
	IsFollowing  bool
}

// SearchUser is one uploader search result from search_type=bili_user.
type SearchUser struct {
	MID    int64
	Name   string
	Avatar string
	Sign   string
	Fans   int64
	Videos int64
	Level  int
}

// LiveRoom is one Bilibili live streaming room card or metadata record.
type LiveRoom struct {
	RoomID         int64
	UID            int64
	Title          string
	UName          string
	Face           string
	Cover          string
	AreaName       string
	ParentAreaName string
	Online         int64
	LiveStatus     int // 0=offline, 1=live, 2=round/replay
}

// LiveQuality describes one selectable live stream quality tier.
type LiveQuality struct {
	QN    int
	Label string
}

// LivePlayback holds resolved HLS/stream URLs for a live room.
type LivePlayback struct {
	RoomID          int64
	Title           string
	UName           string
	Face            string
	AreaName        string
	Online          int64
	LiveStatus      int
	Quality         int
	QualityLabel    string
	AcceptQualities []LiveQuality
	URLs            []string
	MediaHeaders    map[string]string
}

// LiveDanmuHost is one WebSocket endpoint from getDanmuInfo.
type LiveDanmuHost struct {
	Host    string
	WSSPort int
}

// LiveDanmuInfo holds the WebSocket token and host list for a live room.
type LiveDanmuInfo struct {
	Token string
	Hosts []LiveDanmuHost
}

// LiveEventKind identifies a real-time Bilibili live room message type.
type LiveEventKind uint8

const (
	LiveEventDanmaku LiveEventKind = iota
	LiveEventGift
	LiveEventSuperChat
	LiveEventInteract
	LiveEventPopularity
	LiveEventStatus
)

// LiveEvent is one decoded real-time event from the live danmaku WebSocket.
type LiveEvent struct {
	Kind       LiveEventKind
	User       string
	Text       string
	GiftName   string
	GiftNum    int
	PriceCNY   float64
	Color      uint32
	Popularity uint32
}

// PGCCategories lists the Bilibili PGC index tabs (番剧/国创/纪录片/电影/电视剧).
var PGCCategories = []Partition{
	{ID: 1, Name: "番剧"},
	{ID: 4, Name: "国创"},
	{ID: 3, Name: "纪录片"},
	{ID: 2, Name: "电影"},
	{ID: 5, Name: "电视剧"},
	{ID: 7, Name: "综艺"},
}

// PGCEpisode is one episode inside a Bilibili Bangumi / Movie / Documentary season.
type PGCEpisode struct {
	EPID      int64
	AID       int64
	CID       int64
	BVID      string
	Title     string
	LongTitle string
	Cover     string
	Badge     string
	Duration  time.Duration
}

// PGCSeason holds a Bilibili PGC season card or full season detail.
type PGCSeason struct {
	SeasonID   int64
	MediaID    int64
	Title      string
	Cover      string
	Badge      string
	IndexShow  string
	Score      string
	Evaluate   string
	Areas      string
	SeasonType string
	Episodes   []PGCEpisode
}

// Service defines the Bilibili operations consumed by the UI layer.
type Service interface {
	// Read feeds & metadata
	Recommend(ctx context.Context, freshIdx int) ([]Video, error)
	RegionFeed(ctx context.Context, tid int, page int) ([]Video, bool, error)
	Popular(ctx context.Context, page int) ([]Video, bool, error)
	Ranking(ctx context.Context, rid int) ([]Video, error)
	Search(ctx context.Context, keyword string, page int) ([]Video, bool, error)
	Suggest(ctx context.Context, term string) ([]string, error)
	HotSearch(ctx context.Context) ([]HotWord, error)
	VideoDetail(ctx context.Context, bvid string) (VideoDetail, error)
	Related(ctx context.Context, bvid string) ([]Video, error)
	PlayURL(ctx context.Context, bvid string, cid int64, qn int) (Playback, error)
	Danmaku(ctx context.Context, cid int64, duration time.Duration) ([]Danmaku, error)
	Comments(ctx context.Context, aid int64, offset string, sortMode int) (CommentPage, error)
	Replies(ctx context.Context, aid, rootRPID int64, page int) (CommentPage, error)
	FetchImage(ctx context.Context, rawURL string) ([]byte, error)
	ResolveShortLink(ctx context.Context, rawURL string) (string, error)
	MediaClient() *http.Client

	// Authentication & session refresh
	LoggedIn() bool
	CurrentAccount() Account
	NavAccount(ctx context.Context) (Account, bool, error)
	QRGenerate(ctx context.Context) (QRCode, error)
	QRPoll(ctx context.Context, key string) (QRPollResult, error)
	CheckAndRefreshCookie(ctx context.Context) (bool, error)
	Logout(ctx context.Context) error

	// Subtitles & chapters
	PlayerInfo(ctx context.Context, bvid string, cid int64) (PlayerInfo, error)
	FetchSubtitle(ctx context.Context, rawURL string) ([]SubtitleCue, error)

	// Interactions & watch history
	VideoRelation(ctx context.Context, bvid string) (VideoRelation, error)
	AuthorRelation(ctx context.Context, mid int64) (bool, error)
	LikeVideo(ctx context.Context, bvid string, like bool) error
	CoinVideo(ctx context.Context, bvid string, count int, alsoLike bool) error
	TripleVideo(ctx context.Context, bvid string) (VideoRelation, error)
	FavFolders(ctx context.Context, aid int64) ([]FavFolder, error)
	FavoriteVideo(ctx context.Context, aid int64, addIDs, delIDs []int64) error
	FollowAuthor(ctx context.Context, mid int64, follow bool) error
	PostComment(ctx context.Context, aid, rootRPID, parentRPID int64, message string) (Comment, error)
	LikeComment(ctx context.Context, aid, rpid int64, like bool) error
	SendDanmaku(ctx context.Context, aid, cid int64, at time.Duration, text string, color uint32, mode int) (int64, error)
	ReportProgress(ctx context.Context, aid, cid int64, progress time.Duration) error

	// Phase 3: Dynamic, Library, UP Space, Multi-Search, Live, and PGC
	DynamicVideos(ctx context.Context, offset string) (DynamicPage, error)
	History(ctx context.Context, cursor HistoryCursor) (HistoryPage, error)
	FavResources(ctx context.Context, folderID int64, page int) ([]Video, bool, error)
	WatchLater(ctx context.Context) ([]Video, error)
	AddWatchLater(ctx context.Context, bvid string) error
	RemoveWatchLater(ctx context.Context, aid int64) error
	SpaceProfile(ctx context.Context, mid int64) (SpaceProfile, error)
	SpaceVideos(ctx context.Context, mid int64, page int, order, fallbackAuthor string) (items []Video, hasMore bool, guestFallback bool, err error)
	SearchUsers(ctx context.Context, keyword string, page int) ([]SearchUser, bool, error)
	SearchPGC(ctx context.Context, keyword string, page int) ([]PGCSeason, bool, error)
	SearchLive(ctx context.Context, keyword string, page int) ([]LiveRoom, bool, error)
	LiveRecommend(ctx context.Context, page int) ([]LiveRoom, bool, error)
	LiveRoomInfo(ctx context.Context, roomID int64) (LiveRoom, error)
	LivePlayURL(ctx context.Context, roomID int64, qn int) (LivePlayback, error)
	LiveDanmuInfo(ctx context.Context, roomID int64) (LiveDanmuInfo, error)
	LiveConnect(ctx context.Context, roomID int64, onEvent func(LiveEvent)) (func(), error)
	SendLiveDanmaku(ctx context.Context, roomID int64, msg string) error
	PGCIndex(ctx context.Context, seasonType int, page int) ([]PGCSeason, bool, error)
	PGCSeasonDetail(ctx context.Context, seasonID, epID int64) (PGCSeason, error)
	PGCPlayURL(ctx context.Context, epID, cid int64, qn int) (Playback, error)
}

var bvidPattern = regexp.MustCompile(`(?i)\bBV1[0-9A-Za-z]{9}\b`)

// ExtractBVID extracts a canonical BV1... video ID from user input (bare BVID
// or a bilibili.com video URL), preserving the exact case of the 9 suffix chars.
func ExtractBVID(raw string) string {
	m := bvidPattern.FindString(strings.TrimSpace(raw))
	if m == "" {
		return ""
	}
	return "BV" + m[2:]
}

// NormalizeImageURL converts protocol-relative and http:// Bilibili image URLs
// to https://.
func NormalizeImageURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		return "https:" + s
	}
	if strings.HasPrefix(s, "http://") {
		return "https://" + strings.TrimPrefix(s, "http://")
	}
	return s
}

// ResizeImageURL appends a Bilibili CDN resize suffix for hdslb.com/bfs/ images
// to avoid downloading multi-megabyte full-size covers for small cards.
func ResizeImageURL(raw string, width, height int) string {
	u := NormalizeImageURL(raw)
	if u == "" || width <= 0 || height <= 0 {
		return u
	}
	if !strings.Contains(u, "hdslb.com/bfs/") || strings.Contains(u, "@") || strings.Contains(u, "?") {
		return u
	}
	return u + "@" + itoa(width) + "w_" + itoa(height) + "h_1c.jpg"
}

// OrderMediaURLs deduplicates primary and backup CDN URLs and prefers official
// bilivideo mirrors ahead of slower or stricter PCDN / MCDN edges.
func OrderMediaURLs(primary string, backups []string) []string {
	var official, other []string
	seen := make(map[string]bool, 1+len(backups))
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		low := strings.ToLower(u)
		isPCDN := strings.Contains(low, "mcdn.bilivideo") ||
			strings.Contains(low, "szbdyd.com") ||
			strings.Contains(low, "mountaintoys.cn") ||
			!strings.Contains(low, "bilivideo.com")
		if !isPCDN {
			official = append(official, u)
		} else {
			other = append(other, u)
		}
	}
	add(primary)
	for _, b := range backups {
		add(b)
	}
	return append(official, other...)
}

// QualityLabel maps a Bilibili playurl qn value to its standard Chinese label.
func QualityLabel(qn int) string {
	switch qn {
	case 127:
		return "8K"
	case 126:
		return "杜比视界"
	case 125:
		return "HDR"
	case 120:
		return "4K"
	case 116:
		return "1080P60"
	case 112:
		return "1080P+"
	case 80:
		return "1080P"
	case 64:
		return "720P"
	case 32:
		return "480P"
	case 16:
		return "360P"
	default:
		if qn > 0 {
			return itoa(qn)
		}
		return "自动"
	}
}
