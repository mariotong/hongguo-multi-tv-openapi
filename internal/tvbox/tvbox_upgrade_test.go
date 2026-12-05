package tvbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// routeTo sends every connection c opens, whatever the URL host, to srv.
func routeTo(c *Client, srv *httptest.Server) {
	c.tr.Proxy = nil
	addr := srv.Listener.Addr().String()
	c.tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
}

func titles(items []DiscoverItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Title
	}
	return out
}

func TestDiscoverDoubanAndTMDB(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var doubanReqs []string
	douban := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != DefaultUserAgent || r.Header.Get("Referer") != doubanReferer {
			http.Error(w, "bad headers", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		mu.Lock()
		doubanReqs = append(doubanReqs, r.URL.Path+"?"+q.Encode())
		mu.Unlock()
		switch r.URL.Path {
		case "/j/search_subjects":
			tag := q.Get("tag")
			fmt.Fprintf(w, `{"subjects":[{"id":"1001","title":"%s一","cover":"https://img1.doubanio.com/a.jpg","rate":"8.4"},{"id":"1002","title":"%s二","cover":"","rate":""}]}`, tag, tag)
		case "/j/subject_suggest":
			kw := q.Get("q")
			fmt.Fprintf(w, `[{"id":"s-%s","title":"%s剧","img":"i","year":"2023","type":"movie","episode":"12"},{"id":"c1","title":"演员","type":"celebrity"},{"id":"1001","title":"重复","type":"movie"}]`, kw, kw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer douban.Close()

	const bearer = "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJ4In0.sig"
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		auth := r.Header.Get("Authorization")
		okKey := q.Get("api_key") == "v3key" && auth == ""
		okBearer := auth == "Bearer "+bearer && !q.Has("api_key")
		if !okKey && !okBearer || q.Get("language") != "zh-CN" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"status_code":7,"status_message":"Invalid API key"}`)
			return
		}
		switch r.URL.Path {
		case "/trending/movie/week":
			fmt.Fprintf(w, `{"page":%s,"total_pages":3,"results":[{"id":27205,"media_type":"movie","title":"盗梦空间","poster_path":"/p.jpg","vote_average":8.369,"release_date":"2010-07-15","genre_ids":[28,878],"overview":" 梦境 "}]}`, q.Get("page"))
		case "/search/multi":
			fmt.Fprintf(w, `{"page":1,"total_pages":1,"results":[{"id":1,"media_type":"tv","name":"%s剧","first_air_date":"2020-01-01","origin_country":["CN"]},{"id":2,"media_type":"person","name":"某人"}]}`, q.Get("query"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdb.Close()

	c := newTestClient()
	c.doubanBase, c.tmdbBase, c.tmdbImageBase = douban.URL, tmdb.URL, "https://img.example/w500"
	ctx := context.Background()
	lastDouban := func() string {
		mu.Lock()
		defer mu.Unlock()
		return doubanReqs[len(doubanReqs)-1]
	}

	cats := DiscoverCategories()
	if len(cats) != 10 || cats[0] != (DiscoverCategory{"movie_hot", "热门电影"}) || cats[9].ID != "variety" {
		t.Fatalf("categories = %+v", cats)
	}

	items, more, err := c.Discover(ctx, "tv_us", 2, "")
	if err != nil || more || len(items) != 2 {
		t.Fatalf("douban tv_us: %v more=%v %+v", err, more, items)
	}
	if want := (DiscoverItem{ID: "1001", Source: "douban", Title: "美剧一", CoverURL: "https://img1.doubanio.com/a.jpg", Score: "8.4", IsTV: true}); !reflect.DeepEqual(items[0], want) {
		t.Fatalf("douban item = %+v", items[0])
	}
	if got := lastDouban(); got != "/j/search_subjects?page_limit=24&page_start=24&sort=recommend&tag=%E7%BE%8E%E5%89%A7&type=tv" {
		t.Fatalf("douban query = %s", got)
	}

	for _, key := range []string{"v3key", bearer} {
		items, more, err = c.Discover(ctx, "movie_hot", 1, key)
		if err != nil || !more || len(items) != 1 {
			t.Fatalf("tmdb %s: %v more=%v %+v", key, err, more, items)
		}
		want := DiscoverItem{ID: "27205", Source: "tmdb", Title: "盗梦空间", CoverURL: "https://img.example/w500/p.jpg",
			Score: "8.4", Year: "2010", Genres: []string{"动作", "科幻"}, Overview: "梦境"}
		if !reflect.DeepEqual(items[0], want) {
			t.Fatalf("tmdb item = %+v", items[0])
		}
	}

	items, _, err = c.Discover(ctx, "movie_top", 1, "badkey")
	if err != nil || len(items) != 2 || items[0].Source != "douban" || items[0].IsTV {
		t.Fatalf("tmdb failure fallback: %v %+v", err, items)
	}
	if got := lastDouban(); !strings.Contains(got, "sort=rank") || !strings.Contains(got, "type=movie") {
		t.Fatalf("fallback query = %s", got)
	}
	if _, _, err := c.Discover(ctx, "nope", 1, ""); err == nil {
		t.Fatal("unknown category should fail")
	}

	if got := ExpandMoodQuery(" 悬疑烧脑 "); !reflect.DeepEqual(got, []string{"悬疑烧脑", "悬疑", "烧脑", "推理", "犯罪"}) {
		t.Fatalf("ExpandMoodQuery(悬疑烧脑) = %v", got)
	}
	if got := ExpandMoodQuery("喜剧之王"); !reflect.DeepEqual(got, []string{"喜剧之王"}) {
		t.Fatalf("ExpandMoodQuery(喜剧之王) = %v", got)
	}
	if got := ExpandMoodQuery("  "); got != nil {
		t.Fatalf("ExpandMoodQuery(blank) = %v", got)
	}
	if ps := MoodPresets(); len(ps) != 10 || ps[0].Label != "下饭" || ps[9].Label != "背景音" {
		t.Fatalf("presets = %+v", ps)
	}

	found, err := c.SearchDiscover(ctx, "科幻", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := titles(found), []string{"科幻一", "科幻二", "科幻剧", "太空剧", "赛博朋克剧", "时间旅行剧"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("douban mood search = %v, want %v", got, want)
	}
	if !found[2].IsTV || found[2].Year != "2023" {
		t.Fatalf("suggest item = %+v", found[2])
	}

	found, err = c.SearchDiscover(ctx, "流浪地球", "v3key")
	if err != nil || len(found) != 1 || found[0].Title != "流浪地球剧" || !found[0].IsTV || found[0].Area != "CN" || found[0].Source != "tmdb" {
		t.Fatalf("tmdb search: %v %+v", err, found)
	}
	found, err = c.SearchDiscover(ctx, "流浪地球", "badkey")
	if err != nil || len(found) != 2 || found[0].Source != "douban" || found[0].Title != "流浪地球剧" {
		t.Fatalf("tmdb search fallback: %v %+v", err, found)
	}
}

func TestFetchImageDoubanReferer(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Host+" "+r.Header.Get("Referer"))
	}))
	defer srv.Close()
	c := newTestClient()
	routeTo(c, srv)
	ctx := context.Background()
	for _, tc := range []struct {
		url     string
		headers map[string]string
		want    string
	}{
		{"http://img1.doubanio.com/p.jpg", nil, "img1.doubanio.com " + doubanReferer},
		{"http://img1.doubanio.com/p.jpg", map[string]string{"referer": "https://x/"}, "img1.doubanio.com https://x/"},
		{"http://other.example/p.jpg", nil, "other.example "},
	} {
		data, err := c.FetchImage(ctx, tc.url, tc.headers)
		if err != nil || string(data) != tc.want {
			t.Errorf("FetchImage(%s, %v) = %q, %v; want %q", tc.url, tc.headers, data, err, tc.want)
		}
	}
}

func TestFetchImageInlineHeaders(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.URL.Path, r.Header.Get("Referer"), r.Header.Get("User-Agent"))
	}))
	defer srv.Close()
	c := newTestClient()
	routeTo(c, srv)
	ctx := context.Background()

	raw := "https://img3.doubanio.com/view/photo/p1.jpg@Referer=https://api.douban.com/@User-Agent=CustomUA/1.0 (Test)"
	data, err := c.FetchImage(ctx, raw, nil)
	if err != nil {
		t.Fatalf("FetchImage inline headers err: %v", err)
	}
	if want := "/view/photo/p1.jpg|https://api.douban.com/|CustomUA/1.0 (Test)"; string(data) != want {
		t.Errorf("got %q, want %q", string(data), want)
	}

	// CDN @2x suffix without "=" must stay part of the path.
	cdn := "http://cdn.example/img@2x.png"
	data, err = c.FetchImage(ctx, cdn, nil)
	if err != nil {
		t.Fatalf("FetchImage @2x err: %v", err)
	}
	if want := "/img@2x.png||" + DefaultUserAgent; string(data) != want {
		t.Errorf("got %q, want %q", string(data), want)
	}
}

func TestHTTPSFallbackToHTTP(t *testing.T) {
	t.Parallel()
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok "+r.URL.RawQuery)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c := newTestClient()
	routeTo(c, srv)
	c.tr.DisableKeepAlives = true
	ctx := context.Background()

	data, final, err := c.do(ctx, http.MethodGet, "https://nas/api", url.Values{"x": {"1"}}, nil, c.ua, 1024)
	if err != nil || string(data) != "ok x=1" || final != "http://nas/api?x=1" {
		t.Fatalf("fallback: %q %q %v", data, final, err)
	}
	if n := conns.Load(); n != 2 {
		t.Fatalf("first call opened %d connections, want 2 (https attempt + http)", n)
	}
	if _, _, err := c.do(ctx, http.MethodGet, "https://nas/api", nil, nil, c.ua, 1024); err != nil {
		t.Fatal(err)
	}
	if n := conns.Load(); n != 3 {
		t.Fatalf("remembered host opened %d connections in total, want 3 (straight to http)", n)
	}
	if _, _, err := c.do(ctx, http.MethodGet, "https://127.0.0.1/api", nil, nil, c.ua, 1024); err == nil {
		t.Fatal("loopback https must not fall back to http")
	}
}

func TestGBKResponses(t *testing.T) {
	t.Parallel()
	gbk := func(s string) string {
		out, err := simplifiedchinese.GBK.NewEncoder().String(s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	xmlBody := gbk(`<?xml version="1.0" encoding="GBK"?><rss><list page="1" pagecount="1" pagesize="20" recordcount="1">` +
		`<video><id>7</id><name>流浪地球</name><pic>p</pic><note>高清</note><dl><dd flag="线路"><![CDATA[第1集$https://v/1.m3u8]]></dd></dl></video></list></rss>`)
	jsonBody := gbk(`{"list":[{"vod_id":"8","vod_name":"满江红","vod_pic":"p","vod_remarks":"更新至"}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xml":
			w.Header().Set("Content-Type", "text/xml; charset=gbk")
			io.WriteString(w, xmlBody)
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, jsonBody)
		case "/mislabeled":
			w.Header().Set("Content-Type", "text/plain; charset=gbk")
			io.WriteString(w, `{"list":[{"vod_id":"9","vod_name":"长津湖","vod_pic":"p"}]}`)
		}
	}))
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()
	for _, tc := range []struct {
		site Site
		want string
	}{
		{Site{Key: "x", Name: "XML", Type: SiteCMSXML, API: srv.URL + "/xml"}, "流浪地球 高清"},
		{Site{Key: "j", Name: "JSON", Type: SiteCMSJSON, API: srv.URL + "/json"}, "满江红 更新至"},
		{Site{Key: "m", Name: "UTF-8", Type: SiteCMSJSON, API: srv.URL + "/mislabeled"}, "长津湖 "},
	} {
		res, err := c.Search(ctx, tc.site, "x", 1)
		if err != nil || len(res.Items) != 1 {
			t.Fatalf("%s: %v %+v", tc.site.Name, err, res)
		}
		if got := res.Items[0].Title + " " + res.Items[0].Remarks; got != tc.want {
			t.Errorf("%s decoded %q, want %q", tc.site.Name, got, tc.want)
		}
	}
}

func TestOpenListLibrary(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	var revoked, searchOn atomic.Bool
	listing := map[string][]map[string]any{
		"/Movies": {
			{"name": "第10集.mkv", "size": 10, "modified": "2024-05-01T10:00:00+08:00", "sign": "s10", "thumb": "http://t/10.jpg"},
			{"name": "B", "is_dir": true}, {"name": "a", "is_dir": true}, {"name": "第2集.mkv", "sign": "s2"},
			{"name": "readme.txt"}, {"name": "第2集.chs.srt", "sign": "sub1"}, {"name": "第2集.eng.ass", "sign": "sub2"}, {"name": "其它.vtt", "sign": "sub3"},
		},
		"/Movies/a": {{"name": "第2集 番外.mp4", "size": 5}},
		"/Movies/B": {},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		reply := func(code int, msg string, data any) {
			json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "data": data})
		}
		if r.URL.Path == "/api/auth/login" {
			if body["username"] != "admin" || body["password"] != "pw" {
				reply(400, "password is incorrect", nil)
				return
			}
			reply(200, "success", map[string]string{"token": fmt.Sprintf("tok%d", logins.Add(1))})
			return
		}
		tok := r.Header.Get("Authorization")
		if tok != "tok2" && (tok != "tok1" || revoked.Load()) {
			reply(401, "token is expired", nil)
			return
		}
		p, _ := body["path"].(string)
		switch r.URL.Path {
		case "/api/fs/list":
			reply(200, "success", map[string]any{"content": listing[p], "total": len(listing[p])})
		case "/api/fs/search":
			if !searchOn.Load() || body["parent"] != "/Movies" || body["scope"] != float64(2) {
				reply(500, "search not available", nil)
				return
			}
			reply(200, "success", map[string]any{"content": []map[string]any{
				{"parent": "/Movies/a", "name": "第2集 番外.mp4", "size": 5}, {"parent": "/Movies", "name": "第2集", "is_dir": true},
			}, "total": 2})
		case "/api/fs/get":
			reply(200, "success", map[string]any{"name": path.Base(p), "sign": "sig-main", "raw_url": ""})
		}
	}))
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()
	lib := RemoteLibrary{ID: "ol", Name: "家庭影院", Kind: RemoteOpenList, BaseURL: strings.TrimPrefix(srv.URL, "http://") + "/",
		Username: "admin", Password: "pw", RootPath: "/Movies"}
	names := func(es []RemoteEntry) []string {
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = e.Path
		}
		return out
	}

	got, err := c.BrowseRemote(ctx, lib, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/Movies/a", "/Movies/B", "/Movies/第2集.mkv", "/Movies/第10集.mkv"}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("browse = %v, want %v", names(got), want)
	}
	if e := got[3]; e.LibraryName != "家庭影院" || e.Size != 10 || e.CoverURL != "http://t/10.jpg" || e.Modified.IsZero() || e.IsDir {
		t.Fatalf("entry = %+v", e)
	}
	if got, err = c.BrowseRemote(ctx, lib, "Movies/a/"); err != nil || len(got) != 1 || got[0].Name != "第2集 番外.mp4" {
		t.Fatalf("browse sub: %v %+v", err, got)
	}
	if n := logins.Load(); n != 1 {
		t.Fatalf("logins = %d, want 1 (token cached)", n)
	}
	revoked.Store(true)
	if _, err := c.BrowseRemote(ctx, lib, ""); err != nil {
		t.Fatalf("browse after token expiry: %v", err)
	}
	if n := logins.Load(); n != 2 {
		t.Fatalf("logins = %d, want 2 (re-login after 401)", n)
	}

	got, err = c.SearchRemote(ctx, lib, "第2集")
	if want := []string{"/Movies/a/第2集 番外.mp4", "/Movies/第2集.mkv"}; err != nil || !reflect.DeepEqual(names(got), want) {
		t.Fatalf("walk search = %v %v, want %v", names(got), err, want)
	}
	searchOn.Store(true)
	got, err = c.SearchRemote(ctx, lib, "第2集")
	if want := []string{"/Movies/a/第2集 番外.mp4"}; err != nil || !reflect.DeepEqual(names(got), want) {
		t.Fatalf("index search = %v %v, want %v", names(got), err, want)
	}

	play, err := c.PlayRemote(ctx, lib, "/Movies/第2集.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if want := srv.URL + "/d/Movies/%E7%AC%AC2%E9%9B%86.mkv?sign=sig-main"; play.URL != want {
		t.Fatalf("play url = %s, want %s", play.URL, want)
	}
	wantSubs := []SubtitleTrack{
		{URL: srv.URL + "/d/Movies/%E7%AC%AC2%E9%9B%86.chs.srt?sign=sub1", Name: "第2集.chs.srt", Lang: "chs", Format: "srt"},
		{URL: srv.URL + "/d/Movies/%E7%AC%AC2%E9%9B%86.eng.ass?sign=sub2", Name: "第2集.eng.ass", Lang: "eng", Format: "ass"},
	}
	if !reflect.DeepEqual(play.Subs, wantSubs) {
		t.Fatalf("subs = %+v", play.Subs)
	}
	if want := SuggestExternalPlayerHint("x.mkv", "", runtime.GOOS); play.NeedExternalHint != want {
		t.Fatalf("hint = %q, want %q", play.NeedExternalHint, want)
	}

	static := RemoteLibrary{Kind: RemoteOpenList, BaseURL: srv.URL, Token: "tok2", RootPath: "/Movies"}
	if _, err := c.BrowseRemote(ctx, static, ""); err != nil || logins.Load() != 2 {
		t.Fatalf("static token: %v logins=%d", err, logins.Load())
	}
	bad := lib
	bad.ID, bad.Password = "other", "wrong"
	if _, err := c.BrowseRemote(ctx, bad, ""); err == nil || !strings.Contains(err.Error(), "login") {
		t.Fatalf("bad password error = %v", err)
	}
}

func TestWebDAVLibrary(t *testing.T) {
	t.Parallel()
	const root = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
<D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/dav/%E5%89%A7%E9%9B%86/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/dav/Movie%20One.mp4</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>1234</D:getcontentlength><D:getlastmodified>Tue, 02 Jan 2024 03:04:05 GMT</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/dav/notes.txt</D:href><D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`
	const show = `<?xml version="1.0"?>
<multistatus xmlns="DAV:">
<response><href>%[1]s/dav/%%E5%%89%%A7%%E9%%9B%%86/</href><propstat><prop><resourcetype><collection/></resourcetype></prop><status>HTTP/1.1 200 OK</status></propstat></response>
<response><href>%[1]s/dav/%%E5%%89%%A7%%E9%%9B%%86/S01E02.mkv</href><propstat><prop><resourcetype/><getcontentlength>20</getcontentlength></prop><status>HTTP/1.1 200 OK</status></propstat></response>
<response><href>%[1]s/dav/%%E5%%89%%A7%%E9%%9B%%86/S01E01.mkv</href><propstat><prop><resourcetype/><getcontentlength>10</getcontentlength></prop><status>HTTP/1.1 200 OK</status></propstat><propstat><prop><displayname/></prop><status>HTTP/1.1 404 Not Found</status></propstat></response>
<response><href>/dav/%%E5%%89%%A7%%E9%%9B%%86/S01E01.zh.srt</href><propstat><prop><resourcetype/></prop><status>HTTP/1.1 200 OK</status></propstat></response>
</multistatus>`
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" || r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		switch r.URL.Path {
		case "/dav/":
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, root)
		case "/dav/剧集/":
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, show, srv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()
	lib := RemoteLibrary{ID: "dav", Name: "NAS", Kind: RemoteWebDAV, BaseURL: srv.URL + "/dav/", Username: "user", Password: "pass"}

	got, err := c.BrowseRemote(ctx, lib, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Path != "/剧集" || !got[0].IsDir || got[1].Path != "/Movie One.mp4" || got[1].Size != 1234 ||
		!got[1].Modified.Equal(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)) || got[1].LibraryID != "dav" {
		t.Fatalf("browse root = %+v", got)
	}
	got, err = c.BrowseRemote(ctx, lib, "/剧集")
	if err != nil || len(got) != 2 || got[0].Name != "S01E01.mkv" || got[0].Size != 10 || got[1].Name != "S01E02.mkv" {
		t.Fatalf("browse show: %v %+v", err, got)
	}

	got, err = c.SearchRemote(ctx, lib, "s01")
	if err != nil || len(got) != 2 || got[0].Path != "/剧集/S01E01.mkv" || got[1].Path != "/剧集/S01E02.mkv" {
		t.Fatalf("search: %v %+v", err, got)
	}

	play, err := c.PlayRemote(ctx, lib, "/剧集/S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	want := &RemotePlayResult{
		URL:              srv.URL + "/dav/%E5%89%A7%E9%9B%86/S01E01.mkv",
		Headers:          map[string]string{"Authorization": wantAuth},
		Subs:             []SubtitleTrack{{URL: srv.URL + "/dav/%E5%89%A7%E9%9B%86/S01E01.zh.srt", Name: "S01E01.zh.srt", Lang: "zh", Format: "srt"}},
		NeedExternalHint: SuggestExternalPlayerHint("x.mkv", "", runtime.GOOS),
	}
	if !reflect.DeepEqual(play, want) {
		t.Fatalf("play = %+v\nwant %+v", play, want)
	}

	lib.Password = "wrong"
	var status *statusError
	if _, err := c.BrowseRemote(ctx, lib, ""); !errors.As(err, &status) || status.Code != http.StatusUnauthorized {
		t.Fatalf("bad credentials error = %v", err)
	}
}

func TestMergeSearchHits(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"流浪地球2 [4K]":      "流浪地球2",
		"【高清】流浪地球2 1080p": "流浪地球2",
		"流浪地球2 HD国语版":     "流浪地球2",
		"流浪地球2（2023）TC":   "流浪地球2",
		"三体 [第二季]":        "三体第二季",
		"Watch Dogs":      "watchdogs",
		"Pets: 宠物":        "pets宠物",
		"[4K]":            "[4k]",
		"让子弹飞 未删减 中字 双语":  "让子弹飞",
	} {
		if got := NormalizeTitle(in); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}

	hits := []SearchHit{
		{SiteKey: "a", SiteName: "站A", Items: []Vod{{ID: "9", Title: "满江红"}, {ID: "1", Title: "流浪地球2 [4K]", Year: "2023"}}},
		{SiteKey: "b", SiteName: "站B", Items: []Vod{
			{SiteKey: "b", ID: "7", Title: "流浪地球2 HD国语", CoverURL: "c", Score: "0.0"},
			{SiteKey: "b", ID: "7", Title: "流浪地球2（2023）"},
		}},
		{SiteKey: "c", Err: "timeout"},
		{SiteKey: "d", SiteName: "站D", Items: []Vod{{ID: "3", Title: "【高清】流浪地球2 1080p", Score: "8.3", Remarks: "HD"}, {ID: "4", Title: "三体 [第二季]"}, {ID: "5", Title: "三体"}, {ID: "6", Title: "满江红 蓝光"}}},
	}
	groupKeys := func(got []MergedVod) []string {
		var keys []string
		for _, g := range got {
			keys = append(keys, fmt.Sprintf("%s:%d", g.Key, len(g.Hits)))
		}
		return keys
	}
	got := MergeSearchHits("", hits)
	if keys, want := groupKeys(got), []string{"流浪地球2:3", "满江红:2", "三体第二季:1", "三体:1"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("groups = %v, want %v", keys, want)
	}
	// The title searched for comes first, then titles starting with it, even
	// when other titles were found on more sites.
	if keys, want := groupKeys(MergeSearchHits("三体", hits)), []string{"三体:1", "三体第二季:1", "流浪地球2:3", "满江红:2"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("groups for 三体 = %v, want %v", keys, want)
	}
	top := got[0]
	if top.Title != "流浪地球2 [4K]" || top.Year != "2023" || top.CoverURL != "c" || top.Score != "8.3" || top.Remarks != "HD" {
		t.Fatalf("merged metadata = %+v", top)
	}
	if top.Hits[0].SiteName != "站A" || top.Hits[1].SiteKey != "b" || top.Hits[2].SiteKey != "d" {
		t.Fatalf("hits = %+v", top.Hits)
	}
}

func TestProbeSites(t *testing.T) {
	t.Parallel()
	home := `{"class":[{"type_id":"1","type_name":"电影"},{"type_id":"2","type_name":"剧集"}],"list":[{"vod_id":"1","vod_name":"x","vod_pic":"p"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			time.Sleep(150 * time.Millisecond)
			io.WriteString(w, home)
		case "/fast":
			io.WriteString(w, home)
		default:
			http.Error(w, "down", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	sites := []Site{
		{Key: "slow", Name: "慢", Type: SiteCMSJSON, API: srv.URL + "/slow"},
		{Key: "jar", Name: "JAR", Type: SiteSpider, API: "csp_X"},
		{Key: "fast", Name: "快", Type: SiteCMSJSON, API: srv.URL + "/fast"},
		{Key: "fail", Name: "坏", Type: SiteCMSJSON, API: srv.URL + "/fail"},
	}
	var done []string
	probes := newTestClient().ProbeSites(context.Background(), sites, func(p SiteProbe) { done = append(done, p.SiteKey) })
	if len(probes) != 3 || probes[0].SiteKey != "slow" || probes[1].SiteKey != "fast" || probes[2].SiteKey != "fail" {
		t.Fatalf("probes = %+v", probes)
	}
	if p := probes[0]; !p.OK || p.CategoryCount != 2 || p.LatencyMs < 150 || p.Err != "" {
		t.Fatalf("slow probe = %+v", p)
	}
	if p := probes[1]; !p.OK || p.CategoryCount != 2 {
		t.Fatalf("fast probe = %+v", p)
	}
	if p := probes[2]; p.OK || !strings.Contains(p.Err, "500") {
		t.Fatalf("fail probe = %+v", p)
	}
	if len(done) != 3 || done[2] != "slow" {
		t.Fatalf("onDone order = %v, want slow last", done)
	}
}

func TestParseTextConfig(t *testing.T) {
	t.Parallel()
	c := newTestClient()
	ctx := context.Background()
	type siteSig struct {
		Name string
		Type SiteType
		API  string
	}
	sigs := func(cfg *LoadedConfig) []siteSig {
		var out []siteSig
		for _, s := range cfg.Sites {
			out = append(out, siteSig{s.Name, s.Type, s.API})
		}
		return out
	}

	cfg, err := c.ParseTextConfig(ctx, "# 我的源\n电影天堂|https://a.example/api.php/provide/vod/\nT4源｜https://b.example/t4/abc\n"+
		"XML站,https://c.example/api.php/provide/vod/at/xml/\n直播,rtmp://x\n随便写点\n|https://d.example/api.php/provide/vod\n电影天堂|https://a.example/api.php/provide/vod/\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []siteSig{
		{"电影天堂", SiteCMSJSON, "https://a.example/api.php/provide/vod/"},
		{"T4源", SiteT4, "https://b.example/t4/abc"},
		{"XML站", SiteCMSXML, "https://c.example/api.php/provide/vod/at/xml/"},
		{"d.example", SiteCMSJSON, "https://d.example/api.php/provide/vod"},
	}
	if got := sigs(cfg); !reflect.DeepEqual(got, want) || cfg.Diag.SupportedSites != 4 || !cfg.Sites[0].CanSearch() {
		t.Fatalf("lines = %+v diag=%+v", got, cfg.Diag)
	}

	cfg, err = c.ParseTextConfig(ctx, `[{"name":"A","api":"https://x.example/t4/1"},{"key":"b","name":"B","api":"https://y.example/api.php","type":0},{"name":"J","api":"csp_X","type":3}]`)
	if err != nil {
		t.Fatal(err)
	}
	if got := sigs(cfg); !reflect.DeepEqual(got, []siteSig{{"A", SiteT4, "https://x.example/t4/1"}, {"B", SiteCMSXML, "https://y.example/api.php"}}) || cfg.Diag.SkippedType3 != 1 {
		t.Fatalf("array = %+v diag=%+v", got, cfg.Diag)
	}

	cfg, err = c.ParseTextConfig(ctx, `{"sites":[{"key":"k","name":"K","type":1,"api":"https://k.example/"}],"parses":[{"name":"p","type":1,"url":"https://jx.example/?url="}]}`)
	if err != nil || len(cfg.Sites) != 1 || cfg.Sites[0].Key != "k" || len(cfg.Parses) != 1 {
		t.Fatalf("tvbox json: %v %+v", err, cfg)
	}
	c.mu.RLock()
	parses := len(c.parses)
	c.mu.RUnlock()
	if parses != 1 {
		t.Fatalf("Play parse rules = %d, want 1", parses)
	}

	cfg, err = c.ParseTextConfig(ctx, "#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV-1\nhttp://live.example/1.m3u8\n")
	if err != nil || len(cfg.Lives) != 1 || len(cfg.Lives[0].Channels) != 1 || cfg.Lives[0].Channels[0].Name != "CCTV-1" {
		t.Fatalf("m3u: %v %+v", err, cfg)
	}

	if _, err := c.ParseTextConfig(ctx, "  "); !errors.Is(err, ErrEmptySubscription) {
		t.Fatalf("blank: %v", err)
	}
	if _, err := c.ParseTextConfig(ctx, "这不是配置"); err == nil {
		t.Fatal("junk text should fail")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sites.json" {
			io.WriteString(w, `[{"name":"A","api":"https://x.example/t4/1"}]`)
			return
		}
		io.WriteString(w, "甲|https://a.example/api.php/provide/vod/\n乙|https://b.example/t4/x\n")
	}))
	defer srv.Close()
	if cfg, err = c.LoadConfig(ctx, srv.URL+"/sites.txt", ""); err != nil || len(cfg.Sites) != 2 || cfg.Sites[1].Type != SiteT4 {
		t.Fatalf("LoadConfig line list: %v %+v", err, cfg)
	}
	if cfg, err = c.LoadConfig(ctx, srv.URL+"/sites.json", ""); err != nil || len(cfg.Sites) != 1 || cfg.Sites[0].Type != SiteT4 {
		t.Fatalf("LoadConfig site array: %v %+v", err, cfg)
	}
}

func TestStoreLibrariesAndPrefs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := NewStore(dir)
	if !s.LoadState().AdsFiltered() {
		t.Fatal("ad filtering should default on")
	}
	if st := s.LoadState(); st.DefaultExternalPlayer {
		t.Fatal("external player should default off")
	} else {
		st.DefaultExternalPlayer = true
		if err := s.SaveState(st); err != nil || !NewStore(dir).LoadState().DefaultExternalPlayer {
			t.Fatalf("default external player not persisted: %v", err)
		}
	}
	lib, st, err := s.AddLibrary(RemoteLibrary{Kind: RemoteWebDAV, BaseURL: " nas.local:5005/dav/ ", Username: "u", Password: "p", RootPath: `影视\`})
	if err != nil {
		t.Fatal(err)
	}
	if lib.ID == "" || lib.AddedAt.IsZero() || lib.BaseURL != "http://nas.local:5005/dav" || lib.RootPath != "/影视" || lib.Name != "nas.local:5005" || len(st.Libraries) != 1 {
		t.Fatalf("added = %+v", lib)
	}
	edit := lib
	edit.Name, edit.AddedAt = "NAS", time.Time{}
	if got, st, err := s.AddLibrary(edit); err != nil || got.ID != lib.ID || !got.AddedAt.Equal(lib.AddedAt) || len(st.Libraries) != 1 {
		t.Fatalf("edit: %v %+v", err, got)
	}
	ol, _, err := s.AddLibrary(RemoteLibrary{Name: "OL", BaseURL: "https://ol.example"})
	if err != nil || ol.Kind != RemoteOpenList || ol.RootPath != "/" {
		t.Fatalf("openlist: %v %+v", err, ol)
	}
	if _, _, err := s.AddLibrary(RemoteLibrary{BaseURL: "  "}); err == nil {
		t.Fatal("empty address should fail")
	}
	if _, err := s.SetTMDBKey("  key  "); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFilterAds(false); err != nil {
		t.Fatal(err)
	}

	st = NewStore(dir).LoadState()
	if len(st.Libraries) != 2 || st.Libraries[0].Name != "NAS" || st.Libraries[0].Password != "p" || st.Libraries[1].ID != ol.ID ||
		st.TMDBKey != "key" || st.AdsFiltered() {
		t.Fatalf("reloaded = %+v", st)
	}
	*st.FilterAds = true
	st.Libraries[0].Name = "changed"
	if cur := s.LoadState(); cur.AdsFiltered() || cur.Libraries[0].Name != "NAS" {
		t.Fatal("LoadState must return a copy")
	}

	if _, err := s.RemoveLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if st = NewStore(dir).LoadState(); len(st.Libraries) != 1 || st.Libraries[0].ID != ol.ID {
		t.Fatalf("after remove = %+v", st.Libraries)
	}
}

func TestBuiltinCineFlowConfig(t *testing.T) {
	t.Parallel()
	c := New(Config{})
	cfg, err := c.LoadConfig(context.Background(), BuiltinCineFlowURL, "")
	if err != nil {
		t.Fatalf("LoadConfig builtin: %v", err)
	}
	if cfg.SourceURL != BuiltinCineFlowURL || len(cfg.Sites) != 11 || cfg.Diag.SupportedSites != 11 {
		t.Fatalf("builtin cfg = %+v", cfg)
	}
	keys := map[string]bool{}
	apis := map[string]bool{}
	for _, s := range cfg.Sites {
		if s.Type != SiteCMSJSON || !s.CanSearch() || s.Key == "" || s.Name == "" || s.API == "" {
			t.Fatalf("invalid builtin site: %+v", s)
		}
		if keys[s.Key] || apis[s.API] {
			t.Fatalf("duplicate builtin site: %+v", s)
		}
		keys[s.Key], apis[s.API] = true, true
	}
}

func TestPickDefaultRoute(t *testing.T) {
	t.Parallel()
	routes := []PlayRoute{
		{Flag: "feifan", Episodes: []Episode{{Name: "HD中字", URL: "https://vip.ffzy-plays.com/share/abc"}}},
		{Flag: "ffm3u8", Episodes: []Episode{{Name: "HD中字", URL: "https://vip.ffzy-plays.com/2026/index.m3u8"}}},
	}
	if got := PickDefaultRoute(routes, ""); got != 1 {
		t.Fatalf("PickDefaultRoute default = %d, want 1 (ffm3u8)", got)
	}
	if got := PickDefaultRoute(routes, "feifan"); got != 0 {
		t.Fatalf("PickDefaultRoute explicit = %d, want 0 (feifan)", got)
	}
}

func TestMediaClientDirectFirstAndProxyFallback(t *testing.T) {
	t.Parallel()
	var proxyHits, directHits int
	directStatus := http.StatusOK
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits++
		w.WriteHeader(directStatus)
		if directStatus == http.StatusOK {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXTINF:6,\nseg0.ts\n")
		}
	}))
	defer directSrv.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		io.WriteString(w, "#EXTM3U\n#EXTINF:6,\nproxied.ts\n")
	}))
	defer proxySrv.Close()

	c := New(Config{ProxyURL: proxySrv.URL})
	u, err := url.Parse(directSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.directTr = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, u.Host)
		},
	}

	// 1) Domestic CDN reachable direct never hits the proxy.
	req, _ := http.NewRequest(http.MethodGet, "http://cdn.cn.example/live/index.m3u8", nil)
	resp, err := c.MediaClient().Do(req)
	if err != nil {
		t.Fatalf("direct MediaClient.Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "seg0.ts") || proxyHits != 0 || directHits != 1 {
		t.Fatalf("direct first = status:%d proxy:%d direct:%d body:%q", resp.StatusCode, proxyHits, directHits, string(body))
	}

	// 2) Overseas host failing direct falls back to proxy and caches proxy preference.
	directStatus = http.StatusForbidden
	req2, _ := http.NewRequest(http.MethodGet, "http://overseas.example/live/index.m3u8", nil)
	resp2, err := c.MediaClient().Do(req2)
	if err != nil {
		t.Fatalf("fallback MediaClient.Do: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "proxied.ts") || proxyHits != 1 || directHits != 2 {
		t.Fatalf("proxy fallback = status:%d proxy:%d direct:%d", resp2.StatusCode, proxyHits, directHits)
	}

	// 3) Subsequent segment on that overseas host goes straight to proxy.
	req3, _ := http.NewRequest(http.MethodGet, "http://overseas.example/live/seg1.ts", nil)
	resp3, err := c.MediaClient().Do(req3)
	if err != nil {
		t.Fatalf("cached proxy MediaClient.Do: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || proxyHits != 2 || directHits != 2 {
		t.Fatalf("cached proxy = status:%d proxy:%d direct:%d", resp3.StatusCode, proxyHits, directHits)
	}
}

func TestMediaClientSendsTVBoxUAWhenSiteGivesNone(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ua := r.UserAgent(); ua == "" || strings.HasPrefix(ua, "Go-http-client") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		io.WriteString(w, r.UserAgent())
	}))
	defer srv.Close()
	c := New(Config{})

	for _, tc := range []struct{ siteUA, want string }{
		{"", TVBoxUserAgent},
		{"MySite/1.0", "MySite/1.0"},
	} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/index.m3u8", nil)
		if tc.siteUA != "" {
			req.Header.Set("User-Agent", tc.siteUA)
		}
		resp, err := c.MediaClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != tc.want {
			t.Fatalf("site UA %q: status %d, server saw %q, want %q", tc.siteUA, resp.StatusCode, body, tc.want)
		}
	}
}

func TestNormalizeTitleKeepsCommentarySeparate(t *testing.T) {
	t.Parallel()
	if NormalizeTitle("蜘蛛侠：平行宇宙[电影解说]") == NormalizeTitle("蜘蛛侠：平行宇宙") {
		t.Fatal("[电影解说] should not merge with the main movie title")
	}
}

func TestPlayEncodesRawMediaPaths(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"parse":0,"url":["原画","https://cdn/HD中字/index.m3u8","高清","https://cdn/a%20b/第2集 .mp4?n=名&x=%E4%B8%AD"]}`)
	}))
	defer srv.Close()
	c := newTestClient()
	pr, err := c.Play(context.Background(), Site{Key: "t4", Name: "T4", Type: SiteT4, API: srv.URL}, "f", "multi")
	if err != nil {
		t.Fatal(err)
	}
	want := []PlayStream{
		{"原画", "https://cdn/HD%E4%B8%AD%E5%AD%97/index.m3u8"},
		{"高清", "https://cdn/a%20b/%E7%AC%AC2%E9%9B%86%20.mp4?n=%E5%90%8D&x=%E4%B8%AD"},
	}
	if pr.URL != want[0].URL || !reflect.DeepEqual(pr.Streams, want) {
		t.Fatalf("play = %q %+v", pr.URL, pr.Streams)
	}

	pr, err = c.Play(context.Background(), Site{Key: "cms", Name: "暴风", Type: SiteCMSJSON, API: srv.URL}, "bf", "https://v.bf/20251130/HD中字/index.m3u8")
	if err != nil || pr.Parse || pr.URL != "https://v.bf/20251130/HD%E4%B8%AD%E5%AD%97/index.m3u8" {
		t.Fatalf("cms play = %+v, %v", pr, err)
	}

	for raw, want := range map[string]string{
		"https://h/100%真/a.mp4#片头":      "https://h/100%25%E7%9C%9F/a.mp4#片头",
		"https://h/a%2Fb.m3u8":          "https://h/a%2Fb.m3u8",
		" http://用户:p@h:8080/x y.ts ":   "http://用户:p@h:8080/x%20y.ts",
		"https://h":                     "https://h",
		"rtmp://h/直播":                   "rtmp://h/直播",
		"magnet:?xt=urn:btih:abc&dn=中文": "magnet:?xt=urn:btih:abc&dn=中文",
	} {
		if got := safeMediaURL(raw); got != want {
			t.Errorf("safeMediaURL(%q) = %q, want %q", raw, got, want)
		}
	}
	if chs := parseLiveTXT("央视,http://live/CCTV1 高清.m3u8$线路1#rtmp://r/央视", nil, true); len(chs) != 1 ||
		!reflect.DeepEqual(chs[0].URLs, []string{"http://live/CCTV1%20%E9%AB%98%E6%B8%85.m3u8", "rtmp://r/央视"}) {
		t.Fatalf("live txt = %+v", chs)
	}
}

func TestRankDiscoverItems(t *testing.T) {
	t.Parallel()
	titles := func(items []DiscoverItem) []string {
		var out []string
		for _, it := range items {
			out = append(out, it.Title)
		}
		return out
	}
	indexOf := func(items []DiscoverItem, title string) int {
		for i, it := range items {
			if it.Title == title {
				return i
			}
		}
		return -1
	}
	var items []DiscoverItem
	for i := range 30 {
		items = append(items, DiscoverItem{ID: fmt.Sprint(i), Title: fmt.Sprintf("热门%02d", i), Genres: []string{"剧情"}})
	}
	items[2] = DiscoverItem{ID: "w", Title: "流浪地球", Genres: []string{"科幻", "冒险"}}
	items[10] = DiscoverItem{ID: "s", Title: "庆余年 第二季", Genres: []string{"古装"}}
	items[14] = DiscoverItem{ID: "g", Title: "星际穿越", Genres: []string{"科幻"}}
	items[18] = DiscoverItem{ID: "q", Title: "隐秘的角落", Genres: []string{"悬疑", "犯罪"}}
	items[28] = DiscoverItem{ID: "all", Title: "庆余年 番外", Genres: []string{"科幻", "悬疑"}}
	orig := append([]DiscoverItem(nil), items...)

	if got := RankDiscoverItems(items, nil, nil, nil); !reflect.DeepEqual(got, items) {
		t.Fatalf("no signals reordered: %v", titles(got))
	}
	if got := RankDiscoverItems(nil, []HistoryEntry{{Title: "x"}}, nil, nil); len(got) != 0 {
		t.Fatalf("empty items = %v", got)
	}

	history := []HistoryEntry{{Title: "流浪地球", UpdatedAt: time.Now()}}
	favorites := []FavoriteEntry{{Title: "庆余年·第一季"}, {Title: "庆余年"}}
	got := RankDiscoverItems(items, history, favorites, []string{"悬疑烧脑", "a"})
	if !reflect.DeepEqual(items, orig) {
		t.Fatal("RankDiscoverItems modified its input")
	}
	if len(got) != len(items) {
		t.Fatalf("got %d items, want %d", len(got), len(items))
	}
	for _, c := range []struct {
		title string
		moved func(before, after int) bool
		why   string
	}{
		{"流浪地球", func(b, a int) bool { return a > b }, "watched moves back"},
		{"庆余年 第二季", func(b, a int) bool { return a < b }, "sequel of a favorite moves forward"},
		{"星际穿越", func(b, a int) bool { return a < b }, "genre of a watched title moves forward"},
		{"隐秘的角落", func(b, a int) bool { return a < b }, "genre named by a searched mood moves forward"},
		{"庆余年 番外", func(b, a int) bool { return a < b && b-a <= 8 }, "strongest preference moves at most 8 places"},
		{"热门00", func(b, a int) bool { return a == b }, "fresh head of the list stays put"},
	} {
		if b, a := indexOf(items, c.title), indexOf(got, c.title); !c.moved(b, a) {
			t.Errorf("%s: %s went %d -> %d\n%v", c.why, c.title, b, a, titles(got))
		}
	}
}

func TestParseFolderItems(t *testing.T) {
	t.Parallel()
	r, err := parseJSONResult(Site{Key: "alist"}, []byte(`{"list":[{"vod_id":"/电影","vod_name":"电影","vod_tag":"folder"},{"vod_id":"/电影/a.mkv","vod_name":"a.mkv","vod_tag":"file"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.items) != 2 || !r.items[0].Folder || r.items[1].Folder {
		t.Fatalf("items = %+v", r.items)
	}
}

// Relative references anywhere in a config resolve against its URL, as
// FongMi's Decoder.fix does; a .js address keeps the "./" in its query.
func TestFixRelativeRefs(t *testing.T) {
	t.Parallel()
	in := `{"spider":"./pg.jar","sites":[{"ext":"./lib/tokenm.json$$$./lib/douban.json"},{"ext":"{'token': './lib/tokenm.json'}"},{"api":"../drpy/a.js?f=./x"}]}`
	want := `{"spider":"http://h/pg/pg.jar","sites":[{"ext":"http://h/pg/lib/tokenm.json$$$http://h/pg/lib/douban.json"},{"ext":"{'token': 'http://h/pg/lib/tokenm.json'}"},{"api":"http://h/drpy/a.js?f=./x"}]}`
	if got := fixRelativeRefs("http://h/pg/jsm.json", in); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestUnwrapLocalProxyURL(t *testing.T) {
	t.Parallel()
	cfg, err := New(Config{}).ParseTextConfig(context.Background(), `{
		"sites": [
			{"key":"bf","name":"暴風","type":1,"api":"http://127.0.0.1:10079/p/0/proxy/https://bfzyapi.com/api.php/provide/vod?"},
			{"key":"lz","name":"量子","type":1,"api":"http://127.0.0.1:10079/p/0/proxy/http://cj.lziapi.com/api.php/provide/vod/?"},
			{"key":"ok","name":"直连","type":1,"api":"https://360zy.com/api.php/seaxml/vod/"}
		],
		"lives": [
			{"name":"公网代理","url":"http://127.0.0.1:10079/c/3600/proxy/https://fanmingming.com/txt?url=https://a/b.m3u"},
			{"name":"本地服务","url":"http://127.0.0.1:10079/c/3600/null/http://127.0.0.1:35456/tv.m3u"}
		]
	}`)
	if err != nil {
		t.Fatal(err)
	}
	wantAPIs := []string{
		"https://bfzyapi.com/api.php/provide/vod?",
		"http://cj.lziapi.com/api.php/provide/vod/?",
		"https://360zy.com/api.php/seaxml/vod/",
	}
	for i, want := range wantAPIs {
		if cfg.Sites[i].API != want {
			t.Errorf("site[%d].API = %q, want %q", i, cfg.Sites[i].API, want)
		}
	}
	if cfg.Lives[0].URL != "https://fanmingming.com/txt?url=https://a/b.m3u" {
		t.Errorf("live[0].URL = %q", cfg.Lives[0].URL)
	}
	if cfg.Lives[1].URL != "http://127.0.0.1:10079/c/3600/null/http://127.0.0.1:35456/tv.m3u" {
		t.Errorf("loopback target should not be unwrapped: %q", cfg.Lives[1].URL)
	}
	// Both 10078 and 10079 wrap a base64-encoded inner URL (e.g. PG's quark proxy on 127.0.0.1:9978/9979).
	inner9978 := "http://127.0.0.1:9978/proxy?do=quark&file_id=abc&file_name=ep1.mkv"
	wrapped10078 := "http://127.0.0.1:10078/p/32/null/131072/" + url.PathEscape(base64.StdEncoding.EncodeToString([]byte(inner9978))) + "/ep1.mkv"
	if got := unwrapLocalProxyURL(wrapped10078); got != inner9978 {
		t.Errorf("unwrap 10078 = %q, want %q", got, inner9978)
	}
	inner9979 := "http://127.0.0.1:9979/proxy?do=quark&type=dwnz&file_id=abc&share_id=def"
	wrapped10079 := "http://127.0.0.1:10079/p/32/null/262144/" + url.PathEscape(base64.StdEncoding.EncodeToString([]byte(inner9979))) + "/01.mp4"
	if got := unwrapLocalProxyURL(wrapped10079); got != inner9979 {
		t.Errorf("unwrap 10079 base64 = %q, want %q", got, inner9979)
	}
	doviInner := "https://cdn.example/dv.mkv"
	if got := unwrapLocalProxyURL("http://127.0.0.1:10078/dovi/stream.mkv?u=" + url.QueryEscape(doviInner)); got != doviInner {
		t.Errorf("unwrap dovi = %q, want %q", got, doviInner)
	}
}

func TestPlayResolvesDwnzAndInlineHeaders(t *testing.T) {
	t.Parallel()
	var dwnzBody string
	ctrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxy" && r.URL.Query().Get("type") == "dwnz" {
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, dwnzBody)
			return
		}
		http.NotFound(w, r)
	}))
	defer ctrl.Close()

	// Build a T4 server that returns wrapped 10079 dwnz URLs and inline @Header URLs.
	var playPayload string
	t4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, playPayload)
	}))
	defer t4.Close()

	c := New(Config{})
	site := Site{Key: "pg", Name: "玩偶", Type: SiteT4, API: t4.URL}
	dwnzURL := ctrl.URL + "/proxy?do=quark&type=dwnz&file_id=f1&share_id=s1"
	wrapped10079 := "http://127.0.0.1:10079/p/32/null/262144/" + url.PathEscape(base64.StdEncoding.EncodeToString([]byte(dwnzURL))) + "/01.mp4"

	// Case 1: logged-in quark dwnz returns real direct URL + two @Headers blocks separated by ###TS:0.
	dwnzBody = `https://dl.quark.example/01.mp4@Headers={"X-Test":"1"}###TS:0@Headers={"Cookie":"__sdid=ok","Referer":"http:\/\/pan.quark.cn\/"}`
	playPayload = fmt.Sprintf(`{"parse":0,"url":%q}`, wrapped10079)
	pr, err := c.Play(context.Background(), site, "夸克R原畫", "ep1")
	if err != nil {
		t.Fatalf("Play(dwnz ok): %v", err)
	}
	if pr.URL != "https://dl.quark.example/01.mp4" {
		t.Fatalf("pr.URL = %q, want direct quark URL", pr.URL)
	}
	if pr.Headers["Cookie"] != "__sdid=ok" || pr.Headers["Referer"] != "http://pan.quark.cn/" || pr.Headers["X-Test"] != "1" {
		t.Fatalf("pr.Headers = %+v", pr.Headers)
	}

	// Case 2: unauthenticated dwnz returns empty URL prefix (starts with @Headers=).
	dwnzBody = `@Headers={"X-AIRecommend-Episode-Name":"MDEubXA0"}###TS:0@Headers={"Cookie":"__sdid=anon"}`
	if _, err := c.Play(context.Background(), site, "夸克R原畫", "ep1"); !errors.Is(err, ErrNoPlayableURL) || !strings.Contains(err.Error(), "网盘原画未返回播放直链") {
		t.Fatalf("Play(dwnz empty) err = %v, want ErrNoPlayableURL with hint", err)
	}

	// Case 3: inline @Referer / @User-Agent suffixes on a regular play URL.
	playPayload = `{"parse":0,"url":"https://cdn.example/clip.mp4@Referer=https://site.example/@User-Agent=CustomUA"}`
	pr, err = c.Play(context.Background(), site, "直链", "ep2")
	if err != nil {
		t.Fatalf("Play(inline headers): %v", err)
	}
	if pr.URL != "https://cdn.example/clip.mp4" || pr.Headers["Referer"] != "https://site.example/" || pr.Headers["User-Agent"] != "CustomUA" {
		t.Fatalf("inline headers result = %+v", pr)
	}
}

func TestMediaClientSlowDirectHotSwitchesToProxy(t *testing.T) {
	origWin, origStall, origMin, origBody := slowDirectWindow, slowDirectStallTimeout, slowDirectMinBytes, slowDirectMinBodyBytes
	slowDirectWindow = 60 * time.Millisecond
	slowDirectStallTimeout = 200 * time.Millisecond
	slowDirectMinBytes = 32 << 10
	slowDirectMinBodyBytes = 32 << 10
	t.Cleanup(func() {
		slowDirectWindow, slowDirectStallTimeout, slowDirectMinBytes, slowDirectMinBodyBytes = origWin, origStall, origMin, origBody
	})

	payload := make([]byte, 128<<10)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	var directHits, proxyHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		fl, _ := w.(http.Flusher)
		for off := 0; off < len(payload); off += 2048 {
			end := min(off+2048, len(payload))
			if _, err := w.Write(payload[off:end]); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(35 * time.Millisecond):
			}
		}
	}))
	defer directSrv.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.ServeContent(w, r, "seg0.ts", time.Unix(0, 0), bytes.NewReader(payload))
	}))
	defer proxySrv.Close()

	c := New(Config{ProxyURL: proxySrv.URL})
	du, _ := url.Parse(directSrv.URL)
	c.directTr = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, du.Host)
		},
	}

	req, _ := http.NewRequest(http.MethodGet, "http://slow.overseas.example/seg0.ts", nil)
	resp, err := c.MediaClient().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("hot-switched stream bytes mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if proxyHits.Load() != 1 || directHits.Load() != 1 || !c.prefersProxy("slow.overseas.example") {
		t.Fatalf("expected 1 direct + 1 proxy switch and cached preference: direct=%d proxy=%d prefers=%v",
			directHits.Load(), proxyHits.Load(), c.prefersProxy("slow.overseas.example"))
	}
}

func TestMediaClientSlowSwitchKeepsResponseOffset(t *testing.T) {
	origWin, origStall, origMin, origBody := slowDirectWindow, slowDirectStallTimeout, slowDirectMinBytes, slowDirectMinBodyBytes
	slowDirectWindow = 60 * time.Millisecond
	slowDirectStallTimeout = 200 * time.Millisecond
	slowDirectMinBytes = 32 << 10
	slowDirectMinBodyBytes = 16 << 10
	t.Cleanup(func() {
		slowDirectWindow, slowDirectStallTimeout, slowDirectMinBytes, slowDirectMinBodyBytes = origWin, origStall, origMin, origBody
	})
	payload := make([]byte, 128<<10)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	for _, tc := range []struct {
		name, rng string
		status    int // what the direct CDN answers
		start     int
	}{
		{"range ignored", "bytes=4096-", http.StatusOK, 0},
		{"suffix range", fmt.Sprintf("bytes=-%d", len(payload)-96<<10), http.StatusPartialContent, 96 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := payload[tc.start:]
				if tc.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", tc.start, len(payload)-1, len(payload)))
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(tc.status)
				fl, _ := w.(http.Flusher)
				for off := 0; off < len(body); off += 2048 {
					if _, err := w.Write(body[off:min(off+2048, len(body))]); err != nil {
						return
					}
					fl.Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(35 * time.Millisecond):
					}
				}
			}))
			defer directSrv.Close()
			proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "a.mp4", time.Unix(0, 0), bytes.NewReader(payload))
			}))
			defer proxySrv.Close()

			c := New(Config{ProxyURL: proxySrv.URL})
			du, _ := url.Parse(directSrv.URL)
			c.directTr = &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, du.Host)
				},
			}
			req, _ := http.NewRequest(http.MethodGet, "http://slow.overseas.example/a.mp4", nil)
			req.Header.Set("Range", tc.rng)
			resp, err := c.MediaClient().Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(got, payload[tc.start:]) {
				t.Fatalf("stream bytes do not continue the direct response (%d bytes, want %d)", len(got), len(payload)-tc.start)
			}
		})
	}
}
