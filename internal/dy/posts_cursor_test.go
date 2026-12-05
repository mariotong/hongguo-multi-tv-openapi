package dy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"douyin/internal/sign"
)

func TestPostsStopsWhenCursorStalls(t *testing.T) {
	calls := 0
	c := &Client{
		http: &http.Client{Transport: funcRT(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls > 5 {
				t.Fatal("posts kept asking for the same empty page")
			}
			body := `{"status_code":0,"aweme_list":[],"has_more":1,"max_cursor":0}`
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
		signer: sign.New(ua),
	}
	page, err := c.Posts("MS4wLjAB")()
	if err != nil || len(page) != 0 || calls != 1 {
		t.Fatalf("page=%v err=%v calls=%d, want an empty last page after 1 call", page, err, calls)
	}
}
