// Package tvbox implements a pure-Go TVBox HTTP client for T4 remote spiders,
// CMS JSON/XML sites (type 0/1), alist-tvbox T4 servers, M3U/TXT live playlists,
// external subtitle parsing, local subscription/history/favorite persistence,
// and cross-platform external player handoff.
package tvbox

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	DefaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	TVBoxUserAgent   = "okhttp/5.0.0-alpha.14"
)

var (
	ErrEmptySubscription = errors.New("tvbox: no subscription configured")
	ErrUnsupportedType3  = errors.New("tvbox: type 3 Android JAR/script spiders are not supported locally")
	ErrNoPlayableURL     = errors.New("tvbox: no playable stream url returned")
	ErrNeedWebSniff      = errors.New("tvbox: stream requires web sniffing or external parse")
	ErrNoExternalPlayer  = errors.New("tvbox: no external player available")
	// ErrNotSubscription is a document that is none of the formats a
	// subscription comes in, as a web page pasted for its address.
	ErrNotSubscription = errors.New("tvbox: no sites found; expected TVBox JSON, a JSON site array, an M3U/TXT playlist, or 名称|接口地址 lines")
	// ErrRemoteAuth is an OpenList or WebDAV server refusing the login.
	ErrRemoteAuth = errors.New("tvbox: remote library rejected the credentials")
)

// SiteType identifies the TVBox site protocol type.
type SiteType int

const (
	SiteCMSXML  SiteType = 0
	SiteCMSJSON SiteType = 1
	SiteSpider  SiteType = 3
	SiteT4      SiteType = 4
)

// Supported reports whether MyDouyin's pure-Go HTTP client can query this site.
func (t SiteType) Supported() bool {
	return t == SiteCMSXML || t == SiteCMSJSON || t == SiteT4
}

// Label returns a short human-readable protocol badge label.
func (t SiteType) Label() string {
	switch t {
	case SiteCMSXML:
		return "CMS XML"
	case SiteCMSJSON:
		return "CMS JSON"
	case SiteT4:
		return "T4"
	case SiteSpider:
		return "T3 JAR"
	default:
		return "其他"
	}
}

// Config configures the pure-Go TVBox client.
type Config struct {
	ProfileDir string
	ProxyURL   string
	UserAgent  string
}

// Subscription is one user-added TVBox config URL or local file path.
type Subscription struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	AddedAt   time.Time `json:"addedAt"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// Depot is one child repository entry inside a multi-repo ("urls") config.
type Depot struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Site is one parsed VOD source from a TVBox subscription config.
type Site struct {
	Key         string            `json:"key"`
	Name        string            `json:"name"`
	Type        SiteType          `json:"type"`
	API         string            `json:"api"`
	Ext         string            `json:"ext,omitempty"`
	Jar         string            `json:"jar,omitempty"`
	PlayURL     string            `json:"playUrl,omitempty"`
	Searchable  int               `json:"searchable"`
	QuickSearch int               `json:"quickSearch"`
	Filterable  int               `json:"filterable"`
	Changeable  int               `json:"changeable"`
	Hide        int               `json:"hide"`
	Categories  []string          `json:"categories,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Timeout     int               `json:"timeout,omitempty"`
}

// CanSearch reports whether the site allows keyword search.
func (s Site) CanSearch() bool {
	return (s.Type.Supported() || s.Type == SiteSpider) && s.API != "" && s.Searchable != 0
}

// LiveSource is one live TV entry from a TVBox config's "lives" array or a
// standalone M3U/TXT playlist URL.
type LiveSource struct {
	Name     string            `json:"name"`
	URL      string            `json:"url"`
	Type     int               `json:"type,omitempty"`
	EPG      string            `json:"epg,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Channels []LiveChannel     `json:"channels,omitempty"`
	Remote   bool              `json:"-"`
}

// ParseRule is one entry from a TVBox config's "parses" array.
type ParseRule struct {
	Name    string            `json:"name"`
	Type    int               `json:"type"` // 0=web/iframe, 1=JSON API
	URL     string            `json:"url"`
	Flags   []string          `json:"flags,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// LoadDiagnostics summarizes compatibility findings from loading a config so
// the UI can explain skipped type-3 / PG sites clearly.
type LoadDiagnostics struct {
	TotalSites     int
	SupportedSites int
	EnabledType3   int
	SkippedType3   int
	SkippedNames   []string
	HasAlistPG     bool
	Hint           string
}

// LoadedConfig is the parsed result of fetching one TVBox subscription (and
// resolving its active depot when it is a multi-repo manifest).
type LoadedConfig struct {
	SourceURL   string
	Depots      []Depot
	ActiveDepot string
	Sites       []Site
	Lives       []LiveSource
	Parses      []ParseRule
	Flags       []string
	Logo        string
	Notice      string
	Wallpaper   string
	Diag        LoadDiagnostics
}

// FilterOption is one selectable filter value inside a Filter dimension.
type FilterOption struct {
	Name  string `json:"n"`
	Value string `json:"v"`
}

// Filter is one filter dimension (e.g. area, year, sort, class) for a Category.
type Filter struct {
	Key     string         `json:"key"`
	Name    string         `json:"name"`
	Options []FilterOption `json:"value"`
}

// Category is one browsing category returned by Home.
type Category struct {
	ID      string   `json:"type_id"`
	Name    string   `json:"type_name"`
	Filters []Filter `json:"filters,omitempty"`
}

// Vod represents one movie, series, anime, variety show, or netdisk item.
type Vod struct {
	SiteKey  string
	SiteName string
	ID       string
	Title    string
	CoverURL string
	Remarks  string
	TypeName string
	Year     string
	Area     string
	Lang     string
	Score    string
	Actor    string
	Director string
	Content  string
	Action   string // non-empty for TVBox config/login action cards (e.g. "LoginShow")
	Folder   bool   // vod_tag "folder": a directory, listed by Category with ID as tid
}

// HomeResult holds categories, filter definitions, and optional recommended items.
type HomeResult struct {
	Categories []Category
	Items      []Vod
}

// PageResult holds one page of category or search VOD items.
type PageResult struct {
	Items     []Vod
	Page      int
	PageCount int
	Total     int
	HasMore   bool
}

// Episode is one playable item inside a PlayRoute.
type Episode struct {
	Name  string
	URL   string
	Index int
}

// PlayRoute groups episodes under one line/flag (e.g. "夸克原画", "115直连", "线路1").
type PlayRoute struct {
	Flag     string
	Episodes []Episode
}

// VodDetail holds full metadata plus parsed playback routes and episodes.
type VodDetail struct {
	Vod    Vod
	Routes []PlayRoute
}

// SearchHit holds one site's results from a concurrent aggregated search.
type SearchHit struct {
	SiteKey  string
	SiteName string
	Items    []Vod
	Err      string
}

// PlayStream is one candidate URL when a T4/spider returns multi-quality pairs.
type PlayStream struct {
	Label string
	URL   string
}

// SubtitleTrack describes an external subtitle returned by Play.
type SubtitleTrack struct {
	URL    string
	Name   string
	Lang   string
	Format string
}

// PlayResult holds the resolved playback payload for one episode.
type PlayResult struct {
	URL              string
	Streams          []PlayStream
	Headers          map[string]string
	Parse            bool
	JX               bool
	PlayURL          string
	Format           string
	Subs             []SubtitleTrack
	DanmakuURL       string
	Message          string
	NeedExternalHint string
}

// LiveChannel is one live TV channel with one or more stream URLs (lines).
type LiveChannel struct {
	Name    string            `json:"name"`
	Group   string            `json:"group,omitempty"`
	Logo    string            `json:"logo,omitempty"`
	URLs    []string          `json:"urls"`
	Headers map[string]string `json:"headers,omitempty"`
}

// LiveGroup groups channels by category name.
type LiveGroup struct {
	Name     string
	Channels []LiveChannel
}

// SubtitleCue is one parsed timed subtitle line (SRT, WebVTT, or ASS/SSA).
type SubtitleCue struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// ExternalPlayer describes one locally available desktop player for handoff.
type ExternalPlayer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// SkipRule stores per-title intro/outro skip durations in seconds.
type SkipRule struct {
	IntroSec int `json:"introSec,omitempty"`
	OutroSec int `json:"outroSec,omitempty"`
}

// CastDevice describes one discovered LAN DLNA MediaRenderer.
type CastDevice struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Location    string `json:"location"`
	ControlURL  string `json:"controlUrl"`
	ServiceType string `json:"serviceType"`
	Host        string `json:"host"`
}

// State is the persisted TVBox user configuration in ProfileDir.
type State struct {
	Subscriptions     []Subscription      `json:"subscriptions"`
	ActiveSubID       string              `json:"activeSubId,omitempty"`
	ActiveDepotURL    string              `json:"activeDepotUrl,omitempty"`
	ActiveSiteKey     string              `json:"activeSiteKey,omitempty"`
	ExternalPlayerID  string              `json:"externalPlayerId,omitempty"`
	CustomPlayerPath  string              `json:"customPlayerPath,omitempty"`
	Libraries         []RemoteLibrary     `json:"libraries,omitempty"`
	TMDBKey           string              `json:"tmdbKey,omitempty"`
	FilterAds         *bool               `json:"filterAds,omitempty"`
	SearchHistory     []string            `json:"searchHistory,omitempty"`
	SkipRules         map[string]SkipRule `json:"skipRules,omitempty"`
	CompanionDir      string              `json:"companionDir,omitempty"`
	CompanionJavaPath string              `json:"companionJavaPath,omitempty"`
	CompanionURL      string              `json:"companionUrl,omitempty"`
	PanCookies        map[string]string   `json:"panCookies,omitempty"`

	// DefaultExternalPlayer hands every VOD episode straight to the external
	// player instead of the built-in one. Live channels stay built in.
	DefaultExternalPlayer bool `json:"defaultExternalPlayer,omitempty"`
}

// AdsFiltered reports whether VOD HLS ad-segment filtering is enabled (default true).
func (s State) AdsFiltered() bool {
	return s.FilterAds == nil || *s.FilterAds
}

// DiscoverCategory is one browsing shelf on the Discover page.
type DiscoverCategory struct {
	ID   string
	Name string
}

// DiscoverItem is one movie or TV show from Douban or TMDB discovery.
type DiscoverItem struct {
	ID       string
	Source   string // "douban" or "tmdb"
	Title    string
	CoverURL string
	Score    string
	Year     string
	Area     string
	Genres   []string
	Overview string
	IsTV     bool
}

// MoodPreset maps a Chinese mood/scene label to curated search keywords.
type MoodPreset struct {
	Label    string
	Keywords []string
}

// RemoteKind identifies a native remote media library protocol.
type RemoteKind string

const (
	RemoteOpenList RemoteKind = "openlist"
	RemoteWebDAV   RemoteKind = "webdav"
)

// Label returns a concise UI label for k.
func (k RemoteKind) Label() string {
	if k == RemoteWebDAV {
		return "WebDAV"
	}
	return "OpenList"
}

// RemoteLibrary is one user-configured OpenList (AList) or WebDAV server.
type RemoteLibrary struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Kind     RemoteKind `json:"kind"`
	BaseURL  string     `json:"baseUrl"`
	Username string     `json:"username,omitempty"`
	Password string     `json:"password,omitempty"`
	Token    string     `json:"token,omitempty"`
	RootPath string     `json:"rootPath,omitempty"`
	AddedAt  time.Time  `json:"addedAt"`
}

// RemoteEntry is one folder or video file inside a RemoteLibrary.
type RemoteEntry struct {
	LibraryID   string
	LibraryName string
	Path        string
	Name        string
	IsDir       bool
	Size        int64
	Modified    time.Time
	CoverURL    string
}

// RemotePlayResult holds the resolved direct stream, auth headers, and sibling
// subtitles for a video inside a RemoteLibrary.
type RemotePlayResult struct {
	URL              string
	Headers          map[string]string
	Subs             []SubtitleTrack
	NeedExternalHint string
}

// MergedVod combines matching hits for the same title across multiple sources.
type MergedVod struct {
	Key      string
	Title    string
	CoverURL string
	Year     string
	Area     string
	Remarks  string
	Score    string
	Hits     []Vod
}

// SiteProbe records reachability and latency for one TVBox site.
type SiteProbe struct {
	SiteKey       string
	SiteName      string
	OK            bool
	LatencyMs     int
	CategoryCount int
	Err           string
}

// HistoryEntry records local watch progress for one VOD item.
type HistoryEntry struct {
	SiteKey     string        `json:"siteKey"`
	SiteName    string        `json:"siteName,omitempty"`
	VodID       string        `json:"vodId"`
	Title       string        `json:"title"`
	CoverURL    string        `json:"coverUrl,omitempty"`
	RouteFlag   string        `json:"routeFlag,omitempty"`
	EpisodeIdx  int           `json:"episodeIdx"`
	EpisodeName string        `json:"episodeName,omitempty"`
	Position    time.Duration `json:"position,omitempty"`
	Duration    time.Duration `json:"duration,omitempty"`
	UpdatedAt   time.Time     `json:"updatedAt"`
}

// FavoriteEntry records one locally favorited VOD item.
type FavoriteEntry struct {
	SiteKey  string    `json:"siteKey"`
	SiteName string    `json:"siteName,omitempty"`
	VodID    string    `json:"vodId"`
	Title    string    `json:"title"`
	CoverURL string    `json:"coverUrl,omitempty"`
	Remarks  string    `json:"remarks,omitempty"`
	AddedAt  time.Time `json:"addedAt"`
}

// Service defines the pure-Go TVBox protocol client consumed by internal/app.
type Service interface {
	LoadConfig(ctx context.Context, subURL string, depotURL string) (*LoadedConfig, error)
	Home(ctx context.Context, site Site) (*HomeResult, error)
	Category(ctx context.Context, site Site, tid string, page int, filters map[string]string) (*PageResult, error)
	Detail(ctx context.Context, site Site, vodID string) (*VodDetail, error)
	Search(ctx context.Context, site Site, keyword string, page int) (*PageResult, error)
	SearchSites(ctx context.Context, sites []Site, keyword string, onHit func(SearchHit)) []SearchHit
	Play(ctx context.Context, site Site, flag, epURL string) (*PlayResult, error)
	LoadLive(ctx context.Context, src LiveSource) ([]LiveGroup, error)
	FetchImage(ctx context.Context, rawURL string, headers map[string]string) ([]byte, error)
	FetchSubtitle(ctx context.Context, track SubtitleTrack, headers map[string]string) ([]SubtitleCue, error)
	MediaClient() *http.Client
}

// CineService extends Service with metadata discovery (Douban/TMDB), native
// OpenList/WebDAV media libraries, inline text/CMS config import, and site
// speed probing.
type CineService interface {
	Service
	Discover(ctx context.Context, catID string, page int, tmdbKey string) ([]DiscoverItem, bool, error)
	SearchDiscover(ctx context.Context, query string, tmdbKey string) ([]DiscoverItem, error)
	ParseTextConfig(ctx context.Context, rawText string) (*LoadedConfig, error)
	ProbeSites(ctx context.Context, sites []Site, onDone func(SiteProbe)) []SiteProbe
	BrowseRemote(ctx context.Context, lib RemoteLibrary, dirPath string) ([]RemoteEntry, error)
	SearchRemote(ctx context.Context, lib RemoteLibrary, keyword string) ([]RemoteEntry, error)
	PlayRemote(ctx context.Context, lib RemoteLibrary, filePath string) (*RemotePlayResult, error)
}

// ExtraCineService extends CineService with every.film ID lookup, Movy 4K
// overseas streaming, online subtitle search, and TMDB credential testing.
type ExtraCineService interface {
	LookupEveryfilm(ctx context.Context, title, year string, isTV bool) (*EveryfilmMeta, error)
	FetchMovy4K(ctx context.Context, tmdbID int, imdbID, title, year string, isTV bool, provider string, season, episode int) (*MovyResult, error)
	SearchOnlineSubtitles(ctx context.Context, q OnlineSubQuery) ([]SubtitleTrack, error)
	TestTMDBKey(ctx context.Context, key string) (string, error)
}

// CompanionStatus describes the standalone local Android T3 spider engine.
type CompanionStatus struct {
	Installed   bool   // companion-service.jar found on disk or external URL configured
	Running     bool   // companion HTTP server is currently alive and healthy
	EngineDir   string // resolved directory containing companion-service.jar
	JarPath     string // resolved companion-service.jar path
	JavaPath    string // resolved java executable path (empty when missing)
	JavaVersion string // java version reported by /health when running
	BaseURL     string // active http://127.0.0.1:<port> or configured external URL
	Port        int    // bound local port when running
	Version     string // companion server version from /health
	HasUnidbg   bool   // lib-unidbg/ present for hardened .dex/.so decryption
	HasPyShell  bool   // pyshell/ present for Python T3 spiders
	Err         string // human-readable last detection or startup error
}

// CompanionService extends Service with standalone local Android T3 spider
// engine lifecycle management, configuration, and archive installation.
type CompanionService interface {
	CompanionStatus() CompanionStatus
	ConfigureCompanion(engineDir, javaPath, externalURL string) CompanionStatus
	StartCompanion(ctx context.Context) (CompanionStatus, error)
	StopCompanion() error
	ResetCompanion(ctx context.Context) error
	InstallCompanion(ctx context.Context, source string, onProgress func(done, total int64)) (CompanionStatus, error)
	Close() error
}
