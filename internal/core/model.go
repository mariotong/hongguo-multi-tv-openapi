package core

import (
	"encoding/json"
	"time"
)

// The types here are the JSON of docs/tv-core-contract.md §5, field for
// field: the Kotlin app decodes them by these names.

// Mode is one of the seven modes, by the id the contract gives it.
type Mode string

const (
	ModeTVBox   Mode = "tvbox"
	ModeBili    Mode = "bili"
	ModeHongguo Mode = "hongguo"
	ModeRenren  Mode = "renren"
	ModeYouTube Mode = "youtube"
	ModeDouyin  Mode = "douyin"
	ModeTikTok  Mode = "tiktok"
)

// modes is every mode, in the order the TV shows them.
var modes = []Mode{ModeTVBox, ModeBili, ModeHongguo, ModeRenren, ModeYouTube, ModeDouyin, ModeTikTok}

func parseMode(s string) (Mode, bool) {
	for _, m := range modes {
		if string(m) == s {
			return m, true
		}
	}
	return "", false
}

type ModeInfo struct {
	ID          Mode   `json:"id"`
	Name        string `json:"name"`
	Label       string `json:"label"`
	AccentColor string `json:"accentColor"`
	IsVertical  bool   `json:"isVertical"`
	Ready       bool   `json:"ready"`
	SignedIn    bool   `json:"signedIn"`
	NeedsLogin  bool   `json:"needsLogin"`
	NeedsProxy  bool   `json:"needsProxy"`
}

// Aspect is a card's shape.
const (
	Aspect16x9 = "16:9"
	Aspect2x3  = "2:3"
	Aspect3x4  = "3:4"
	Aspect9x16 = "9:16"
)

type MediaCard struct {
	Source        Mode           `json:"source"`
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	Subtitle      string         `json:"subtitle"`
	Author        string         `json:"author"`
	AuthorID      string         `json:"authorId"`
	Cover         string         `json:"cover"`
	CoverFormat   string         `json:"coverFormat"`
	Aspect        string         `json:"aspect"`
	Badge         string         `json:"badge"`
	Score         string         `json:"score"`
	DurationSec   int            `json:"durationSec"`
	ProgressSec   int            `json:"progressSec"`
	Episode       int            `json:"episode"`
	TotalEpisodes int            `json:"totalEpisodes"`
	Ref           int64          `json:"ref"`
	IsLive        bool           `json:"isLive"`
	IsVertical    bool           `json:"isVertical"`
	WatchedAt     *time.Time     `json:"watchedAt"`
	Extra         map[string]any `json:"extra"`
}

type ChannelTab struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Kind  string `json:"kind"` // shelves grid short_feed live mine sources disk
}

type FilterOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type FilterGroup struct {
	Key     string         `json:"key"`
	Label   string         `json:"label"`
	Options []FilterOption `json:"options"`
}

type Shelf struct {
	ID      string      `json:"id"`
	Title   string      `json:"title"`
	Aspect  string      `json:"aspect"`
	Items   []MediaCard `json:"items"`
	HasMore bool        `json:"hasMore"`
	Cursor  string      `json:"cursor"`
}

type FeedPage struct {
	Hero       *MediaCard    `json:"hero"`
	Shelves    []Shelf       `json:"shelves"`
	Items      []MediaCard   `json:"items"`
	Filters    []FilterGroup `json:"filters"`
	NextCursor string        `json:"nextCursor"`
	HasMore    bool          `json:"hasMore"`
}

type Episode struct {
	Index       int            `json:"index"`
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Ref         int64          `json:"ref"`
	DurationSec int            `json:"durationSec"`
	URL         string         `json:"url"`
	Extra       map[string]any `json:"extra"`
}

type Route struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Episodes []Episode `json:"episodes"`
}

type Detail struct {
	Card               MediaCard   `json:"card"`
	Description        string      `json:"description"`
	Tags               []string    `json:"tags"`
	Year               string      `json:"year"`
	Area               string      `json:"area"`
	Actors             []string    `json:"actors"`
	Routes             []Route     `json:"routes"`
	ResumeRouteID      string      `json:"resumeRouteId"`
	ResumeEpisodeIndex int         `json:"resumeEpisodeIndex"`
	ResumePositionSec  int         `json:"resumePositionSec"`
	Related            []MediaCard `json:"related"`
	CanCollect         bool        `json:"canCollect"`
	Collected          bool        `json:"collected"`
	CanFollow          bool        `json:"canFollow"`
	Followed           bool        `json:"followed"`
}

type Comment struct {
	ID         string `json:"id"`
	Author     string `json:"author"`
	Avatar     string `json:"avatar"`
	Text       string `json:"text"`
	TimeText   string `json:"timeText"`
	LikeCount  int64  `json:"likeCount"`
	ReplyCount int64  `json:"replyCount"`
}

type CommentPage struct {
	Items      []Comment `json:"items"`
	NextCursor string    `json:"nextCursor"`
	HasMore    bool      `json:"hasMore"`
	Total      int64     `json:"total,omitempty"`
}

type PlayRequest struct {
	Source       Mode           `json:"source"`
	ID           string         `json:"id"`
	RouteID      string         `json:"routeId"`
	EpisodeIndex int            `json:"episodeIndex"`
	EpisodeID    string         `json:"episodeId"`
	Quality      string         `json:"quality"`
	Extra        map[string]any `json:"extra"`
}

type Quality struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
}

type RouteRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

type Subtitle struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Lang      string `json:"lang"`
	URL       string `json:"url"`
	Format    string `json:"format"` // vtt srt
	Bilingual bool   `json:"bilingual"`
}

type DanmakuInfo struct {
	Supported  bool   `json:"supported"`
	Mode       string `json:"mode"` // vod live
	Endpoint   string `json:"endpoint"`
	WSEndpoint string `json:"wsEndpoint"`
}

type PlayActions struct {
	CanLike      bool  `json:"canLike"`
	Liked        bool  `json:"liked"`
	CanCollect   bool  `json:"canCollect"`
	Collected    bool  `json:"collected"`
	CanFollow    bool  `json:"canFollow"`
	Followed     bool  `json:"followed"`
	LikeCount    int64 `json:"likeCount"`
	CollectCount int64 `json:"collectCount,omitempty"`
	CommentCount int64 `json:"commentCount"`
}

type PlaySession struct {
	SessionID           string            `json:"sessionId"`
	Source              Mode              `json:"source"`
	ID                  string            `json:"id"`
	Title               string            `json:"title"`
	Subtitle            string            `json:"subtitle"`
	Author              string            `json:"author"`
	Cover               string            `json:"cover"`
	Description         string            `json:"description,omitempty"`
	Tags                []string          `json:"tags,omitempty"`
	Score               string            `json:"score,omitempty"`
	Badge               string            `json:"badge,omitempty"`
	IsLive              bool              `json:"isLive"`
	IsVertical          bool              `json:"isVertical"`
	AspectRatio         float64           `json:"aspectRatio"`
	StreamURL           string            `json:"streamUrl"`
	StreamType          string            `json:"streamType"` // hls dash progressive
	Headers             map[string]string `json:"headers"`
	AudioURL            string            `json:"audioUrl"`
	DurationSec         int               `json:"durationSec"`
	ResumePositionSec   int               `json:"resumePositionSec"`
	SkipIntroSec        int               `json:"skipIntroSec"`
	SkipOutroSec        int               `json:"skipOutroSec"`
	Qualities           []Quality         `json:"qualities"`
	Routes              []RouteRef        `json:"routes"`
	Episodes            []Episode         `json:"episodes"`
	CurrentEpisodeIndex int               `json:"currentEpisodeIndex"`
	Subtitles           []Subtitle        `json:"subtitles"`
	Danmaku             DanmakuInfo       `json:"danmaku"`
	Actions             PlayActions       `json:"actions"`
	NextCard            *MediaCard        `json:"nextCard"`
}

// ProgressReport is POST /api/v1/play/progress.
type ProgressReport struct {
	SessionID    string    `json:"sessionId"`
	Source       Mode      `json:"source"`
	ID           string    `json:"id"`
	EpisodeIndex int       `json:"episodeIndex"`
	Ref          int64     `json:"ref"`
	PositionSec  int       `json:"positionSec"`
	DurationSec  int       `json:"durationSec"`
	Finished     bool      `json:"finished"`
	Card         MediaCard `json:"card"`
}

// Interaction is POST /api/v1/play/interact.
type Interaction struct {
	Source   Mode   `json:"source"`
	ID       string `json:"id"`
	AuthorID string `json:"authorId"`
	Action   string `json:"action"` // like collect follow coin triple; state reads them
	On       bool   `json:"on"`
	// EpisodeIndex is the episode the player shows, for per-episode counts.
	EpisodeIndex int `json:"episodeIndex"`
}

type DanmakuItem struct {
	TimeSec float64 `json:"timeSec"`
	Text    string  `json:"text"`
	Color   string  `json:"color"`
	Mode    int     `json:"mode"` // 1 scroll, 4 bottom, 5 top
	Size    int     `json:"size"`
}

type SearchSection struct {
	Source Mode        `json:"source"`
	Label  string      `json:"label"`
	Items  []MediaCard `json:"items"`
	Error  string      `json:"error"`
	// NextCursor pages a single-mode search; "" when there is no more.
	NextCursor string `json:"nextCursor,omitempty"`
}

type QRStart struct {
	SessionID       string `json:"sessionId"`
	QRURL           string `json:"qrUrl"`
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
	ExpiresInSec    int    `json:"expiresInSec"`
	Hint            string `json:"hint"`
}

// QR poll statuses.
const (
	QRWaiting   = "waiting"
	QRScanned   = "scanned"
	QRConfirmed = "confirmed"
	QRExpired   = "expired"
	QRFailed    = "failed"
)

type QRPoll struct {
	Status     string `json:"status"`
	Account    string `json:"account"`
	Message    string `json:"message"`
	Credential string `json:"credential,omitempty"`
}

type AuthState struct {
	SignedIn   bool   `json:"signedIn"`
	Account    string `json:"account"`
	CanQR      bool   `json:"canQr"`
	// CanImport is whether POST /auth/{mode}/import takes cookies.
	CanImport  bool   `json:"canImport"`
	Credential string `json:"credential,omitempty"`
}

// Event is one frame of WS /api/v1/events.
type Event struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

// bridgeRequest and bridgeReply are WS /api/v1/native/bridge frames.
type bridgeRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

type bridgeReply struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}
