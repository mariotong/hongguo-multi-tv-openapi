package core

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"douyin/internal/media"
	"douyin/internal/tvbox"
)

// Live playlists added on the TV. The desktop has none of its own (an M3U
// there is a subscription), so the TV keeps them in a file beside the store.
const tvboxLivesFile = "tv-lives.json"

type tvboxLive struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

type tvboxLiveData struct {
	groups []tvbox.LiveGroup
	at     time.Time
}

func readTVBoxLives(file string) []tvboxLive {
	var out []tvboxLive
	if b, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func (t *tvboxMode) saveLives(lives []tvboxLive) error {
	b, err := json.MarshalIndent(lives, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(t.dir, tvboxLivesFile), b); err != nil {
		return err
	}
	t.mu.Lock()
	t.lives = lives
	t.mu.Unlock()
	return nil
}

// tvboxLiveKey names a live source by its address, so a channel's id holds
// while sources come and go.
func tvboxLiveKey(u string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(u))
	return fmt.Sprintf("%08x", h.Sum32())
}

// liveSources are the active subscription's lives, then the TV's own.
func (t *tvboxMode) liveSources(ctx context.Context) []tvbox.LiveSource {
	var out []tvbox.LiveSource
	if cfg, err := t.config(ctx); err == nil && cfg != nil {
		out = append(out, cfg.Lives...)
	}
	t.mu.Lock()
	for _, l := range t.lives {
		out = append(out, tvbox.LiveSource{Name: l.Name, URL: l.URL})
	}
	t.mu.Unlock()
	return out
}

func liveSourceKey(src tvbox.LiveSource) string { return tvboxLiveKey(src.URL + "\x00" + src.Name) }

func (t *tvboxMode) loadLive(ctx context.Context, src tvbox.LiveSource) ([]tvbox.LiveGroup, error) {
	key := liveSourceKey(src)
	t.mu.Lock()
	d, ok := t.liveData[key]
	t.mu.Unlock()
	if ok && time.Since(d.at) < tvboxCacheTTL {
		return d.groups, nil
	}
	ctx, cancel := context.WithTimeout(ctx, tvboxRequestTimeout)
	defer cancel()
	groups, err := t.svc.LoadLive(ctx, src)
	if err != nil {
		return nil, tvboxErr(err)
	}
	t.mu.Lock()
	t.liveData[key] = tvboxLiveData{groups: groups, at: time.Now()}
	t.mu.Unlock()
	return groups, nil
}

// liveGroup is one group of channels with the source it came from.
type liveGroup struct {
	key, name string
	channels  []tvbox.LiveChannel
}

// allLiveGroups loads every live source together; with more than one, a
// group's name starts with its source's.
func (t *tvboxMode) allLiveGroups(ctx context.Context) ([]liveGroup, error) {
	srcs := t.liveSources(ctx)
	if len(srcs) == 0 {
		return nil, ErrUnsupported("还没有直播源：在「片源」里添加 M3U/TXT 直播列表，或一个带直播的订阅")
	}
	loaded := make([][]tvbox.LiveGroup, len(srcs))
	errs := make([]error, len(srcs))
	var wg sync.WaitGroup
	for i, src := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loaded[i], errs[i] = t.loadLive(ctx, src)
		}()
	}
	wg.Wait()
	var out []liveGroup
	for i, groups := range loaded {
		for _, g := range groups {
			name := g.Name
			if len(srcs) > 1 {
				name = tvJoin(srcs[i].Name, g.Name)
			}
			out = append(out, liveGroup{key: liveSourceKey(srcs[i]), name: name, channels: g.Channels})
		}
	}
	if len(out) == 0 {
		return nil, errs[0]
	}
	return out, nil
}

func liveChannelID(key string, g liveGroup, ch tvbox.LiveChannel) string {
	return tvboxID(tvboxLivePrefix+key, g.name+"/"+ch.Name)
}

func (t *tvboxMode) liveCard(g liveGroup, ch tvbox.LiveChannel) MediaCard {
	return MediaCard{
		Source: ModeTVBox, ID: liveChannelID(g.key, g, ch), Title: ch.Name, Subtitle: g.name,
		Cover: t.e.ImageURL(ModeTVBox, ch.Logo), CoverFormat: "auto", Aspect: Aspect16x9, IsLive: true,
		Extra: map[string]any{"lines": len(ch.URLs)},
	}
}

// liveFeed is 直播: one group's channels (filter group), the first group's
// by default.
func (t *tvboxMode) liveFeed(ctx context.Context, group string) (FeedPage, error) {
	groups, err := t.allLiveGroups(ctx)
	if err != nil {
		return FeedPage{}, err
	}
	fg := FilterGroup{Key: "group", Label: "分组"}
	pick := 0
	for i, g := range groups {
		fg.Options = append(fg.Options, FilterOption{Value: g.name, Label: g.name})
		if g.name == group {
			pick = i
		}
	}
	p := FeedPage{Filters: []FilterGroup{fg}}
	for _, ch := range groups[pick].channels {
		p.Items = append(p.Items, t.liveCard(groups[pick], ch))
	}
	return p, nil
}

// liveChannel is the channel id names among its source's.
func (t *tvboxMode) liveChannel(ctx context.Context, siteKey, name string) (liveGroup, tvbox.LiveChannel, error) {
	key := strings.TrimPrefix(siteKey, tvboxLivePrefix)
	id := tvboxID(siteKey, name)
	groups, err := t.allLiveGroups(ctx)
	if err != nil {
		return liveGroup{}, tvbox.LiveChannel{}, err
	}
	for _, g := range groups {
		if g.key != key {
			continue
		}
		for _, ch := range g.channels {
			if liveChannelID(key, g, ch) == id {
				return g, ch, nil
			}
		}
	}
	return liveGroup{}, tvbox.LiveChannel{}, errNotFound("直播源里已没有这个频道")
}

func (t *tvboxMode) liveDetail(ctx context.Context, siteKey, name string) (Detail, error) {
	g, ch, err := t.liveChannel(ctx, siteKey, name)
	if err != nil {
		return Detail{}, err
	}
	out := Detail{Card: t.liveCard(g, ch), Tags: []string{}, Actors: []string{}, Related: []MediaCard{}}
	for i := range ch.URLs {
		out.Routes = append(out.Routes, Route{ID: "line-" + strconv.Itoa(i), Name: fmt.Sprintf("线路 %d", i+1),
			Episodes: []Episode{{Index: 0, ID: "0", Title: ch.Name, Extra: map[string]any{}}}})
	}
	if len(out.Routes) > 0 {
		out.ResumeRouteID = out.Routes[0].ID
	}
	return out, nil
}

// playLive opens the line asked for (routeId line-N), or the next one that
// answers when it does not.
func (t *tvboxMode) playLive(ctx context.Context, scope *PlayScope, req PlayRequest, siteKey, name string) (PlaySession, error) {
	g, ch, err := t.liveChannel(ctx, siteKey, name)
	if err != nil {
		return PlaySession{}, err
	}
	if len(ch.URLs) == 0 {
		return PlaySession{}, ErrUnsupported("这个频道没有可用线路")
	}
	start := 0
	if n, err := strconv.Atoi(strings.TrimPrefix(req.RouteID, "line-")); err == nil && n >= 0 && n < len(ch.URLs) {
		start = n
	}
	var u string
	line := start
	for i := range ch.URLs {
		line = (start + i) % len(ch.URLs)
		u, err = scope.Stream(ctx, ch.URLs[line], media.StreamOptions{Headers: ch.Headers, Client: t.svc.MediaClient()}, false)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return PlaySession{}, ErrUpstream(fmt.Errorf("直播线路都打不开：%w", err))
	}
	card := t.liveCard(g, ch)
	s := PlaySession{
		ID: card.ID, Title: ch.Name, Subtitle: g.name, Cover: card.Cover, IsLive: true, AspectRatio: 16.0 / 9,
		StreamURL: u, StreamType: tvboxStreamType(u), Headers: map[string]string{}, Qualities: []Quality{},
		Episodes: []Episode{}, Subtitles: []Subtitle{}, Danmaku: DanmakuInfo{Mode: "live"},
	}
	for i := range ch.URLs {
		s.Routes = append(s.Routes, RouteRef{ID: "line-" + strconv.Itoa(i), Name: fmt.Sprintf("线路 %d", i+1), Active: i == line})
	}
	return s, nil
}

// --- /api/v1/tvbox/* ---

type tvboxSubView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

type tvboxDiskView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	Username string `json:"username"`
	RootPath string `json:"rootPath"`
}

type tvboxLiveView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
	// FromSub is a live source of the active subscription, which leaves
	// with it rather than on its own.
	FromSub bool `json:"fromSub"`
}

type tvboxSiteView struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Searchable bool   `json:"searchable"`
	Active     bool   `json:"active"`
}

// Sources is the contract's {subscriptions, disks, lives, activeSubId,
// tmdbKey}, and the active subscription's sites once it is loaded: the
// type-3 ones it left out for want of an engine, the engine, and the ad
// filter.
func (t *tvboxMode) Sources(context.Context) (any, error) {
	st := t.store.LoadState()
	active, _ := activeSubscription(st)
	out := struct {
		Subscriptions []tvboxSubView  `json:"subscriptions"`
		Disks         []tvboxDiskView `json:"disks"`
		Lives         []tvboxLiveView `json:"lives"`
		ActiveSubID   string          `json:"activeSubId"`
		TMDBKey       string          `json:"tmdbKey"`
		Sites         []tvboxSiteView `json:"sites"`
		SkippedType3  []string        `json:"skippedType3"`
		EngineURL     string          `json:"engineUrl"`
		FilterAds     bool            `json:"filterAds"`
	}{
		Subscriptions: []tvboxSubView{}, Disks: []tvboxDiskView{}, Lives: []tvboxLiveView{}, Sites: []tvboxSiteView{},
		SkippedType3: []string{}, ActiveSubID: active.ID, TMDBKey: st.TMDBKey, EngineURL: st.CompanionURL,
		FilterAds: st.AdsFiltered(),
	}
	for _, s := range st.Subscriptions {
		out.Subscriptions = append(out.Subscriptions, tvboxSubView{ID: s.ID, Name: s.Name, URL: s.URL, Active: s.ID == active.ID})
	}
	for _, l := range st.Libraries {
		out.Disks = append(out.Disks, tvboxDiskView{ID: l.ID, Name: l.Name, Kind: string(l.Kind), URL: l.BaseURL, Username: l.Username, RootPath: l.RootPath})
	}
	t.mu.Lock()
	cfg := t.cfg
	if !strings.HasPrefix(t.cfgKey, active.URL+"\x00") {
		cfg = nil
	}
	for _, l := range t.lives {
		out.Lives = append(out.Lives, tvboxLiveView{ID: l.ID, Name: l.Name, URL: l.URL})
	}
	t.mu.Unlock()
	if cfg != nil {
		for _, l := range cfg.Lives {
			out.Lives = append(out.Lives, tvboxLiveView{ID: liveSourceKey(l), Name: l.Name, URL: l.URL, FromSub: true})
		}
		site, _ := t.activeSite(cfg)
		for _, s := range tvboxSites(cfg) {
			out.Sites = append(out.Sites, tvboxSiteView{Key: s.Key, Name: s.Name, Type: s.Type.Label(), Searchable: s.CanSearch(), Active: s.Key == site.Key})
		}
		out.SkippedType3 = append(out.SkippedType3, cfg.Diag.SkippedNames...)
	}
	return out, nil
}

// AddSource adds what works: a subscription that loads (and becomes the
// active one), a disk whose root lists, a playlist with channels, or the
// TMDB key (in URL).
func (t *tvboxMode) AddSource(ctx context.Context, in TVSourceInput) (TVSourceAdded, error) {
	switch in.Kind {
	case "sub":
		return t.addSubscription(ctx, in)
	case "disk":
		return t.addDisk(ctx, in)
	case "live":
		return t.addLive(ctx, in)
	case "tmdb":
		if _, err := t.store.SetTMDBKey(in.URL); err != nil {
			return TVSourceAdded{}, err
		}
		t.mu.Lock()
		t.disc = map[string]tvboxDisc{}
		t.mu.Unlock()
		return TVSourceAdded{ID: "tmdb", Kind: "tmdb", Name: "TMDB"}, nil
	}
	return TVSourceAdded{}, errBadRequest("kind 只能是 sub、disk、live 或 tmdb")
}

func (t *tvboxMode) addSubscription(ctx context.Context, in TVSourceInput) (TVSourceAdded, error) {
	lctx, cancel := context.WithTimeout(ctx, tvboxConfigTimeout)
	cfg, err := t.svc.LoadConfig(lctx, in.URL, "")
	cancel()
	if err == nil && cfg == nil {
		err = tvbox.ErrEmptySubscription
	}
	if err != nil {
		if os.IsNotExist(err) && !strings.Contains(in.URL, "://") {
			return TVSourceAdded{}, errBadRequest("这不是订阅地址：订阅地址一般以 http:// 或 https:// 开头")
		}
		return TVSourceAdded{}, tvboxErr(err)
	}
	sub, st, err := t.store.AddSubscription(in.Name, in.URL)
	if err != nil {
		return TVSourceAdded{}, err
	}
	st.ActiveSubID, st.ActiveDepotURL, st.ActiveSiteKey = sub.ID, cfg.ActiveDepot, ""
	if err := t.store.SaveState(st); err != nil {
		return TVSourceAdded{}, err
	}
	t.setConfig(sub.URL+"\x00"+cfg.ActiveDepot, cfg)
	return TVSourceAdded{ID: sub.ID, Kind: "sub", Name: sub.Name}, nil
}

func (t *tvboxMode) addDisk(ctx context.Context, in TVSourceInput) (TVSourceAdded, error) {
	u, ok := validHTTPURL(in.URL)
	if !ok {
		return TVSourceAdded{}, errBadRequest("服务器地址需要以 http:// 或 https:// 开头")
	}
	kind := tvbox.RemoteOpenList
	if strings.EqualFold(in.Type, "webdav") {
		kind = tvbox.RemoteWebDAV
	}
	lib := tvbox.RemoteLibrary{
		Name: in.Name, Kind: kind, BaseURL: u, Username: strings.TrimSpace(in.Username),
		Password: in.Password, RootPath: "/",
	}
	if kind == tvbox.RemoteOpenList {
		lib.Token = strings.TrimSpace(in.Token)
	}
	lctx, cancel := context.WithTimeout(ctx, tvboxRequestTimeout)
	_, err := t.svc.BrowseRemote(lctx, lib, "")
	cancel()
	if err != nil {
		return TVSourceAdded{}, tvboxErr(fmt.Errorf("连不上这个网盘：%w", err))
	}
	lib, _, err = t.store.AddLibrary(lib)
	if err != nil {
		return TVSourceAdded{}, err
	}
	return TVSourceAdded{ID: lib.ID, Kind: "disk", Name: lib.Name}, nil
}

func (t *tvboxMode) addLive(ctx context.Context, in TVSourceInput) (TVSourceAdded, error) {
	u, ok := validHTTPURL(in.URL)
	if !ok {
		return TVSourceAdded{}, errBadRequest("直播列表地址需要以 http:// 或 https:// 开头")
	}
	l := tvboxLive{ID: tvboxLiveKey(u), Name: tvFirst(in.Name, "直播"), URL: u}
	if _, err := t.loadLive(ctx, tvbox.LiveSource{Name: l.Name, URL: l.URL}); err != nil {
		return TVSourceAdded{}, err
	}
	t.mu.Lock()
	lives := append([]tvboxLive(nil), t.lives...)
	t.mu.Unlock()
	replaced := false
	for i := range lives {
		if lives[i].ID == l.ID {
			lives[i], replaced = l, true
		}
	}
	if !replaced {
		lives = append(lives, l)
	}
	if err := t.saveLives(lives); err != nil {
		return TVSourceAdded{}, err
	}
	return TVSourceAdded{ID: l.ID, Kind: "live", Name: l.Name}, nil
}

// RemoveSource removes id of kind; with no kind, whichever has the id.
func (t *tvboxMode) RemoveSource(_ context.Context, id, kind string) error {
	st := t.store.LoadState()
	if kind == "" || kind == "sub" {
		for _, s := range st.Subscriptions {
			if s.ID == id {
				_, err := t.store.RemoveSubscription(id)
				t.setConfig("", nil)
				return err
			}
		}
	}
	if kind == "" || kind == "disk" {
		for _, l := range st.Libraries {
			if l.ID == id {
				_, err := t.store.RemoveLibrary(id)
				return err
			}
		}
	}
	if kind == "" || kind == "live" {
		t.mu.Lock()
		lives := make([]tvboxLive, 0, len(t.lives))
		for _, l := range t.lives {
			if l.ID != id {
				lives = append(lives, l)
			}
		}
		found := len(lives) < len(t.lives)
		t.mu.Unlock()
		if found {
			return t.saveLives(lives)
		}
	}
	if kind == "tmdb" || (kind == "" && id == "tmdb") {
		_, err := t.store.SetTMDBKey("")
		return err
	}
	return errNotFound("没有这个片源")
}

// ActivateSource makes subscription id the one in use.
func (t *tvboxMode) ActivateSource(_ context.Context, id string) error {
	st := t.store.LoadState()
	for _, s := range st.Subscriptions {
		if s.ID != id {
			continue
		}
		if st.ActiveSubID != id {
			st.ActiveSubID, st.ActiveDepotURL, st.ActiveSiteKey = id, "", ""
			if err := t.store.SaveState(st); err != nil {
				return err
			}
		}
		return nil
	}
	return errNotFound("没有这个订阅")
}

type tvboxDiskEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	IsVideo bool   `json:"isVideo"`
	URL     string `json:"url"`
	// ID is what POST /play and /detail take for a video.
	ID    string `json:"id"`
	Cover string `json:"cover"`
}

// DiskList lists path ("" the root) of disk sourceID ("" the first). Only
// folders and videos are listed; a video's url is empty, as its address is
// resolved (and signed) when it plays by its id.
func (t *tvboxMode) DiskList(ctx context.Context, sourceID, dir string) (any, error) {
	lib, ok := t.library(sourceID)
	if !ok {
		return nil, errNotFound("没有这个网盘")
	}
	ctx, cancel := context.WithTimeout(ctx, tvboxRequestTimeout)
	defer cancel()
	entries, err := t.svc.BrowseRemote(ctx, lib, dir)
	if err != nil {
		return nil, tvboxErr(err)
	}
	out := make([]tvboxDiskEntry, 0, len(entries))
	for _, e := range entries {
		de := tvboxDiskEntry{Name: e.Name, Path: e.Path, IsDir: e.IsDir, Size: e.Size, IsVideo: !e.IsDir, Cover: t.e.ImageURL(ModeTVBox, e.CoverURL)}
		if !e.IsDir {
			de.ID = tvboxID(tvboxRemotePrefix+lib.ID, e.Path)
		}
		out = append(out, de)
	}
	return map[string]any{"entries": out}, nil
}

type tvboxChannelView struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Logo  string   `json:"logo"`
	URLs  []string `json:"urls"`
	Group string   `json:"group"`
}

type tvboxGroupView struct {
	Name     string             `json:"name"`
	Channels []tvboxChannelView `json:"channels"`
}

// LiveGroups is every live source's groups. A channel's urls are its lines
// as the playlist gives them; it plays by its id, line by routeId line-N.
func (t *tvboxMode) LiveGroups(ctx context.Context) (any, error) {
	groups, err := t.allLiveGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]tvboxGroupView, 0, len(groups))
	for _, g := range groups {
		gv := tvboxGroupView{Name: g.name, Channels: make([]tvboxChannelView, 0, len(g.channels))}
		for _, ch := range g.channels {
			gv.Channels = append(gv.Channels, tvboxChannelView{
				ID: liveChannelID(g.key, g, ch), Name: ch.Name, Logo: t.e.ImageURL(ModeTVBox, ch.Logo),
				URLs: append([]string{}, ch.URLs...), Group: g.name,
			})
		}
		out = append(out, gv)
	}
	return map[string]any{"groups": out}, nil
}

// SetExternalEngine points type-3 sites at engineURL, a paired desktop's
// Android source engine; "" takes them away. The subscription loads again,
// as which type-3 sites it lists depends on it.
func (t *tvboxMode) SetExternalEngine(engineURL string) error {
	u := ""
	if strings.TrimSpace(engineURL) != "" {
		var ok bool
		if u, ok = validHTTPURL(engineURL); !ok {
			return errBadRequest("引擎地址需要以 http:// 或 https:// 开头")
		}
	}
	if _, err := t.store.SetCompanionConfig("", "", u); err != nil {
		return err
	}
	t.svc.ConfigureCompanion(t.noEngineDir, "", u)
	t.setConfig("", nil)
	return nil
}
