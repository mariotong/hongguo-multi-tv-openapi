package core

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// proxyMedia exposes the internal/media loopback proxy under the OpenAPI
// origin (/v1/media/s/... and /api/v1/media/s/...) so remote TV and OpenAPI
// clients can stream all 7 platforms (HLS/DASH/MP4/FLV/live) over HTTPS with
// Bearer Key authentication and Range support.
func (c *Core) proxyMedia(w http.ResponseWriter, r *http.Request) {
	if c.env.mediaLoopback == "" {
		writeError(w, &Error{Status: http.StatusServiceUnavailable, Code: "upstream", Message: "媒体代理未就绪", Action: ActionRetry})
		return
	}
	targetPath := r.PathValue("path")
	if !strings.HasPrefix(targetPath, "s/") {
		writeError(w, errNotFound("无效媒体路径"))
		return
	}
	c.touchSessionByMediaPath(targetPath)
	upstream, err := url.Parse("http://" + c.env.mediaLoopback)
	if err != nil {
		writeError(w, &Error{Status: http.StatusBadGateway, Code: "upstream", Message: "媒体代理地址异常", Action: ActionRetry})
		return
	}

	reqBase := c.requestPublicBase(r)
	queryToken := r.URL.Query().Get("token")
	loopbackPrefix := "http://" + c.env.mediaLoopback + "/s/"
	publicPrefix := reqBase + "/v1/media/s/"

	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(out *http.Request) {
			out.URL.Scheme = upstream.Scheme
			out.URL.Host = upstream.Host
			out.URL.Path = "/" + targetPath
			// Forward original query minus API auth token so internal/media sees exact signed params.
			q := r.URL.Query()
			q.Del("token")
			out.URL.RawQuery = q.Encode()
			out.Host = upstream.Host
			out.Header.Del("Authorization")
		},
		ModifyResponse: func(resp *http.Response) error {
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			isPlaylist := strings.Contains(ct, "mpegurl") || strings.HasSuffix(strings.ToLower(targetPath), ".m3u8")
			if !isPlaylist || resp.StatusCode != http.StatusOK {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			if err != nil {
				return err
			}
			rewritten := rewritePlaylistURLs(string(body), loopbackPrefix, publicPrefix, queryToken)
			buf := []byte(rewritten)
			resp.Body = io.NopCloser(bytes.NewReader(buf))
			resp.ContentLength = int64(len(buf))
			resp.Header.Set("Content-Length", strconv.Itoa(len(buf)))
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, e error) {
			writeError(rw, &Error{Status: http.StatusBadGateway, Code: "upstream", Message: "媒体流代理失败：" + e.Error(), Action: ActionRetry})
		},
	}
	rp.ServeHTTP(w, r)
}

func rewritePlaylistURLs(body, loopbackPrefix, publicPrefix, queryToken string) string {
	if !strings.Contains(body, loopbackPrefix) {
		return body
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if !strings.Contains(line, loopbackPrefix) {
			continue
		}
		replaced := strings.ReplaceAll(line, loopbackPrefix, publicPrefix)
		if queryToken != "" {
			replaced = appendTokenToMediaURLs(replaced, publicPrefix, queryToken)
		}
		lines[i] = replaced
	}
	return strings.Join(lines, "\n")
}

func appendTokenToMediaURLs(line, prefix, token string) string {
	enc := url.QueryEscape(token)
	var b strings.Builder
	rest := line
	for {
		idx := strings.Index(rest, prefix)
		if idx < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:idx])
		rest = rest[idx:]
		end := strings.IndexAny(rest, "\"' \t\r\n")
		var u string
		if end < 0 {
			u = rest
			rest = ""
		} else {
			u = rest[:end]
			rest = rest[end:]
		}
		if strings.Contains(u, "?") {
			b.WriteString(u + "&token=" + enc)
		} else {
			b.WriteString(u + "?token=" + enc)
		}
	}
	return b.String()
}

func (c *Core) requestPublicBase(r *http.Request) string {
	if c.env.externalBase != "" {
		return strings.TrimRight(c.env.externalBase, "/")
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return c.env.publicBase()
	}
	return scheme + "://" + host
}
