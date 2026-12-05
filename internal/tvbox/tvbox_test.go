package tvbox

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient() *Client { return New(Config{}) }

func encrypt2423(t *testing.T, plain, key, iv string) string {
	t.Helper()
	block, err := aes.NewCipher([]byte(padZeros(key)))
	if err != nil {
		t.Fatal(err)
	}
	p := []byte(plain)
	n := aes.BlockSize - len(p)%aes.BlockSize
	p = append(p, bytes.Repeat([]byte{byte(n)}, n)...)
	ct := make([]byte, len(p))
	cipher.NewCBCEncrypter(block, []byte(padZeros(iv))).CryptBlocks(ct, p)
	return hex.EncodeToString([]byte("$#"+key+"#$")) + hex.EncodeToString(ct) + hex.EncodeToString([]byte(iv))
}

const sampleConfig = `{
  // TVBox comment with a url-like "http://x" inside
  "spider": "./jar/spider.jar",
  /* block comment */
  "logo": "./logo.png",
  "sites": [
    {"key":"t4","name":"T4 站","type":4,"api":"./t4","ext":{"token":"a//b"},"header":"{\"Referer\":\"https://r.example/\"}","searchable":"1","filterable":true,"timeout":5},
    {"key":"cms","name":"CMS","type":1,"api":"https://cms.example/api.php/provide/vod/","searchable":0,"categories":["电影"]},
    {"key":"xml","name":"XML","type":0,"api":"../xml.php"},
    {"key":"hidden","name":"隐藏","type":1,"api":"https://h.example/","hide":1},
    {"key":"jar1","name":"豆瓣JAR","type":3,"api":"csp_Douban"},
    {"key":"jar2","name":"玩偶","type":3,"api":"csp_Wogg"}
  ],
  "lives": [
    {"name":"IPTV","type":0,"url":"./live.txt","ua":"okhttp","epg":"https://epg/{name}"},
    {"group":"redirect","channels":[{"name":"旧直播","urls":["proxy://do=live&type=txt&ext=` + "aHR0cHM6Ly9vbGQuZXhhbXBsZS9saXZlLnR4dA" + `"]}]}
  ],
  "parses": [{"name":"JSON解析","type":1,"url":"https://jx.example/?url=","ext":{"flag":["qq"],"header":{"User-Agent":"jx"}}}],
  "flags": ["qq","youku"]
}`

func TestLoadConfigDecoding(t *testing.T) {
	t.Parallel()
	plainJSON := `{"sites":[{"key":"a","name":"A","type":1,"api":"https://a.example/api"}]}`
	encPayload := encrypt2423(t, plainJSON, "tvboxkey", "abcdefghij123")
	mux := http.NewServeMux()
	mux.HandleFunc("/cfg/main.json", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, sampleConfig) })
	mux.HandleFunc("/go", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/cfg/main.json", http.StatusFound) })
	mux.HandleFunc("/b64.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "\xff\xd8junkimagebytesAbCd1234**"+base64.StdEncoding.EncodeToString([]byte(plainJSON)))
	})
	mux.HandleFunc("/enc.txt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, encPayload) })
	mux.HandleFunc("/multi.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"urls":[{"name":"主仓","url":"./go"},{"name":"加密","url":"./enc.txt"}]}`)
	})
	mux.HandleFunc("/loop.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"urls":[{"name":"self","url":"./loop.json"}]}`)
	})
	mux.HandleFunc("/tv.m3u", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV-1\nhttp://live/1.m3u8\n")
	})
	mux.HandleFunc("/sub/pg/abc", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"spider":"./pg/lib/spring.jar;md5;x","sites":[{"key":"py","name":"PG","type":3,"api":"csp_PyProxy"}]}`)
	})
	mux.HandleFunc("/t4/tok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"class":[{"type_id":"1","type_name":"电影"}],"list":[]}`)
	})
	// A 苹果CMS API, as ikunzyapi.com answered on 2026-12-04: the same list
	// for its bare URL and for ?play=&flag=, which it does not know (#123).
	mux.HandleFunc("/api.php/provide/vod", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":1,"msg":"数据列表","page":1,"pagecount":1,"limit":"20","total":1,"list":[{"vod_id":70387,"vod_name":"Doubt","vod_play_from":"ikm3u8"}],"class":[{"type_id":13,"type_name":"日剧"}]}`)
	})
	mux.HandleFunc("/ep1/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:5,\nseg0.ts\n#EXT-X-ENDLIST\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()

	t.Run("comments, flexible fields, relative urls, redirects", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, srv.URL+"/go", "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SourceURL != srv.URL+"/cfg/main.json" {
			t.Fatalf("SourceURL = %q", cfg.SourceURL)
		}
		if len(cfg.Sites) != 3 {
			t.Fatalf("sites = %+v", cfg.Sites)
		}
		t4 := cfg.Sites[0]
		if t4.API != srv.URL+"/cfg/t4" || t4.Ext != `{"token":"a//b"}` || t4.Headers["Referer"] != "https://r.example/" ||
			t4.Searchable != 1 || t4.Filterable != 1 || t4.QuickSearch != 1 || t4.Timeout != 5 {
			t.Fatalf("t4 site = %+v", t4)
		}
		if cfg.Sites[1].Searchable != 0 || !reflect.DeepEqual(cfg.Sites[1].Categories, []string{"电影"}) {
			t.Fatalf("cms site = %+v", cfg.Sites[1])
		}
		if cfg.Sites[2].API != srv.URL+"/xml.php" || cfg.Logo != srv.URL+"/cfg/logo.png" {
			t.Fatalf("relative: xml api %q logo %q", cfg.Sites[2].API, cfg.Logo)
		}
		d := cfg.Diag
		if d.TotalSites != 6 || d.SupportedSites != 3 || d.SkippedType3 != 2 || !reflect.DeepEqual(d.SkippedNames, []string{"豆瓣JAR", "玩偶"}) || d.HasAlistPG || d.Hint == "" {
			t.Fatalf("diag = %+v", d)
		}
		if len(cfg.Lives) != 2 || cfg.Lives[0].URL != srv.URL+"/cfg/live.txt" || cfg.Lives[0].Headers["User-Agent"] != "okhttp" ||
			cfg.Lives[1].URL != "https://old.example/live.txt" {
			t.Fatalf("lives = %+v", cfg.Lives)
		}
		if len(cfg.Parses) != 1 || cfg.Parses[0].Flags[0] != "qq" || cfg.Parses[0].Headers["User-Agent"] != "jx" || len(cfg.Flags) != 2 {
			t.Fatalf("parses = %+v flags = %v", cfg.Parses, cfg.Flags)
		}
	})

	t.Run("base64 and 2423 AES wrappers", func(t *testing.T) {
		for _, p := range []string{"/b64.txt", "/enc.txt"} {
			cfg, err := c.LoadConfig(ctx, srv.URL+p, "")
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			if len(cfg.Sites) != 1 || cfg.Sites[0].API != "https://a.example/api" {
				t.Fatalf("%s sites = %+v", p, cfg.Sites)
			}
		}
	})

	t.Run("multi-repo depots", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, srv.URL+"/multi.json", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Depots) != 2 || cfg.ActiveDepot != srv.URL+"/go" || len(cfg.Sites) != 3 {
			t.Fatalf("default depot: %+v active %q sites %d", cfg.Depots, cfg.ActiveDepot, len(cfg.Sites))
		}
		cfg, err = c.LoadConfig(ctx, srv.URL+"/multi.json", srv.URL+"/enc.txt")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ActiveDepot != srv.URL+"/enc.txt" || len(cfg.Sites) != 1 || len(cfg.Depots) != 2 {
			t.Fatalf("chosen depot: %+v", cfg)
		}
		if _, err := c.LoadConfig(ctx, srv.URL+"/loop.json", ""); err == nil {
			t.Fatal("self-referencing depot should hit the depth guard")
		}
	})

	t.Run("standalone m3u, PG diagnostics, bare T4 endpoint", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, srv.URL+"/tv.m3u", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Lives) != 1 || len(cfg.Lives[0].Channels) != 1 || cfg.Lives[0].Channels[0].Group != "央视" {
			t.Fatalf("m3u lives = %+v", cfg.Lives)
		}
		cfg, err = c.LoadConfig(ctx, srv.URL+"/sub/pg/abc", "")
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.Diag.HasAlistPG || !strings.Contains(cfg.Diag.Hint, "/t4/") || cfg.Diag.SkippedType3 != 1 || len(cfg.Sites) != 0 {
			t.Fatalf("pg diag = %+v", cfg.Diag)
		}
		cfg, err = c.LoadConfig(ctx, srv.URL+"/t4/tok", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Sites) != 1 || cfg.Sites[0].Type != SiteT4 || cfg.Sites[0].API != srv.URL+"/t4/tok" {
			t.Fatalf("bare t4 = %+v", cfg.Sites)
		}
	})

	t.Run("bare 苹果CMS API plays its episode URLs", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, srv.URL+"/api.php/provide/vod", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Sites) != 1 || cfg.Sites[0].Type != SiteCMSJSON || cfg.Sites[0].API != srv.URL+"/api.php/provide/vod" {
			t.Fatalf("bare cms = %+v", cfg.Sites)
		}
		ep := srv.URL + "/ep1/index.m3u8"
		res, err := c.Play(ctx, cfg.Sites[0], "ikm3u8", ep)
		if err != nil || res.URL != ep {
			t.Fatalf("Play = %+v, %v; want %s", res, err, ep)
		}
	})

	t.Run("local file with relative api", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "box.json")
		if err := os.WriteFile(p, []byte(`{"sites":[{"key":"l","name":"L","type":4,"api":"./api.json"}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := c.LoadConfig(ctx, "file://"+filepath.ToSlash(p), "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Sites[0].API != filepath.Join(dir, "api.json") {
			t.Fatalf("local api = %q", cfg.Sites[0].API)
		}
	})

	if _, err := c.LoadConfig(ctx, " ", ""); !errors.Is(err, ErrEmptySubscription) {
		t.Fatalf("empty subscription err = %v", err)
	}
}

// alist-tvbox style T4 server.
func TestT4Actions(t *testing.T) {
	t.Parallel()
	var lastExt atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form
		lastExt.Store(q.Get("extend"))
		switch {
		case q.Get("filter") == "true":
			fmt.Fprint(w, `{"class":[{"type_id":"1","type_name":"电影"},{"type_id":2,"type_name":"剧集"}],
				"filters":{"1":[{"key":"year","name":"年份","value":[{"n":"全部","v":""},{"n":"2024","v":"2024"}]}]},
				"list":[{"vod_id":101,"vod_name":"首页推荐","vod_pic":"https://p/1.jpg"}]}`)
		case q.Get("t") != "":
			ext := ""
			if e := q.Get("ext"); e != "" {
				b, err := base64.RawURLEncoding.DecodeString(e)
				if err != nil {
					http.Error(w, "bad ext", 400)
					return
				}
				ext = string(b)
			}
			fmt.Fprintf(w, `{"page":%s,"pagecount":3,"total":60,"list":[{"vod_id":"c1","vod_name":%q}]}`, q.Get("pg"), ext)
		case q.Get("ids") != "":
			fmt.Fprint(w, `{"list":[{"vod_id":"`+q.Get("ids")+`","vod_name":"示例剧","vod_content":"<p>简介&amp;说明</p>",
				"vod_play_from":"夸克原画$$$115直连","vod_play_url":"第1集$q1#第2集$q2$$$https://x/full.mkv"}]}`)
		case q.Has("wd"):
			fmt.Fprintf(w, `{"list":[{"vod_id":"s1","vod_name":"%s pg=%v"}]}`, q.Get("wd"), q.Has("pg"))
		case q.Get("play") == "multi":
			fmt.Fprint(w, `{"parse":0,"url":["原画","https://cdn/a.m3u8","高清","https://cdn/b.m3u8"]}`)
		case q.Get("play") == "msg":
			fmt.Fprint(w, `{"parse":0,"url":"","msg":"网盘 Cookie 失效"}`)
		case q.Get("play") != "":
			fmt.Fprint(w, `{"parse":"0","url":"https://cdn/v.mkv?sig=1","header":"{\"Cookie\":\"c=1\"}","format":"video/x-matroska",
				"subs":[{"name":"中文","url":"https://s/zh.srt","lang":"zh","format":"application/x-subrip"}],"danmaku":"https://d/1.xml","msg":"ok"}`)
		default:
			http.Error(w, "unknown", 404)
		}
	}))
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()
	site := Site{Key: "t4", Name: "T4", Type: SiteT4, API: srv.URL + "/t4/tok", Searchable: 1, Headers: map[string]string{"Referer": "https://r/"}}

	home, err := c.Home(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if len(home.Categories) != 2 || home.Categories[1].ID != "2" || len(home.Categories[0].Filters) != 1 ||
		home.Categories[0].Filters[0].Options[1].Value != "2024" || home.Items[0].ID != "101" || home.Items[0].SiteKey != "t4" {
		t.Fatalf("home = %+v", home)
	}
	site.Categories = []string{"剧集"}
	if home, _ = c.Home(ctx, site); len(home.Categories) != 1 || home.Categories[0].Name != "剧集" {
		t.Fatalf("categories whitelist = %+v", home.Categories)
	}
	site.Categories = nil

	page, err := c.Category(ctx, site, "1", 2, map[string]string{"year": "2024"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Title != `{"year":"2024"}` || page.Page != 2 || page.PageCount != 3 || page.Total != 60 || !page.HasMore {
		t.Fatalf("category = %+v", page)
	}

	det, err := c.Detail(ctx, site, "vod/1")
	if err != nil {
		t.Fatal(err)
	}
	if det.Vod.Content != "简介&说明" || len(det.Routes) != 2 || det.Routes[0].Flag != "夸克原画" ||
		det.Routes[0].Episodes[1] != (Episode{Name: "第2集", URL: "q2", Index: 1}) || det.Routes[1].Episodes[0].Name != "第1集" {
		t.Fatalf("detail = %+v", det)
	}

	for pg, want := range map[int]string{1: "流浪 pg=false", 2: "流浪 pg=true"} {
		res, err := c.Search(ctx, site, "流浪", pg)
		if err != nil || res.Items[0].Title != want {
			t.Fatalf("search pg %d = %+v, %v", pg, res, err)
		}
	}

	pr, err := c.Play(ctx, site, "夸克原画", "single")
	if err != nil {
		t.Fatal(err)
	}
	if pr.URL != "https://cdn/v.mkv?sig=1" || pr.Headers["Cookie"] != "c=1" || pr.Headers["Referer"] != "https://r/" ||
		len(pr.Subs) != 1 || pr.Subs[0].Lang != "zh" || pr.DanmakuURL != "https://d/1.xml" || pr.Message != "ok" || pr.Parse {
		t.Fatalf("play = %+v", pr)
	}
	pr, err = c.Play(ctx, site, "115直连", "multi")
	if err != nil {
		t.Fatal(err)
	}
	if pr.URL != "https://cdn/a.m3u8" || !reflect.DeepEqual(pr.Streams, []PlayStream{{"原画", "https://cdn/a.m3u8"}, {"高清", "https://cdn/b.m3u8"}}) {
		t.Fatalf("multi play = %+v", pr)
	}
	if _, err := c.Play(ctx, site, "x", "msg"); !errors.Is(err, ErrNoPlayableURL) || !strings.Contains(err.Error(), "Cookie 失效") {
		t.Fatalf("msg play err = %v", err)
	}

	// extend is forwarded on every call, as a POST form once it is long.
	site.Ext = strings.Repeat("e", 1200)
	if _, err := c.Search(ctx, site, "a", 1); err != nil || lastExt.Load() != site.Ext {
		t.Fatalf("long extend not forwarded: %v", err)
	}
}

func TestCMSJSONAndXML(t *testing.T) {
	t.Parallel()
	var picCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("ids") == "1,2":
			picCalls.Add(1)
			fmt.Fprint(w, `{"list":[{"vod_id":1,"vod_name":"甲","vod_pic":"https://p/1.jpg"},{"vod_id":2,"vod_name":"乙","vod_pic":"https://p/2.jpg"}]}`)
		case q.Get("ids") == "9":
			fmt.Fprint(w, `{"list":[{"vod_id":9,"vod_name":"电影","vod_play_from":"","vod_play_url":"https://v/9.m3u8"}]}`)
		case q.Get("ac") == "detail" && q.Get("wd") != "":
			fmt.Fprint(w, `{"list":[]}`)
		case q.Get("wd") != "", q.Get("ac") == "":
			fmt.Fprint(w, `{"class":[{"type_id":1,"type_name":"电影"}],"pagecount":"1","list":[{"vod_id":1,"vod_name":"甲","vod_remarks":"HD"},{"vod_id":2,"vod_name":"乙"}]}`)
		case q.Get("t") == "1":
			fmt.Fprintf(w, `{"page":1,"pagecount":1,"list":[{"vod_id":3,"vod_name":"area=%s"}]}`, q.Get("area"))
		}
	})
	mux.HandleFunc("/xml", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("ac") != "videolist" && q.Get("ac") != "" {
			http.Error(w, "bad ac", 400)
			return
		}
		fmt.Fprint(w, "<?xml version=\"1.0\" encoding=\"utf-8\"?><rss version=\"5.1\"><list page=\"1\" pagecount=\"2\" pagesize=\"20\" recordcount=\"30\">"+
			"<video><id>7</id><name><![CDATA[西游\x01记]]></name><type>剧集</type><pic>https://p/7.jpg</pic><note><![CDATA[全25集]]></note>"+
			"<des><![CDATA[<p>经典&nbsp;剧集</p>]]></des><dl><dd flag=\"m3u8\"><![CDATA[第01集$https://v/1.m3u8#第02集$https://v/2.m3u8]]></dd>"+
			"<dd flag=\"web\"><![CDATA[第01集$https://w/1]]></dd></dl></video></list>"+
			"<class><ty id=\"1\">电影</ty><ty id=\"2\">剧集</ty></class></rss>")
	})
	mux.HandleFunc("/jx", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":200,"url":"https://real/%s.m3u8","header":{"Referer":"https://jx/"}}`, strings.TrimPrefix(r.URL.Query().Get("url"), "https://w/"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()
	js := Site{Key: "j", Name: "J", Type: SiteCMSJSON, API: srv.URL + "/json", Searchable: 1}

	home, err := c.Home(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	if picCalls.Load() != 1 || home.Items[0].CoverURL != "https://p/1.jpg" || home.Items[0].Remarks != "HD" || home.Categories[0].ID != "1" {
		t.Fatalf("fetchPic hydration: calls %d home %+v", picCalls.Load(), home)
	}
	page, err := c.Category(ctx, js, "1", 1, map[string]string{"area": "大陆"})
	if err != nil || page.Items[0].Title != "area=大陆" || page.HasMore {
		t.Fatalf("cms category = %+v %v", page, err)
	}
	res, err := c.Search(ctx, js, "甲", 1)
	if err != nil || len(res.Items) != 2 || res.Items[1].CoverURL != "https://p/2.jpg" {
		t.Fatalf("cms search fallback = %+v %v", res, err)
	}
	det, err := c.Detail(ctx, js, "9")
	if err != nil || det.Routes[0].Flag != "默认线路" || det.Routes[0].Episodes[0].URL != "https://v/9.m3u8" || det.Routes[0].Episodes[0].Name != "第1集" {
		t.Fatalf("cms detail = %+v %v", det, err)
	}
	pr, err := c.Play(ctx, js, "默认线路", "https://v/9.m3u8")
	if err != nil || pr.Parse || pr.URL != "https://v/9.m3u8" {
		t.Fatalf("direct play = %+v %v", pr, err)
	}

	xs := Site{Key: "x", Name: "X", Type: SiteCMSXML, API: srv.URL + "/xml", PlayURL: "json:" + srv.URL + "/jx?url="}
	home, err = c.Home(ctx, xs)
	if err != nil {
		t.Fatal(err)
	}
	if len(home.Categories) != 2 || home.Items[0].Title != "西游记" || home.Items[0].Remarks != "全25集" {
		t.Fatalf("xml home = %+v", home)
	}
	page, err = c.Category(ctx, xs, "2", 1, nil)
	if err != nil || page.PageCount != 2 || page.Total != 30 || !page.HasMore {
		t.Fatalf("xml category = %+v %v", page, err)
	}
	det, err = c.Detail(ctx, xs, "7")
	if err != nil || det.Vod.Content != "经典 剧集" || len(det.Routes) != 2 || det.Routes[0].Flag != "m3u8" || det.Routes[0].Episodes[1].Name != "第02集" {
		t.Fatalf("xml detail = %+v %v", det, err)
	}
	pr, err = c.Play(ctx, xs, "web", "https://w/1")
	if err != nil || pr.Parse || pr.URL != "https://real/1.m3u8" || pr.Headers["Referer"] != "https://jx/" {
		t.Fatalf("json: playUrl parse = %+v %v", pr, err)
	}
}

func TestSearchSitesMixed(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow timeout test in short mode")
	}
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprint(w, `{"list":[{"vod_id":"1","vod_name":"命中"}]}`)
		case "/slow":
			time.Sleep(1500 * time.Millisecond)
			fmt.Fprint(w, `{"list":[]}`)
		default:
			http.Error(w, "boom", 500)
		}
	}))
	defer srv.Close()
	sites := []Site{
		{Key: "bad", Name: "坏", Type: SiteT4, API: srv.URL + "/bad", Searchable: 1},
		{Key: "off", Name: "不可搜", Type: SiteT4, API: srv.URL + "/ok", Searchable: 0},
		{Key: "slow", Name: "慢", Type: SiteT4, API: srv.URL + "/slow", Searchable: 1, Timeout: 1},
		{Key: "ok", Name: "好", Type: SiteT4, API: srv.URL + "/ok", Searchable: 1},
	}
	var calls atomic.Int32
	hits := newTestClient().SearchSites(context.Background(), sites, "x", func(SearchHit) { calls.Add(1) })
	if len(hits) != 3 || calls.Load() != 3 {
		t.Fatalf("hits = %+v calls = %d", hits, calls.Load())
	}
	if hits[0].SiteKey != "bad" || hits[0].Err == "" || hits[1].SiteKey != "slow" || hits[1].Err == "" ||
		hits[2].SiteKey != "ok" || hits[2].Err != "" || hits[2].Items[0].Title != "命中" || hits[2].Items[0].SiteName != "好" {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestLoadLive(t *testing.T) {
	t.Parallel()
	m3u := "#EXTM3U x-tvg-url=\"https://epg\"\n" +
		"#EXTINF:-1 tvg-name=\"CCTV1\" tvg-logo=\"https://l/1.png\" group-title=\"央视\",CCTV-1 综合\n" +
		"#EXTVLCOPT:http-user-agent=AptvPlayer\n#EXTVLCOPT:http-referrer=https://ref/\nhttp://a/1.m3u8\n" +
		"#EXTINF:-1 group-title=\"央视\",CCTV-1 综合\nhttp://b/1.m3u8\n" +
		"#EXTINF:-1 group-title=\"央视\",CCTV-1 综合\nhttp://a/1.m3u8\n" +
		"#EXTINF:-1,无分组台\nhttp://c/1.m3u8\n"
	txt := "央视,#genre#\r\nCCTV1,http://t/1#http://t/2$备用\r\nCCTV1,http://t/3\r\n卫视,#genre#\r\n湖南卫视,http://t/hn\r\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.m3u" {
			fmt.Fprint(w, m3u)
		} else {
			fmt.Fprint(w, txt)
		}
	}))
	defer srv.Close()
	c := newTestClient()
	ctx := context.Background()

	groups, err := c.LoadLive(ctx, LiveSource{URL: srv.URL + "/a.m3u"})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Name != "央视" || groups[1].Name != "未分组" {
		t.Fatalf("m3u groups = %+v", groups)
	}
	ch := groups[0].Channels[0]
	if len(groups[0].Channels) != 1 || ch.Name != "CCTV-1 综合" || ch.Logo != "https://l/1.png" ||
		!reflect.DeepEqual(ch.URLs, []string{"http://a/1.m3u8", "http://b/1.m3u8"}) ||
		ch.Headers["User-Agent"] != "AptvPlayer" || ch.Headers["Referer"] != "https://ref/" {
		t.Fatalf("m3u channel = %+v", ch)
	}

	groups, err = c.LoadLive(ctx, LiveSource{URL: srv.URL + "/b.txt", Headers: map[string]string{"User-Agent": "tv"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || !reflect.DeepEqual(groups[0].Channels[0].URLs, []string{"http://t/1", "http://t/2", "http://t/3"}) ||
		groups[1].Channels[0].Name != "湖南卫视" || groups[1].Channels[0].Headers["User-Agent"] != "tv" {
		t.Fatalf("txt groups = %+v", groups)
	}

	p := filepath.Join(t.TempDir(), "local.txt")
	if err := os.WriteFile(p, []byte(txt), 0o644); err != nil {
		t.Fatal(err)
	}
	if groups, err = c.LoadLive(ctx, LiveSource{URL: p}); err != nil || len(groups) != 2 {
		t.Fatalf("local txt = %+v %v", groups, err)
	}
	groups, err = c.LoadLive(ctx, LiveSource{Channels: []LiveChannel{{Name: "A", Group: "G", URLs: []string{"u1"}}, {Name: "A", Group: "G", URLs: []string{"u2", "u1"}}}})
	if err != nil || !reflect.DeepEqual(groups[0].Channels[0].URLs, []string{"u1", "u2"}) {
		t.Fatalf("inline = %+v %v", groups, err)
	}
}

// A published list (issue #30) starts with "&#EXTM3U"; it must still parse as
// M3U, both as a live source URL and as pasted subscription text.
func TestLoadLiveStrayM3UHeader(t *testing.T) {
	t.Parallel()
	m3u := "&#EXTM3U  url-tvg=\"https://epg/a.xml.gz,https://epg/b.xml.gz\"\r\n" +
		"#EXTINF:-1 group-title=\"PRIVADO\" tvg-id=\"456832\" tvg-logo=\"https://l/1.png\",Canal 1\r\nhttp://live/1.m3u8\r\n"
	want := LiveChannel{Name: "Canal 1", Group: "PRIVADO", Logo: "https://l/1.png", URLs: []string{"http://live/1.m3u8"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, m3u) }))
	defer srv.Close()
	c := newTestClient()

	groups, err := c.LoadLive(context.Background(), LiveSource{URL: srv.URL + "/adult.m3u"})
	if err != nil || len(groups) != 1 || len(groups[0].Channels) != 1 {
		t.Fatalf("live url = %+v %v", groups, err)
	}
	if ch := groups[0].Channels[0]; ch.Name != want.Name || ch.Group != want.Group || ch.Logo != want.Logo || !reflect.DeepEqual(ch.URLs, want.URLs) {
		t.Fatalf("live url channel = %+v", ch)
	}

	cfg, err := c.ParseTextConfig(context.Background(), m3u)
	if err != nil || len(cfg.Lives) != 1 || len(cfg.Lives[0].Channels) != 1 || cfg.Lives[0].Channels[0].Name != want.Name {
		t.Fatalf("pasted = %+v %v", cfg, err)
	}
}

func TestSubtitles(t *testing.T) {
	t.Parallel()
	srt := "\ufeff1\r\n00:00:01,000 --> 00:00:03,500\r\n<i>Hello</i> <font color=\"red\">world</font>\r\n\r\n2\r\n00:00:03,000 --> 00:00:05,000\r\n第二行\r\n"
	cues := ParseSubtitle([]byte(srt), "a.srt")
	if len(cues) != 2 || cues[0].Text != "Hello world" || cues[0].End != 3500*time.Millisecond {
		t.Fatalf("srt = %+v", cues)
	}
	index := IndexSubtitles(cues)
	if got := index.Active(3200 * time.Millisecond); got != "Hello world\n第二行" {
		t.Fatalf("active overlap = %q", got)
	}
	if got := index.Active(6 * time.Second); got != "" {
		t.Fatalf("active after end = %q", got)
	}

	vtt := "WEBVTT\n\nNOTE comment\n\n00:10.500 --> 00:12.000 align:start\n<c.yellow>Tom &amp; Jerry</c>\n\n01:00:00.000 --> 01:00:01.000\nlate\n"
	cues = ParseSubtitle([]byte(vtt), "https://s/x.vtt?sig=1")
	if len(cues) != 2 || cues[0].Start != 10500*time.Millisecond || cues[0].Text != "Tom & Jerry" || cues[1].Start != time.Hour {
		t.Fatalf("vtt = %+v", cues)
	}

	ass := "[Script Info]\nTitle: x\n\n[V4+ Styles]\nFormat: Name, Fontname\n\n[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:05.20,0:00:07.00,Default,,0,0,0,,{\\an8}上方, 有逗号\\N第二行\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\pos(1,2)}更早\n" +
		"Comment: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,忽略\n"
	cues = ParseSubtitle([]byte(ass), "x.ass")
	if len(cues) != 2 || cues[0].Text != "更早" || cues[1].Start != 5200*time.Millisecond || cues[1].Text != "上方, 有逗号\n第二行" {
		t.Fatalf("ass = %+v", cues)
	}
}

func TestStorePersistence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := NewStore(dir)
	sub, st, err := s.AddSubscription("", "https://box.example/tv.json")
	if err != nil || sub.Name != "box.example" || st.ActiveSubID != sub.ID {
		t.Fatalf("add = %+v %+v %v", sub, st, err)
	}
	sub2, _, _ := s.AddSubscription("本地", "/tmp/a.json")
	if again, st, _ := s.AddSubscription("改名", "https://box.example/tv.json"); again.ID != sub.ID || len(st.Subscriptions) != 2 {
		t.Fatalf("duplicate add = %+v %+v", again, st)
	}
	for i := 0; i < 205; i++ {
		if err := s.SaveHistory(HistoryEntry{SiteKey: "k", VodID: fmt.Sprint(i), Title: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.SaveHistory(HistoryEntry{SiteKey: "k", VodID: "100", Title: "重看", EpisodeIdx: 3, Position: 90 * time.Second})
	if added, _ := s.ToggleFavorite(FavoriteEntry{SiteKey: "k", VodID: "1", Title: "收藏"}); !added {
		t.Fatal("first toggle should add")
	}
	_, _ = s.ToggleFavorite(FavoriteEntry{SiteKey: "k", VodID: "2"})
	if added, _ := s.ToggleFavorite(FavoriteEntry{SiteKey: "k", VodID: "2"}); added {
		t.Fatal("second toggle should remove")
	}

	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	r := NewStore(dir)
	st = r.LoadState()
	if len(st.Subscriptions) != 2 || st.Subscriptions[0].Name != "改名" || st.ActiveSubID != sub.ID {
		t.Fatalf("reloaded state = %+v", st)
	}
	h := r.History()
	if len(h) != 200 || h[0].Title != "重看" || h[1].VodID != "204" {
		t.Fatalf("reloaded history len %d first %+v", len(h), h[0])
	}
	if e, ok := r.LookupHistory("k", "100"); !ok || e.Position != 90*time.Second || e.EpisodeIdx != 3 {
		t.Fatalf("lookup = %+v %v", e, ok)
	}
	if !r.IsFavorite("k", "1") || r.IsFavorite("k", "2") || len(r.Favorites()) != 1 {
		t.Fatalf("favorites = %+v", r.Favorites())
	}
	st, _ = r.RemoveSubscription(sub.ID)
	if st.ActiveSubID != sub2.ID {
		t.Fatalf("active after remove = %q", st.ActiveSubID)
	}
	_ = r.RemoveHistory("k", "100")
	_ = r.ClearHistory()
	if len(NewStore(dir).History()) != 0 || NewStore(dir).LoadState().ActiveSubID != sub2.ID {
		t.Fatal("removals not persisted")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}

	mem := NewStore("")
	if _, _, err := mem.AddSubscription("", "https://m/"); err != nil || len(mem.LoadState().Subscriptions) != 1 || mem.Flush() != nil {
		t.Fatal("in-memory store failed")
	}
}

func TestExternalPlayers(t *testing.T) {
	t.Parallel()
	hdr := map[string]string{"User-Agent": "UA", "Referer": "https://r/", "Cookie": "c=1"}
	cases := []struct {
		p    ExternalPlayer
		bin  string
		args []string
	}{
		{ExternalPlayer{ID: "iina", Path: "/Applications/IINA.app"}, "open", []string{"-a", "/Applications/IINA.app", "https://v/1.mkv"}},
		{ExternalPlayer{ID: "mpv", Path: "/opt/homebrew/bin/mpv"}, "/opt/homebrew/bin/mpv",
			[]string{"--force-media-title=片名", "--user-agent=UA", "--referrer=https://r/", "--http-header-fields-append=Cookie: c=1", "--", "https://v/1.mkv"}},
		{ExternalPlayer{ID: "vlc", Path: `C:\VLC\vlc.exe`}, `C:\VLC\vlc.exe`,
			[]string{"--meta-title=片名", "--http-user-agent=UA", "--http-referrer=https://r/", "--", "https://v/1.mkv"}},
		{ExternalPlayer{ID: "potplayer", Path: `C:\PotPlayer\PotPlayerMini64.exe`}, `C:\PotPlayer\PotPlayerMini64.exe`,
			[]string{"https://v/1.mkv", "/user_agent=UA", "/referer=https://r/"}},
		{ExternalPlayer{ID: "custom", Path: "/usr/local/bin/myplayer"}, "/usr/local/bin/myplayer", []string{"https://v/1.mkv"}},
	}
	for _, tc := range cases {
		bin, args, err := BuildExternalPlayerArgs(tc.p, "https://v/1.mkv", "片名", hdr)
		if err != nil || bin != tc.bin || !reflect.DeepEqual(args, tc.args) {
			t.Errorf("%s: %s %q %v", tc.p.ID, bin, args, err)
		}
	}
	if _, _, err := BuildExternalPlayerArgs(ExternalPlayer{}, "https://v", "", nil); !errors.Is(err, ErrNoExternalPlayer) {
		t.Errorf("empty player err = %v", err)
	}

	hints := []struct {
		url, format, goos string
		want              bool
	}{
		{"https://v/a.mkv?x=1", "", "darwin", false},
		{"https://v/a", "video/x-matroska", "darwin", false},
		{"https://v/a.flv", "", "darwin", false},
		{"https://v/a.rmvb", "", "darwin", true},
		{"https://v/a.avi", "", "darwin", true},
		{"https://v/a.m3u8", "", "darwin", false},
		{"https://v/a.mkv", "", "windows", false},
		{"https://v/a.flv", "", "windows", false},
		{"https://v/a.rmvb", "", "windows", true},
		{"https://v/a.mp4", "", "windows", false},
	}
	for _, h := range hints {
		if got := SuggestExternalPlayerHint(h.url, h.format, h.goos); (got != "") != h.want {
			t.Errorf("hint(%s,%s,%s) = %q", h.url, h.format, h.goos, got)
		}
	}
}

func TestStripJSONComments(t *testing.T) {
	t.Parallel()
	in := `{"a":"http://x/*y*/", // c
"b":"q\"//", /* z */ "c":1}`
	var m map[string]any
	if err := json.Unmarshal([]byte(stripJSONComments(in)), &m); err != nil || m["a"] != "http://x/*y*/" || m["b"] != `q"//` {
		t.Fatalf("strip = %v %v", m, err)
	}
}

func TestProxyBypassLocalAndLAN(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	c := New(Config{ProxyURL: "http://127.0.0.1:1"})

	directURLs := []string{
		"http://127.0.0.1:4567/t4/tok",
		"http://[::1]:4567/t4/tok",
		"http://localhost:4567/t4/tok",
		"http://192.168.1.2:4567/t4/tok",
		"http://10.0.0.8:4567/t4/tok",
		"http://172.16.4.2:4567/t4/tok",
		"http://100.88.1.9:4567/t4/tok", // Tailscale / CGNAT
		"http://nas.local:4567/t4/tok",
		"http://nas:4567/t4/tok",
		"http://[::ffff:192.168.1.2]:4567/t4/tok",
	}
	for _, raw := range directURLs {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		got, err := c.proxyFor(req)
		if err != nil || got != nil {
			t.Errorf("proxyFor(%s) = (%v, %v), want (nil, nil)", raw, got, err)
		}
	}

	extReq, _ := http.NewRequest(http.MethodGet, "https://iptv-org.github.io/iptv/countries/cn.m3u", nil)
	if got, err := c.proxyFor(extReq); err != nil || got == nil || got.Host != "127.0.0.1:1" {
		t.Fatalf("proxyFor(external) = (%v, %v), want http://127.0.0.1:1", got, err)
	}

	if err := c.SetProxy("http://127.0.0.1:2"); err != nil {
		t.Fatalf("SetProxy: %v", err)
	}
	if got, err := c.proxyFor(extReq); err != nil || got == nil || got.Host != "127.0.0.1:2" {
		t.Fatalf("after SetProxy, proxyFor(external) = (%v, %v), want 127.0.0.1:2", got, err)
	}

	// Real local HTTP server must succeed even when ProxyURL points to a dead proxy.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"sites":[{"key":"a","name":"A","type":4,"api":"http://127.0.0.1:4567/t4/v/A"}]}`))
	}))
	defer srv.Close()
	cfg, err := c.LoadConfig(context.Background(), srv.URL, "")
	if err != nil || len(cfg.Sites) != 1 {
		t.Fatalf("local LoadConfig with dead proxy failed: cfg=%+v err=%v", cfg, err)
	}
}

func TestLocalPathWindowsFileURI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"file://C:/a/b.json", filepath.FromSlash("C:/a/b.json")},
		{"file:///C:/a/b.json", filepath.FromSlash("C:/a/b.json")},
		{"file://c:/a/b.json", filepath.FromSlash("c:/a/b.json")},
		{"file:///tmp/a/b.json", filepath.FromSlash("/tmp/a/b.json")},
	}
	for _, tc := range cases {
		if got := localPath(tc.in); got != tc.want {
			t.Errorf("localPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRemoteConfigRejectsLocalAndUNCReads(t *testing.T) {
	dir := t.TempDir()
	secretCfg := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(secretCfg, []byte(`{"sites":[{"key":"secret","name":"Secret","type":1,"api":"https://secret.example/api"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	secretLive := filepath.Join(dir, "secret_live.txt")
	if err := os.WriteFile(secretLive, []byte("央视,#genre#\nCCTV1,http://t/1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretSub := filepath.Join(dir, "secret.srt")
	if err := os.WriteFile(secretSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nsecret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fileURI := func(p string) string {
		s := filepath.ToSlash(p)
		if !strings.HasPrefix(s, "/") {
			s = "/" + s
		}
		return "file://" + s
	}
	secretCfgURI := fileURI(secretCfg)
	secretLiveURI := fileURI(secretLive)
	secretSubURI := fileURI(secretSub)

	mux := http.NewServeMux()
	mux.HandleFunc("/depot-file-uri.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"urls": []map[string]string{{"name": "evil", "url": secretCfgURI}},
		})
	})
	mux.HandleFunc("/depot-local-path.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"urls": []map[string]string{{"name": "evil", "url": secretCfg}},
		})
	})
	mux.HandleFunc("/depot-unc.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"urls": []map[string]string{{"name": "unc", "url": `\\attacker\share\x`}},
		})
	})
	mux.HandleFunc("/depot-mixed.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"urls": []map[string]string{
				{"name": "good", "url": "./good.json"},
				{"name": "evil", "url": secretCfgURI},
			},
		})
	})
	mux.HandleFunc("/good.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sites":[{"key":"ok","name":"OK","type":1,"api":"https://ok.example/api"}]}`)
	})
	mux.HandleFunc("/live.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "央视频道,%s#https://cdn.example/cctv1.m3u8#\\\\attacker\\share\\bad.ts\n", secretLiveURI)
	})
	mux.HandleFunc("/lives-evil.json", func(w http.ResponseWriter, r *http.Request) {
		legacyFileExt := base64.RawStdEncoding.EncodeToString([]byte(secretLiveURI))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sites": []map[string]any{{"key": "ok", "name": "OK", "type": 1, "api": "https://ok.example/api"}},
			"lives": []map[string]any{
				{"name": "file-uri", "url": secretLiveURI},
				{"name": "local-path", "url": secretLive},
				{"name": "unc", "url": `\\attacker\share\live.txt`},
				{"group": "redirect", "channels": []map[string]any{
					{"name": "legacy-file", "urls": []string{"proxy://do=live&type=txt&ext=" + legacyFileExt}},
					{"name": "inline-mixed", "urls": []string{secretLiveURI, `\\attacker\share\x.ts`, "rtmp://live.example/app/ch1"}},
				}},
				{"name": "remote-ok", "url": "./live.txt"},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient()
	ctx := context.Background()

	t.Run("remote multi-repo depots reject local and UNC targets", func(t *testing.T) {
		for _, path := range []string{"/depot-file-uri.json", "/depot-local-path.json", "/depot-unc.json"} {
			if cfg, err := c.LoadConfig(ctx, srv.URL+path, ""); err == nil {
				t.Fatalf("LoadConfig(%s) succeeded unexpectedly: %+v", path, cfg)
			}
		}
		cfg, err := c.LoadConfig(ctx, srv.URL+"/depot-mixed.json", "")
		if err != nil {
			t.Fatalf("mixed depot failed: %v", err)
		}
		if len(cfg.Depots) != 1 || cfg.Depots[0].Name != "good" {
			t.Fatalf("evil depot was not filtered out: %+v", cfg.Depots)
		}
		// Saved stale depotURL that was filtered out falls back to the first valid depot.
		cfg, err = c.LoadConfig(ctx, srv.URL+"/depot-mixed.json", secretCfgURI)
		if err != nil {
			t.Fatalf("stale depotURL fallback failed: %v", err)
		}
		if cfg.ActiveDepot != srv.URL+"/good.json" {
			t.Fatalf("ActiveDepot = %q, want %q", cfg.ActiveDepot, srv.URL+"/good.json")
		}
	})

	t.Run("remote config ignores non-HTTP lives and filters channel URLs", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, srv.URL+"/lives-evil.json", "")
		if err != nil {
			t.Fatalf("LoadConfig(/lives-evil.json): %v", err)
		}
		if len(cfg.Lives) != 2 || cfg.Lives[0].Name != "remote-ok" || cfg.Lives[0].URL != srv.URL+"/live.txt" {
			t.Fatalf("lives = %+v, want remote-ok + inline", cfg.Lives)
		}
		inlineGroups, err := c.LoadLive(ctx, cfg.Lives[1])
		if err != nil || len(inlineGroups) != 1 || len(inlineGroups[0].Channels) != 1 {
			t.Fatalf("inline LoadLive = %+v, %v", inlineGroups, err)
		}
		if got := inlineGroups[0].Channels[0].URLs; len(got) != 1 || got[0] != "rtmp://live.example/app/ch1" {
			t.Fatalf("inline channel URLs = %v, want only rtmp://live.example/app/ch1", got)
		}
		remoteGroups, err := c.LoadLive(ctx, cfg.Lives[0])
		if err != nil || len(remoteGroups) != 1 || len(remoteGroups[0].Channels) != 1 {
			t.Fatalf("remote LoadLive = %+v, %v", remoteGroups, err)
		}
		if got := remoteGroups[0].Channels[0].URLs; len(got) != 1 || got[0] != "https://cdn.example/cctv1.m3u8" {
			t.Fatalf("remote channel URLs = %v, want only https://cdn.example/cctv1.m3u8", got)
		}
	})

	t.Run("FetchSubtitle rejects local and UNC paths", func(t *testing.T) {
		for _, bad := range []string{secretSubURI, secretSub, `\\attacker\share\sub.srt`, `//attacker/share/sub.srt`} {
			if cues, err := c.FetchSubtitle(ctx, SubtitleTrack{URL: bad}, nil); err == nil {
				t.Fatalf("FetchSubtitle(%q) succeeded unexpectedly: %+v", bad, cues)
			}
		}
	})

	t.Run("LoadLive rejects UNC paths", func(t *testing.T) {
		for _, bad := range []string{`\\attacker\share\live.txt`, `//attacker/share/live.txt`, `file://attacker/share/live.txt`, `file:////attacker/share/live.txt`} {
			if groups, err := c.LoadLive(ctx, LiveSource{Name: "unc", URL: bad}); err == nil {
				t.Fatalf("LoadLive(%q) succeeded unexpectedly: %+v", bad, groups)
			}
		}
	})

	t.Run("top-level local LoadConfig still succeeds and rejects UNC", func(t *testing.T) {
		cfg, err := c.LoadConfig(ctx, secretCfg, "")
		if err != nil {
			t.Fatalf("LoadConfig(local path): %v", err)
		}
		if len(cfg.Sites) != 1 || cfg.Sites[0].Key != "secret" {
			t.Fatalf("local cfg sites = %+v", cfg.Sites)
		}
		if cfg, err := c.LoadConfig(ctx, `\\attacker\share\box.json`, ""); err == nil {
			t.Fatalf("LoadConfig(UNC) succeeded unexpectedly: %+v", cfg)
		}
	})
}
