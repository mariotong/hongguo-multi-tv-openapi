package netproxy

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeRT struct{ got []string }

func (f *fakeRT) RoundTrip(req *http.Request) (*http.Response, error) {
	f.got = append(f.got, req.URL.String())
	if req.URL.Host == releaseHost {
		return nil, errors.New("connection reset by peer")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
}

func TestReleaseMirrorRetriesOnGitHub(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://dl.imclawd.tech/mydouyin/update-windows-amd64.json", "https://github.com/margbug01/MyDouyin/releases/latest/download/update-windows-amd64.json"},
		{"https://dl.imclawd.tech/mydouyin/mydouyin-0.2.76-to-0.2.77-windows-amd64.delta", "https://github.com/margbug01/MyDouyin/releases/latest/download/mydouyin-0.2.76-to-0.2.77-windows-amd64.delta"},
		{"https://dl.imclawd.tech/mydouyin/tvbox-engine.json", "https://github.com/margbug01/xiugou-tv/releases/latest/download/tvbox-engine.json"},
		{"https://dl.imclawd.tech/mydouyin/hg-playback.json", ""},
	} {
		f := &fakeRT{}
		req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
		resp, err := WithReleaseMirror(f).RoundTrip(req)
		if tc.want == "" {
			if err == nil || len(f.got) != 1 {
				t.Errorf("%s: want the original error and no retry, got err=%v requests=%v", tc.url, err, f.got)
			}
			continue
		}
		if err != nil || resp.StatusCode != 200 || len(f.got) != 2 || f.got[1] != tc.want {
			t.Errorf("%s: err=%v requests=%v, want retry on %s", tc.url, err, f.got, tc.want)
		}
	}
}
