package yt

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type translateTestTransport struct {
	upstream *httptest.Server
}

func (t translateTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.URL.Scheme = "http"
	local.URL.Host = strings.TrimPrefix(t.upstream.URL, "http://")
	local.Header.Set("X-Mock-Provider", req.URL.Host)
	return t.upstream.Client().Transport.RoundTrip(local)
}

func TestTranslateSubtitlesCachesAndRejectsAmbiguousReplies(t *testing.T) {
	var google, memory atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Mock-Provider") != "api.mymemory.translated.net" {
			google.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		memory.Add(1)
		switch r.URL.Query().Get("q") {
		case "hello":
			fmt.Fprint(w, `{"responseData":{"translatedText":"你好"}}`)
		case "first\nsecond":
			fmt.Fprint(w, `{"responseData":{"translatedText":"combined"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := New(Config{HTTPClient: &http.Client{Transport: translateTestTransport{server}}})
	warm, err := c.TranslateSubtitles(t.Context(), []SubtitleCue{{Text: "hello"}}, "")
	if err != nil || warm[0].Translated != "你好" {
		t.Fatalf("unexpected initial translation: %v, %v", warm, err)
	}
	out, err := c.TranslateSubtitles(t.Context(), []SubtitleCue{{Text: "hello"}, {Text: "你好"}}, "")
	if err != nil || out[0].Translated != "你好" || out[1].Translated != "你好" || memory.Load() != 1 {
		t.Fatalf("cache/pass-through result %v, err %v, MyMemory hits %d", out, err, memory.Load())
	}
	out, err = c.TranslateSubtitles(t.Context(), []SubtitleCue{{Text: "first"}, {Text: "second"}}, "")
	if err == nil || out[0].Translated != "" || out[1].Translated != "" || google.Load() != 2 {
		t.Fatalf("mismatched reply was assigned or Google was retried: %v, err %v, Google hits %d", out, err, google.Load())
	}
}

func BenchmarkTranslateSubtitles(b *testing.B) {
	for _, limited := range []bool{false, true} {
		b.Run(fmt.Sprintf("Google429=%t", limited), func(b *testing.B) {
			var httpCount, googleCount, connCount, requestBytes atomic.Int64
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpCount.Add(1)
				requestBytes.Add(max(0, r.ContentLength) + int64(len(r.URL.RawQuery)))
				time.Sleep(time.Millisecond)
				if r.Header.Get("X-Mock-Provider") == "api.mymemory.translated.net" {
					q := r.URL.Query().Get("q")
					if len(q) > 500 {
						http.Error(w, "query too long", http.StatusBadRequest)
						return
					}
					lines := strings.Split(q, "\n")
					for i := range lines {
						lines[i] = "translated " + lines[i]
					}
					json.NewEncoder(w).Encode(map[string]any{"responseData": map[string]string{"translatedText": strings.Join(lines, "\n")}})
					return
				}
				googleCount.Add(1)
				if limited {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				if err := r.ParseForm(); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				texts := r.PostForm["q"]
				for i := range texts {
					texts[i] = "translated " + texts[i]
				}
				json.NewEncoder(w).Encode(texts)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connCount.Add(1)
				}
			}
			server.Start()
			defer server.Close()
			cues := make([]SubtitleCue, 600)
			for i := range cues {
				cues[i].Text = fmt.Sprintf("Some dialogue line %03d", i%480)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				c := New(Config{HTTPClient: &http.Client{Transport: translateTestTransport{server}}})
				out, err := c.TranslateSubtitles(b.Context(), cues, "zh-CN")
				if err != nil || len(out) != len(cues) {
					b.Fatalf("translation count=%d, err=%v", len(out), err)
				}
				for i := range cues {
					if out[i].Translated != "translated "+cues[i].Text || out[i].Text != cues[i].Text {
						b.Fatalf("cue %d came back as %+v", i, out[i])
					}
				}
			}
			b.StopTimer()
			n := float64(b.N)
			b.ReportMetric(float64(httpCount.Load())/n, "HTTP/op")
			b.ReportMetric(float64(googleCount.Load())/n, "Google/op")
			b.ReportMetric(float64(connCount.Load())/n, "TCP/op")
			b.ReportMetric(float64(requestBytes.Load())/n, "request-B/op")
		})
	}
}
