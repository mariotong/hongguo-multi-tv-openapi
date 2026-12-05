package rr

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	DefaultAPIBase    = "https://api.yichengwlkj.com"
	FallbackAPIBase   = "https://api.rrmj.plus"
	DefaultWebOrigin  = "https://mh.yichengwlkj.com"
	DefaultWebReferer = "https://mh.yichengwlkj.com/"
	DefaultDanmuBase  = "https://static-dm.yichengwlkj.com"
	FallbackDanmuBase = "https://static-dm.lequkeji.com"
	DefaultUserAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	WebLoginURL       = "https://mh.yichengwlkj.com/pc"
)

var (
	ErrNeedLogin       = errors.New("rr: login required")
	ErrVIPRequired     = errors.New("rr: vip required")
	ErrPlayRestricted  = errors.New("rr: playback restricted on web")
	ErrRateLimited     = errors.New("rr: rate limited")
	ErrQRExpired       = errors.New("rr: qr code expired")
	ErrCaptchaRequired = errors.New("rr: captcha verification required")
	ErrCaptchaInvalid  = errors.New("rr: captcha verification invalid")
)

// Config configures the pure-Go Renren Video client.
type Config struct {
	ProfileDir   string
	Direct       bool
	AllowHEVC    bool
	PreferAliCDN bool // when true, request retryFlag=3 upfront for direct Alibaba Cloud CDN
	APIBase      string
	FallbackBase string
	DanmuBase    string
}

// Channel is a top-level home navigation channel returned by /m-station/app/category.
type Channel struct {
	ID       string
	Name     string
	Position string
	Target   string
}

// Banner is a hero carousel item on the home page.
type Banner struct {
	ID       string
	DramaID  string
	Title    string
	Subtitle string
	CoverURL string
}

// Section is a curated shelf on a home channel page.
type Section struct {
	ID    string
	Name  string
	Items []Drama
}

// InfoFlow is a channel's endless 猜你喜欢 shelf. It closes the channel's last
// page with no dramas of its own; they come from RecommendFlow. The 短剧
// channel is this shelf alone.
type InfoFlow struct {
	ComponentID string
	Name        string
	Playlet     bool // PLAYLET_INFO_FLOW rather than INFO_FLOW
}

// FlowPage is one batch of an InfoFlow, Next being the position to ask next.
type FlowPage struct {
	Items   []Drama
	Next    int
	HasMore bool
}

// HomePage is one page of a channel feed.
type HomePage struct {
	Banners  []Banner
	Sections []Section
	Flow     *InfoFlow // set on the page whose last section is the 猜你喜欢 flow
	Page     int
	HasMore  bool
}

// Drama represents one Renren Video series, movie, anime, documentary, variety show, or short drama.
type Drama struct {
	ID           string
	Title        string
	EnName       string
	Subtitle     string
	CoverURL     string
	DramaType    string // TV, MOVIE, PLAYLET, COMIC, VARIETY, DOCUMENTARY
	Area         string
	Year         string
	Score        string
	StatusText   string
	SerialStatus string
	PlotType     string
	FeeMode      string // free, vip, ...
	CornerMark   string
	Brief        string
	Actors       string
	Director     string
	EpisodeTotal int
	Tags         []string
}

// DramaTypeLabel returns a short Chinese label for DramaType.
func (d Drama) DramaTypeLabel() string {
	switch d.DramaType {
	case "TV":
		return "电视剧"
	case "MOVIE":
		return "电影"
	case "PLAYLET":
		return "短剧"
	case "COMIC":
		return "动漫"
	case "VARIETY":
		return "综艺"
	case "DOCUMENTARY":
		return "纪录片"
	default:
		return d.DramaType
	}
}

// FilterOption is a selectable value inside a multi-dimensional filter row.
type FilterOption struct {
	Name  string
	Value string
}

// FilterRow is one filter dimension (dramaType, area, year, plotType, sort, etc.).
type FilterRow struct {
	Type    string
	Name    string
	Options []FilterOption
}

// FilterQuery holds active filter selections for /m-station/drama/drama_filter_search.
type FilterQuery struct {
	DramaType    string
	Area         string
	Year         string
	PlotType     string
	Sort         string
	ContentLabel string
	Page         int
	Rows         int
}

// RankBoard is one leaderboard tab inside a RankContainer.
type RankBoard struct {
	ID    int64
	Name  string
	Type  string
	Rules string
}

// RankContainer groups related leaderboards (e.g. 热播榜 -> 全部/美剧/英剧/韩剧/日剧/电影/泰剧).
type RankContainer struct {
	ID     int64
	Name   string
	Boards []RankBoard
}

// HotSearchItem is one trending search entry.
type HotSearchItem struct {
	DramaID    string
	Title      string
	CoverURL   string
	Score      string
	CornerMark string
	Year       string
	Tags       []string
	Heat       string
}

// Episode is one playable episode inside a DramaDetail.
type Episode struct {
	ID        string
	SID       string
	EpisodeNo int
	Title     string
	Text      string
	FeeMode   string
}

// Season links sibling seasons of the same show from /m-station/drama/secondary.
// Renren's API puts the short season label ("第一季", "黑狼", "前传") in JSON
// "seriesName" and the full drama title ("终极名单", "终极名单：黑狼") in JSON "name".
type Season struct {
	DramaID   string
	Label     string
	Title     string
	CoverURL  string
	DramaType string
}

// QualityOption describes one stream quality tier and its server-enforced access flags.
type QualityOption struct {
	Code         string // SD, HD, AI_OD, AI4K
	Label        string
	CanPlay      bool
	CanShowLogin bool
	CanShowVip   bool
	Initial      bool
}

// Trailer is a preview clip returned when a drama is restricted on web.
type Trailer struct {
	ID       string
	Title    string
	URL      string
	CoverURL string
	Duration time.Duration
}

// Playback is a resolved playable media stream for one episode.
type Playback struct {
	DramaID           string
	EpisodeSID        string
	Quality           string
	QualityDesc       string
	URL               string
	Duration          time.Duration
	StartingLength    time.Duration // baked-in pre-roll ad duration at start of MP4
	OpeningLength     time.Duration
	AspectRatio       float64
	Headers           map[string]string
	Qualities         []QualityOption
	FiveMinutePreview bool
	PlayRestricted    int
	RawMeat           bool
	CookedMeat        bool
	ExpiresAt         time.Time
}

// DramaDetail holds metadata, episodes, seasons, and the initial episode stream returned by /m-station/drama/page.
type DramaDetail struct {
	Drama               Drama
	Intro               string
	Episodes            []Episode
	Seasons             []Season
	Trailers            []Trailer
	InitialPlay         *Playback
	AuthorityRestricted int
	CommentRestricted   bool
	DiscussionCount     int
	ReviewCount         int
	Favorite            bool
	Liked               bool
	LikeCount           int
}

// Danmaku is one bullet comment fetched from static-dm.yichengwlkj.com.
type Danmaku struct {
	ID       string
	At       time.Duration
	Mode     int
	FontSize int
	Color    uint32
	Text     string
	AuthorID string
	Likes    int
}

// Comment is a drama discussion post or reply.
type Comment struct {
	ID         string
	AuthorID   string
	Author     string
	Avatar     string
	Content    string
	CreatedAt  time.Time
	Likes      int
	ReplyCount int
	Liked      bool
	Replies    []Comment
}

// CommentPage is a paginated comment response.
type CommentPage struct {
	Items   []Comment
	Page    int
	Total   int
	HasMore bool
}

// Account is the signed-in Renren Video user state.
type Account struct {
	ID       string    `json:"id"`
	Nickname string    `json:"nickname"`
	Avatar   string    `json:"avatar"`
	Mobile   string    `json:"mobile,omitempty"`
	Level    int       `json:"level,omitempty"`
	IsVIP    bool      `json:"isVip,omitempty"`
	VIPEndAt time.Time `json:"vipEndAt,omitempty"`
	Token    string    `json:"token,omitempty"`
}

// QRStatus is the polling state of an Android-app QR login session.
type QRStatus uint8

const (
	QRWaiting QRStatus = iota
	QRSuccess
	QRExpired
)

// QRSession holds a newly generated QR login token.
type QRSession struct {
	Mark    string
	Content string // encoded directly into QR image (PC_QR_CODE::<uuid>)
}

// QRPollResult is one poll response from /m-station/user/scan/status.
type QRPollResult struct {
	Status  QRStatus
	Account Account
	Message string
}

// HistoryItem represents one watch-history entry synced with /user/history/list and /user/history/save.
type HistoryItem struct {
	DramaID    string
	EpisodeSID string
	EpisodeNo  int
	Title      string
	CoverURL   string
	DramaType  string
	Quality    string
	Position   time.Duration
	Duration   time.Duration
	Finished   bool
	UpdatedAt  time.Time
}

// Page is a generic paginated list result.
type Page[T any] struct {
	Items      []T
	Page       int
	Total      int
	HasMore    bool
	NextCursor string
}

// Service defines the full protocol boundary implemented by Client and mocked in UI tests.
type Service interface {
	Categories(ctx context.Context) ([]Channel, error)
	HomePage(ctx context.Context, position string, pageNum int) (HomePage, error)
	RecommendFlow(ctx context.Context, flow InfoFlow, position int) (FlowPage, error)
	FilterPanel(ctx context.Context) ([]FilterRow, error)
	FilterSearch(ctx context.Context, q FilterQuery) (Page[Drama], error)
	RankHome(ctx context.Context) ([]RankContainer, error)
	RankList(ctx context.Context, topID int64, pageNum, pageSize int) (Page[Drama], error)
	HotSearch(ctx context.Context) ([]HotSearchItem, error)
	Search(ctx context.Context, keyword, searchAfter string, size int) (Page[Drama], error)
	Suggest(ctx context.Context, prefix string) ([]string, error)

	DramaPage(ctx context.Context, dramaID, quality string, forceAliCDN bool) (DramaDetail, error)
	DramaIntro(ctx context.Context, dramaID string) (string, error)
	DramaSecondary(ctx context.Context, dramaID string) (seasons []Season, favorite bool, likes int, err error)
	DramaRecommend(ctx context.Context, dramaID string) ([]Drama, error)
	ResolvePlay(ctx context.Context, dramaID, episodeSID, quality string, retryAliCDN bool) (Playback, error)

	Danmaku(ctx context.Context, episodeSID string, choiceOnly bool) ([]Danmaku, error)
	Comments(ctx context.Context, dramaID string, page, rows int, sort string) (CommentPage, error)
	CommentReplies(ctx context.Context, commentID string, page, rows int) (CommentPage, error)

	QRStart(ctx context.Context) (QRSession, error)
	QRPoll(ctx context.Context, mark string) (QRPollResult, error)
	SendSMSCode(ctx context.Context, mobile, rid string) error
	LoginWithSMS(ctx context.Context, mobile, code string) (Account, error)
	SaveToken(ctx context.Context, token string) (Account, error)
	Profile(ctx context.Context) (Account, bool, error)
	Logout(ctx context.Context) error
	LoggedIn() bool
	CurrentAccount() Account

	History(ctx context.Context, pageNum, pageSize int) (Page[HistoryItem], error)
	SaveHistory(ctx context.Context, item HistoryItem) error
	Favorites(ctx context.Context, pageNum, pageSize int) (Page[Drama], error)
	SetFavorite(ctx context.Context, dramaID string, fav bool) error

	Image(ctx context.Context, rawURL string) ([]byte, error)
	MediaHeaders() map[string]string
	MediaClient() *http.Client
}
