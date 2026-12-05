package tvbox

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func resetEveryfilmCache(t *testing.T) {
	t.Helper()
	clear := func() {
		everyfilmCache.Lock()
		everyfilmCache.m = map[string]everyfilmEntry{}
		everyfilmCache.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

func setBase(t *testing.T, p *string, v string) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestSearchOnlineSubtitlesWyzieRanksChineseFirst(t *testing.T) {
	resetEveryfilmCache(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/search" || q.Get("id") != "1396" || q.Get("key") != "k1" || q.Get("season") != "1" || q.Get("episode") != "2" {
			t.Errorf("unexpected wyzie request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]wyzieSub{
			{URL: "https://s/fr.srt", Display: "French", Language: "fr", Format: "srt"},
			{URL: "https://s/en.srt", Display: "English", Language: "en", Format: "srt"},
			{URL: "https://s/zt.srt", Display: "Chinese (traditional)", Language: "zt", Format: "srt"},
			{URL: "https://s/zh.srt", Display: "Chinese", Language: "zh", Format: "srt"},
			{URL: "https://s/zhcn.ass", Display: "Chinese (simplified)", Language: "zh-CN", Format: "ASS"},
			{URL: "https://s/en.srt", Display: "English", Language: "en", Format: "srt"},
			{URL: "", Display: "broken", Language: "zh"},
		})
	}))
	defer srv.Close()
	setBase(t, &wyzieBase, srv.URL)

	got, err := New(Config{}).SearchOnlineSubtitles(context.Background(), OnlineSubQuery{
		TMDBID: "1396", IsTV: true, Season: 1, Episode: 2, WyzieKey: "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, s := range got {
		urls = append(urls, s.URL)
	}
	want := "https://s/zhcn.ass https://s/zh.srt https://s/zt.srt https://s/en.srt https://s/fr.srt"
	if strings.Join(urls, " ") != want {
		t.Fatalf("order = %v, want %s", urls, want)
	}
	if got[0].Format != "ass" || got[0].Lang != "zh-CN" || !strings.Contains(got[0].Name, "Wyzie") {
		t.Fatalf("first track = %+v", got[0])
	}
}

// A Chinese title with no IDs is resolved through every.film; Wyzie refusing
// the key falls through to subf2m under the original title.
func TestSearchOnlineSubtitlesFallsBackToSubf2m(t *testing.T) {
	resetEveryfilmCache(t)
	every := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/search":
			w.Write([]byte(`{"results":{"media":[{"id":"u1","type":"movie","original_title":"Fight Club","display_title":"Fight Club","original_release_date":"1999-10-15"}]}}`))
		case "/api/v1/media/u1":
			w.Write([]byte(`{"id":"u1","type":"movie","original_title":"Fight Club","original_release_date":"1999-10-15",
				"titles":[{"title":"搏击会","country_code":"CN"}],
				"mappings":[{"source_platform":"tmdb","external_id":"550"},{"source_platform":"imdb","external_id":"tt0137523"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer every.Close()
	wyzie := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") != "550" {
			t.Errorf("wyzie id = %q, want the every.film TMDB id", r.URL.Query().Get("id"))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer wyzie.Close()
	subf2m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles/searchbytitle":
			if r.URL.Query().Get("query") != "Fight Club" {
				t.Errorf("subf2m query = %q", r.URL.Query().Get("query"))
			}
			w.Write([]byte(`<div class="title"> <a href="/subtitles/fight-club-2023">Fight Club  (2023) </a> </div>
<div class="title"> <a href="/subtitles/fight-club">Fight Club  (1999) </a> </div>
<div class="title"> <a href="/subtitles/fight-club-members-only">Fight Club: Members Only  (2006) </a> </div>`))
		case "/subtitles/fight-club/chinese-bg-code":
			w.Write([]byte(`<ul><li class='item '><div class='col-info'><ul class='scrolllist'>
  <li>Fight Club - AMZN.WEB-DL</li></ul></div>
<a class='download icon-download' href='/subtitles/fight-club/chinese-bg-code/2033837'></a></li></ul>`))
		case "/subtitles/fight-club/english":
			var b strings.Builder
			for _, id := range []string{"1", "2", "3", "4"} {
				b.WriteString(`<li class='item '><ul class='scrolllist'><li>Fight.Club.1999.1080p.` + id + `</li></ul><a class='download icon-download' href='/subtitles/fight-club/english/` + id + `'></a></li>`)
			}
			w.Write([]byte(b.String()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer subf2m.Close()
	setBase(t, &everyfilmBase, every.URL)
	setBase(t, &wyzieBase, wyzie.URL)
	setBase(t, &subf2mBase, subf2m.URL)

	got, err := New(Config{}).SearchOnlineSubtitles(context.Background(), OnlineSubQuery{Title: "搏击俱乐部", Year: "1999", WyzieKey: "bad"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1+subf2mPerLang {
		t.Fatalf("got %d tracks: %+v", len(got), got)
	}
	if got[0].URL != subf2m.URL+"/subtitles/fight-club/chinese-bg-code/2033837/download" || got[0].Lang != "zh-CN" ||
		got[0].Name != "简体中文 · Fight Club - AMZN.WEB-DL · subf2m" {
		t.Fatalf("first track = %+v", got[0])
	}
	if got[1].Lang != "en" || !strings.HasSuffix(got[1].URL, "/english/1/download") {
		t.Fatalf("second track = %+v", got[1])
	}
}

func TestPickSubf2mSlugMatchesSeason(t *testing.T) {
	t.Parallel()
	page := `<a href="/subtitles/breaking-bad-fifth-season">Breaking Bad - Fifth Season   (2012) </a>
<a href="/subtitles/breaking-bad-the-movie-2017">Breaking Bad The Movie (2017)  (2017) </a>
<a href="/subtitles/breaking-bad-Third-season">Breaking Bad - Third Season  (2010) </a>`
	if got := pickSubf2mSlug(page, "Breaking Bad", OnlineSubQuery{IsTV: true, Season: 3}); got != "breaking-bad-Third-season" {
		t.Fatalf("season 3 slug = %q", got)
	}
	if got := pickSubf2mSlug(page, "Breaking Bad", OnlineSubQuery{IsTV: true, Season: 2}); got != "" {
		t.Fatalf("season 2 slug = %q, want none", got)
	}
}

// subf2m serves subtitles as ZIP archives holding several languages; the
// simplified Chinese entry is picked and GB18030 text decoded.
func TestFetchSubtitleUnzipsSimplifiedChinese(t *testing.T) {
	t.Parallel()
	gb, err := simplifiedchinese.GB18030.NewEncoder().String("1\r\n00:00:01,000 --> 00:00:02,500\r\n总是有人问我\r\n\r\n2\r\n00:00:03,000 --> 00:00:04,000\r\n<i>泰勒</i>\r\n")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{
		{"subf2m.co.txt", "visit"},
		{"Fight.Club.(Chinese_-_Traditional).srt", "1\n00:00:01,000 --> 00:00:02,000\n總是有人問我\n"},
		{"Fight.Club.English.srt", "1\n00:00:01,000 --> 00:00:02,000\nPeople ask me\n"},
		{"Fight.Club.(Chinese_-_Simplified).srt", gb},
	} {
		w, _ := zw.Create(f.name)
		w.Write([]byte(f.body))
	}
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(buf.Bytes())
	}))
	defer srv.Close()

	cues, err := New(Config{}).FetchSubtitle(context.Background(), SubtitleTrack{URL: srv.URL + "/subtitles/fight-club/chinese-bg-code/1/download"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 || cues[0].Text != "总是有人问我" || cues[1].Text != "泰勒" || cues[1].End.Milliseconds() != 4000 {
		t.Fatalf("cues = %+v", cues)
	}
}
