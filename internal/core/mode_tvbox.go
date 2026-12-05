package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/hub"
	"douyin/internal/tvbox"
)

// MyTV (影视): the desktop's pure-Go TVBox client and store behind the
// core's API. Its data lives where the desktop keeps it (profileDir/tvbox),
// so what a paired desktop exports reads as the desktop wrote it.

func init() { constructors[ModeTVBox] = newTVBoxMode }

const (
	tvboxRequestTimeout = 20 * time.Second
	tvboxSpiderTimeout  = 45 * time.Second // a T3 engine may wait on a netdisk login
	tvboxConfigTimeout  = 30 * time.Second
	tvboxSearchTimeout  = 15 * time.Second
	tvboxSearchSites    = 24
	tvboxCacheTTL       = 15 * time.Minute
	tvboxDetailCache    = 32

	// Card ids are the desktop hub's siteKey::vodID. A site key with one of
	// these prefixes is not a site: a netdisk library (the desktop's own
	// prefix), a live channel, or a title to find by searching the sites.
	tvboxRemotePrefix = "remote:"
	tvboxLivePrefix   = "live:"
	tvboxSearchPrefix = "search:"

	tvboxNeedCompanion = "该片源需要电脑端伴侣的安卓源引擎：在电脑上打开 MyDouyin 的客厅伴侣服务并与电视配对后再试"
)

type tvboxMode struct {
	base
	e     *env
	svc   *tvbox.Client
	store *tvbox.Store
	dir   string
	// noEngineDir never holds the engine's jar: the client looks for a local
	// Java engine there and finds none, so T3 sites run only on an external
	// engine (a paired desktop's), never on the TV.
	noEngineDir string

	// discover is one page of a 发现 shelf (Douban, or TMDB with a key).
	discover func(ctx context.Context, catID string, page int, tmdbKey string) ([]tvbox.DiscoverItem, bool, error)

	cfgMu sync.Mutex // one config load at a time

	mu       sync.Mutex
	cfg      *tvbox.LoadedConfig
	cfgKey   string // subscription URL and depot cfg was loaded for
	homes    map[string]tvboxHome
	details  map[string]tvboxDetail
	liveData map[string]tvboxLiveData
	disc     map[string]tvboxDisc
	sessions map[string]tvboxSession // by play session id, for Report
	lives    []tvboxLive             // live playlists added on the TV
}

type tvboxHome struct {
	res *tvbox.HomeResult
	at  time.Time
}

type tvboxDetail struct {
	d  *tvbox.VodDetail
	at time.Time
}

type tvboxDisc struct {
	items []tvbox.DiscoverItem
	more  bool
	at    time.Time
}

// tvboxSession is what a progress report of a play session leaves out.
type tvboxSession struct {
	siteName, flag, epName, title, cover string
}

func newTVBoxMode(e *env) (adapter, error) {
	dir := filepath.Join(e.profileDir, "tvbox")
	svc := tvbox.New(tvbox.Config{ProfileDir: dir, ProxyURL: strings.TrimSpace(e.settings.Get().ProxyURL)})
	t := &tvboxMode{
		e:           e,
		svc:         svc,
		store:       tvbox.NewStore(dir),
		dir:         dir,
		noEngineDir: filepath.Join(e.cacheDir, "tvbox-no-local-engine"),
		discover:    svc.Discover,
		homes:       map[string]tvboxHome{},
		details:     map[string]tvboxDetail{},
		liveData:    map[string]tvboxLiveData{},
		disc:        map[string]tvboxDisc{},
		sessions:    map[string]tvboxSession{},
		lives:       readTVBoxLives(filepath.Join(dir, tvboxLivesFile)),
	}
	svc.ConfigureCompanion(t.noEngineDir, "", t.store.LoadState().CompanionURL)
	return t, nil
}

func (t *tvboxMode) Info(context.Context) ModeInfo { return ModeInfo{Ready: true} }

func (t *tvboxMode) SetProxy(raw string) error { return t.svc.SetProxy(strings.TrimSpace(raw)) }

// Trim drops every cache; the next call fetches again.
func (t *tvboxMode) Trim() {
	t.mu.Lock()
	t.cfg, t.cfgKey = nil, ""
	t.homes = map[string]tvboxHome{}
	t.details = map[string]tvboxDetail{}
	t.liveData = map[string]tvboxLiveData{}
	t.disc = map[string]tvboxDisc{}
	t.mu.Unlock()
}

func (t *tvboxMode) Close() {
	_ = t.store.Flush()
	_ = t.svc.Close()
}

// --- config and sites ---

func errTVBoxNoSource() *Error {
	return &Error{Status: http.StatusConflict, Code: "need_source", Message: "还没有添加片源：先在「片源」里添加一个 TVBox 订阅", Action: ActionNone}
}

func activeSubscription(st tvbox.State) (tvbox.Subscription, bool) {
	for _, s := range st.Subscriptions {
		if s.ID == st.ActiveSubID {
			return s, true
		}
	}
	if len(st.Subscriptions) > 0 {
		return st.Subscriptions[0], true
	}
	return tvbox.Subscription{}, false
}

// config is the active subscription's config, loaded once per subscription
// and depot; nil with no subscription.
func (t *tvboxMode) config(ctx context.Context) (*tvbox.LoadedConfig, error) {
	st := t.store.LoadState()
	sub, ok := activeSubscription(st)
	if !ok {
		return nil, nil
	}
	key := sub.URL + "\x00" + st.ActiveDepotURL
	if cfg := t.cachedConfig(key); cfg != nil {
		return cfg, nil
	}
	t.cfgMu.Lock()
	defer t.cfgMu.Unlock()
	if cfg := t.cachedConfig(key); cfg != nil {
		return cfg, nil
	}
	ctx, cancel := context.WithTimeout(ctx, tvboxConfigTimeout)
	defer cancel()
	cfg, err := t.svc.LoadConfig(ctx, sub.URL, st.ActiveDepotURL)
	if err == nil && cfg == nil {
		err = tvbox.ErrEmptySubscription
	}
	if err != nil {
		return nil, tvboxErr(fmt.Errorf("订阅「%s」载入失败：%w", sub.Name, err))
	}
	if cfg.ActiveDepot != "" && cfg.ActiveDepot != st.ActiveDepotURL {
		st.ActiveDepotURL = cfg.ActiveDepot
		_ = t.store.SaveState(st)
		key = sub.URL + "\x00" + cfg.ActiveDepot
	}
	t.setConfig(key, cfg)
	return cfg, nil
}

func (t *tvboxMode) cachedConfig(key string) *tvbox.LoadedConfig {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cfgKey == key {
		return t.cfg
	}
	return nil
}

func (t *tvboxMode) setConfig(key string, cfg *tvbox.LoadedConfig) {
	t.mu.Lock()
	t.cfg, t.cfgKey = cfg, key
	t.homes = map[string]tvboxHome{}
	t.details = map[string]tvboxDetail{}
	t.liveData = map[string]tvboxLiveData{}
	t.mu.Unlock()
}

// tvboxSites are cfg's sites the client can query; type-3 ones are there
// only while an external engine is set.
func tvboxSites(cfg *tvbox.LoadedConfig) []tvbox.Site {
	if cfg == nil {
		return nil
	}
	out := make([]tvbox.Site, 0, len(cfg.Sites))
	for _, s := range cfg.Sites {
		if (s.Type.Supported() || s.Type == tvbox.SiteSpider) && s.API != "" {
			out = append(out, s)
		}
	}
	return out
}

// activeSite is the site 片库 shows: the one chosen last, else the first
// visible one.
func (t *tvboxMode) activeSite(cfg *tvbox.LoadedConfig) (tvbox.Site, bool) {
	sites := tvboxSites(cfg)
	key := t.store.LoadState().ActiveSiteKey
	for _, s := range sites {
		if s.Key == key {
			return s, true
		}
	}
	for _, s := range sites {
		if s.Hide == 0 {
			return s, true
		}
	}
	if len(sites) > 0 {
		return sites[0], true
	}
	return tvbox.Site{}, false
}

// site is the active subscription's site key. A key it lacks while the
// config skipped type-3 sites is most likely one of them.
func (t *tvboxMode) site(ctx context.Context, key string) (tvbox.Site, error) {
	cfg, err := t.config(ctx)
	if err != nil {
		return tvbox.Site{}, err
	}
	if cfg == nil {
		return tvbox.Site{}, errTVBoxNoSource()
	}
	for _, s := range tvboxSites(cfg) {
		if s.Key == key {
			return s, nil
		}
	}
	if cfg.Diag.SkippedType3 > 0 {
		return tvbox.Site{}, ErrNeedCompanion(tvboxNeedCompanion)
	}
	return tvbox.Site{}, errNotFound("当前订阅中没有站点「" + key + "」")
}

// searchSites are the searchable sites, the active one first.
func (t *tvboxMode) searchSites(cfg *tvbox.LoadedConfig) []tvbox.Site {
	var out []tvbox.Site
	active, ok := t.activeSite(cfg)
	if ok && active.CanSearch() {
		out = append(out, active)
	}
	for _, s := range tvboxSites(cfg) {
		if len(out) >= tvboxSearchSites {
			break
		}
		if s.CanSearch() && (!ok || s.Key != active.Key) {
			out = append(out, s)
		}
	}
	return out
}

func (t *tvboxMode) home(ctx context.Context, site tvbox.Site) (*tvbox.HomeResult, error) {
	t.mu.Lock()
	h, ok := t.homes[site.Key]
	t.mu.Unlock()
	if ok && time.Since(h.at) < tvboxCacheTTL {
		return h.res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, siteTimeout(site))
	defer cancel()
	res, err := t.svc.Home(ctx, site)
	if err != nil {
		return nil, t.siteErr(site, err)
	}
	if res == nil {
		res = &tvbox.HomeResult{}
	}
	t.mu.Lock()
	t.homes[site.Key] = tvboxHome{res: res, at: time.Now()}
	t.mu.Unlock()
	return res, nil
}

func siteTimeout(site tvbox.Site) time.Duration {
	if site.Type == tvbox.SiteSpider {
		return tvboxSpiderTimeout
	}
	return tvboxRequestTimeout
}

// --- errors ---

// siteErr is err from site: a type-3 site whose engine does not answer asks
// for the companion.
func (t *tvboxMode) siteErr(site tvbox.Site, err error) error {
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	if site.Type == tvbox.SiteSpider && (errors.Is(err, tvbox.ErrUnsupportedType3) || !t.svc.CompanionStatus().Running) {
		return ErrNeedCompanion(tvboxNeedCompanion)
	}
	return tvboxErr(err)
}

// tvboxErr is the client's known errors in the TV's words.
func tvboxErr(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, tvbox.ErrUnsupportedType3):
		return ErrNeedCompanion(tvboxNeedCompanion)
	case errors.Is(err, tvbox.ErrNeedWebSniff):
		return ErrUnsupported("这条线路要网页嗅探才能播放，电视端暂不支持，请换一条线路")
	case errors.Is(err, tvbox.ErrNoPlayableURL):
		return &Error{Status: http.StatusBadGateway, Code: "upstream", Message: "片源没有给出可播放的地址，换一条线路试试", Action: ActionRetry}
	case errors.Is(err, tvbox.ErrRemoteAuth):
		return &Error{Status: http.StatusBadGateway, Code: "upstream", Message: "网盘拒绝了账号、密码或令牌", Action: ActionNone}
	case errors.Is(err, tvbox.ErrNotSubscription):
		return errBadRequest("这不是 TVBox 订阅：需要 TVBox JSON、站点数组、M3U/TXT 直播列表或「名称|接口地址」")
	case errors.Is(err, tvbox.ErrEmptySubscription):
		return errBadRequest("订阅里没有片源")
	}
	return ErrUpstream(err)
}

// --- ids and cards ---

func tvboxID(siteKey, vodID string) string { return siteKey + "::" + vodID }

func splitTVBoxID(id, siteKey string) (string, string, error) {
	if k, v, ok := strings.Cut(id, "::"); ok && k != "" && v != "" {
		return k, v, nil
	}
	if siteKey != "" && id != "" {
		return siteKey, id, nil
	}
	return "", "", errBadRequest("MyTV 的 id 应为「站点::影片」")
}

func tvFirst(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func tvJoin(vals ...string) string {
	var parts []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}

// vodCard is a site's item as a poster. An item without an id (a
// recommendation wall's) opens by searching its title.
func (t *tvboxMode) vodCard(v tvbox.Vod) MediaCard {
	id := tvboxID(v.SiteKey, v.ID)
	if v.ID == "" || v.ID == "msearchdetail" || v.ID == "no_data" {
		id = tvboxID(tvboxSearchPrefix+"site", v.Title)
	}
	c := MediaCard{
		Source: ModeTVBox, ID: id, Title: v.Title, Subtitle: tvJoin(v.Year, v.Area, v.TypeName),
		Author: v.SiteName, AuthorID: v.SiteKey, Cover: t.e.ImageURL(ModeTVBox, v.CoverURL), CoverFormat: "auto",
		Aspect: Aspect2x3, Badge: v.Remarks, Score: v.Score,
		Extra: map[string]any{"siteKey": v.SiteKey, "vodId": v.ID},
	}
	if v.Folder {
		c.Extra["folder"] = true
	}
	return c
}

// vodCards are the items a TV can open: not a spider's login or config
// action, which runs only on the desktop.
func (t *tvboxMode) vodCards(items []tvbox.Vod, site tvbox.Site) []MediaCard {
	out := make([]MediaCard, 0, len(items))
	for _, v := range items {
		if v.Action != "" {
			continue
		}
		if v.SiteKey == "" {
			v.SiteKey = site.Key
		}
		if v.SiteName == "" {
			v.SiteName = site.Name
		}
		out = append(out, t.vodCard(v))
	}
	return out
}

func (t *tvboxMode) discoverCard(it tvbox.DiscoverItem) MediaCard {
	return MediaCard{
		Source: ModeTVBox, ID: tvboxID(tvboxSearchPrefix+it.Source, it.Title), Title: it.Title,
		Subtitle: tvJoin(it.Year, it.Area, strings.Join(it.Genres, "/")), Cover: t.e.ImageURL(ModeTVBox, it.CoverURL),
		CoverFormat: "auto", Aspect: Aspect2x3, Score: it.Score,
		Extra: map[string]any{"query": it.Title, "overview": it.Overview},
	}
}

func historyCard(t *tvboxMode, h tvbox.HistoryEntry) MediaCard {
	at := h.UpdatedAt.UTC()
	return MediaCard{
		Source: ModeTVBox, ID: tvboxID(h.SiteKey, h.VodID), Title: h.Title, Subtitle: h.EpisodeName,
		Author: h.SiteName, AuthorID: h.SiteKey, Cover: t.e.ImageURL(ModeTVBox, h.CoverURL), CoverFormat: "auto",
		Aspect: Aspect2x3, DurationSec: int(h.Duration.Seconds()), ProgressSec: int(h.Position.Seconds()),
		Episode: h.EpisodeIdx + 1, WatchedAt: &at, Extra: map[string]any{"siteKey": h.SiteKey, "vodId": h.VodID},
	}
}

// --- channels and feeds ---

func (t *tvboxMode) Channels(context.Context) ([]ChannelTab, error) {
	return []ChannelTab{
		{ID: "discover", Title: "发现", Kind: "shelves"},
		{ID: "library", Title: "片库", Kind: "grid"},
		{ID: "disk", Title: "网盘", Kind: "disk"},
		{ID: "live", Title: "直播", Kind: "live"},
		{ID: "sources", Title: "片源", Kind: "sources"},
	}, nil
}

func (t *tvboxMode) Feed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	var p FeedPage
	var err error
	switch q.Channel {
	case "", "discover":
		if q.Cursor != "" {
			p, err = t.discoverPage(ctx, q.Cursor)
		} else {
			p, err = t.discoverFeed(ctx)
		}
	case "library":
		p, err = t.libraryFeed(ctx, q)
	case "disk":
		p = t.diskFeed()
	case "live":
		p, err = t.liveFeed(ctx, q.Filter.Get("group"))
	case "sources":
	default:
		return FeedPage{}, errNotFound("MyTV 没有频道「" + q.Channel + "」")
	}
	if err != nil {
		return FeedPage{}, err
	}
	return filledPage(p), nil
}

// filledPage gives the TV lists where Go has nil.
func filledPage(p FeedPage) FeedPage {
	if p.Shelves == nil {
		p.Shelves = []Shelf{}
	}
	if p.Items == nil {
		p.Items = []MediaCard{}
	}
	if p.Filters == nil {
		p.Filters = []FilterGroup{}
	}
	for i := range p.Shelves {
		if p.Shelves[i].Items == nil {
			p.Shelves[i].Items = []MediaCard{}
		}
	}
	return p
}

// discoverFeed is 发现: what was being watched, the active site's
// recommendations, and the Douban (or TMDB) shelves, fetched together.
// A shelf that fails is left out.
func (t *tvboxMode) discoverFeed(ctx context.Context) (FeedPage, error) {
	var page FeedPage
	if hist := t.store.History(); len(hist) > 0 {
		sh := Shelf{ID: "history", Title: "继续观看", Aspect: Aspect2x3}
		for _, h := range hist[:min(len(hist), 20)] {
			sh.Items = append(sh.Items, historyCard(t, h))
		}
		page.Shelves = append(page.Shelves, sh)
	}
	cats := tvbox.DiscoverCategories()
	shelves := make([]Shelf, len(cats)+1)
	ctx, cancel := context.WithTimeout(ctx, tvboxRequestTimeout)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		cfg, err := t.config(ctx)
		if err != nil || cfg == nil {
			return
		}
		site, ok := t.activeSite(cfg)
		if !ok {
			return
		}
		if h, err := t.home(ctx, site); err == nil {
			shelves[0] = Shelf{ID: "home", Title: site.Name + " · 推荐", Aspect: Aspect2x3, Items: t.vodCards(h.Items, site)}
		}
	}()
	for i, cat := range cats {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, more, err := t.discoverItems(ctx, cat.ID, 1)
			if err != nil {
				return
			}
			sh := Shelf{ID: "disc-" + cat.ID, Title: cat.Name, Aspect: Aspect2x3, HasMore: more}
			if more {
				sh.Cursor = "disc:" + cat.ID + ":2"
			}
			for _, it := range items {
				sh.Items = append(sh.Items, t.discoverCard(it))
			}
			shelves[i+1] = sh
		}()
	}
	wg.Wait()
	for _, sh := range shelves {
		if len(sh.Items) > 0 {
			page.Shelves = append(page.Shelves, sh)
		}
	}
	return page, nil
}

// discoverPage is the next page of one 发现 shelf, by its cursor
// disc:<category>:<page>.
func (t *tvboxMode) discoverPage(ctx context.Context, cursor string) (FeedPage, error) {
	parts := strings.Split(cursor, ":")
	n, err := strconv.Atoi(parts[len(parts)-1])
	if len(parts) != 3 || parts[0] != "disc" || err != nil || n < 1 {
		return FeedPage{}, errBadRequest("cursor 无效")
	}
	items, more, err := t.discoverItems(ctx, parts[1], n)
	if err != nil {
		return FeedPage{}, tvboxErr(err)
	}
	var p FeedPage
	for _, it := range items {
		p.Items = append(p.Items, t.discoverCard(it))
	}
	if more {
		p.HasMore, p.NextCursor = true, fmt.Sprintf("disc:%s:%d", parts[1], n+1)
	}
	return p, nil
}

func (t *tvboxMode) discoverItems(ctx context.Context, catID string, page int) ([]tvbox.DiscoverItem, bool, error) {
	key := catID + ":" + strconv.Itoa(page)
	t.mu.Lock()
	d, ok := t.disc[key]
	t.mu.Unlock()
	if ok && time.Since(d.at) < tvboxCacheTTL {
		return d.items, d.more, nil
	}
	items, more, err := t.discover(ctx, catID, page, t.store.LoadState().TMDBKey)
	if err != nil {
		return nil, false, err
	}
	t.mu.Lock()
	t.disc[key] = tvboxDisc{items: items, more: more, at: time.Now()}
	t.mu.Unlock()
	return items, more, nil
}

// libraryFeed is 片库: one site's categories as a grid. Filter keys: site
// (switches the site), type (the category, "" its recommendations), folder
// (a folder card's vodId, listed in its place), and the category's own
// filter keys; the cursor is the page.
func (t *tvboxMode) libraryFeed(ctx context.Context, q FeedQuery) (FeedPage, error) {
	cfg, err := t.config(ctx)
	if err != nil {
		return FeedPage{}, err
	}
	if cfg == nil {
		return FeedPage{}, errTVBoxNoSource()
	}
	sites := tvboxSites(cfg)
	if len(sites) == 0 {
		if cfg.Diag.SkippedType3 > 0 {
			return FeedPage{}, ErrNeedCompanion(tvboxNeedCompanion)
		}
		return FeedPage{}, ErrUnsupported("这个订阅没有点播站点，去「直播」看看")
	}
	site, _ := t.activeSite(cfg)
	if want := q.Filter.Get("site"); want != "" && want != site.Key {
		for _, s := range sites {
			if s.Key == want {
				site = s
				st := t.store.LoadState()
				st.ActiveSiteKey = s.Key
				_ = t.store.SaveState(st)
			}
		}
	}
	home, err := t.home(ctx, site)
	if err != nil {
		return FeedPage{}, err
	}
	tid := q.Filter.Get("type")
	if tid == "" && len(home.Items) == 0 && len(home.Categories) > 0 {
		tid = home.Categories[0].ID
	}
	var cat tvbox.Category
	for _, c := range home.Categories {
		if c.ID == tid {
			cat = c
		}
	}
	page := FeedPage{Filters: libraryFilters(sites, site, home, cat)}
	if folder := q.Filter.Get("folder"); folder != "" {
		tid = folder
	} else if tid == "" {
		page.Items = t.vodCards(home.Items, site)
		return page, nil
	}
	pg, _ := strconv.Atoi(q.Cursor)
	pg = max(pg, 1)
	filters := map[string]string{}
	if q.Filter.Get("folder") == "" { // a folder is not the category its filters belong to
		for k := range q.Filter {
			if v := q.Filter.Get(k); v != "" && k != "site" && k != "type" && k != "folder" {
				filters[k] = v
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, siteTimeout(site))
	defer cancel()
	res, err := t.svc.Category(ctx, site, tid, pg, filters)
	if err != nil {
		return FeedPage{}, t.siteErr(site, err)
	}
	if res == nil {
		res = &tvbox.PageResult{}
	}
	page.Items = t.vodCards(res.Items, site)
	if len(res.Items) > 0 && (res.HasMore || (res.PageCount > 0 && pg < res.PageCount)) {
		page.HasMore, page.NextCursor = true, strconv.Itoa(pg+1)
	}
	return page, nil
}

func libraryFilters(sites []tvbox.Site, site tvbox.Site, home *tvbox.HomeResult, cat tvbox.Category) []FilterGroup {
	sg := FilterGroup{Key: "site", Label: "站点"}
	for _, s := range sites {
		if s.Hide == 0 || s.Key == site.Key {
			sg.Options = append(sg.Options, FilterOption{Value: s.Key, Label: s.Name})
		}
	}
	tg := FilterGroup{Key: "type", Label: "分类"}
	if len(home.Items) > 0 {
		tg.Options = append(tg.Options, FilterOption{Value: "", Label: "推荐"})
	}
	for _, c := range home.Categories {
		tg.Options = append(tg.Options, FilterOption{Value: c.ID, Label: c.Name})
	}
	out := []FilterGroup{sg, tg}
	for _, f := range cat.Filters {
		g := FilterGroup{Key: f.Key, Label: f.Name, Options: []FilterOption{}}
		for _, o := range f.Options {
			g.Options = append(g.Options, FilterOption{Value: o.Value, Label: o.Name})
		}
		out = append(out, g)
	}
	return out
}

// diskFeed is 网盘: the libraries, each opened by /tvbox/disk/list.
func (t *tvboxMode) diskFeed() FeedPage {
	var p FeedPage
	for _, lib := range t.store.LoadState().Libraries {
		p.Items = append(p.Items, MediaCard{
			Source: ModeTVBox, ID: lib.ID, Title: lib.Name, Subtitle: lib.Kind.Label(), Aspect: Aspect16x9,
			CoverFormat: "auto", Extra: map[string]any{"sourceId": lib.ID, "kind": string(lib.Kind), "isDir": true},
		})
	}
	return p
}

// --- search, images, history ---

func (t *tvboxMode) Search(ctx context.Context, q, cursor string) (SearchSection, error) {
	if cursor != "" {
		return SearchSection{}, nil
	}
	cfg, err := t.config(ctx)
	if err != nil {
		return SearchSection{}, err
	}
	if cfg == nil {
		return SearchSection{}, errTVBoxNoSource()
	}
	sites := t.searchSites(cfg)
	if len(sites) == 0 {
		return SearchSection{}, ErrUnsupported("这个订阅没有能搜索的站点")
	}
	_, _ = t.store.AddSearchHistory(q)
	ctx, cancel := context.WithTimeout(ctx, tvboxSearchTimeout)
	defer cancel()
	var out SearchSection
	for _, h := range t.svc.SearchSites(ctx, sites, q, nil) {
		site := tvbox.Site{Key: h.SiteKey, Name: h.SiteName}
		for _, c := range t.vodCards(h.Items, site) {
			if !strings.HasPrefix(c.ID, tvboxSearchPrefix) && c.Extra["folder"] == nil {
				out.Items = append(out.Items, c)
			}
		}
	}
	return out, nil
}

// Image fetches a cover as a TVBox client does: its inline @Referer=
// headers, Douban's Referer, the proxy rules of the client.
func (t *tvboxMode) Image(ctx context.Context, raw string) ([]byte, string, bool, error) {
	data, err := t.svc.FetchImage(ctx, raw, nil)
	if err != nil {
		return nil, "", false, ErrUpstream(err)
	}
	return data, http.DetectContentType(data), true, nil
}

// Recent is MyTV's own history, the desktop's when a companion synced it.
func (t *tvboxMode) Recent(context.Context) ([]hub.Item, error) {
	hist := t.store.History()
	out := make([]hub.Item, 0, len(hist))
	for _, h := range hist {
		if h.SiteKey == "" || h.VodID == "" {
			continue
		}
		out = append(out, hub.Item{
			Source: hub.TVBox, ID: tvboxID(h.SiteKey, h.VodID), Episode: h.EpisodeIdx + 1,
			Title: h.Title, Author: tvJoin(h.SiteName, h.EpisodeName), Cover: h.CoverURL,
			Duration: h.Duration, Progress: h.Position, WatchedAt: h.UpdatedAt,
		})
	}
	return out, nil
}

// validHTTPURL is raw with a scheme added when it has none, if it is an
// http(s) address.
func validHTTPURL(raw string) (string, bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	return raw, err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
