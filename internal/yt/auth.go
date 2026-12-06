package yt

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const sessionFilename = "youtube-session.json"

var (
	ytCurlCookieHeaderRe = regexp.MustCompile(`(?i)(?:-H|--header)\s+['"]cookie:\s*([^'"]+)['"]`)
	ytCurlCookieFlagRe   = regexp.MustCompile(`(?i)(?:-b|--cookie)\s+['"]([^'"]+)['"]`)
	ytCurlAuthUserRe     = regexp.MustCompile(`(?i)(?:-H|--header)\s+['"]x-goog-authuser:\s*(\d+)['"]`)
)

// ParseImportedWebCookies parses YouTube web cookies from a browser's "Copy as cURL",
// Cookie-Editor JSON array, Netscape cookies.txt, or raw Cookie header, returning
// the formatted "# authuser=<N>\n<k=v; ...>" text suitable for youtube-cookies.txt.
func ParseImportedWebCookies(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("请先粘贴 YouTube Cookie 或 Copy as cURL 内容")
	}
	authUser := "0"
	var pairs []string
	addPair := func(name, val string) {
		name = strings.TrimSpace(name)
		val = strings.TrimSpace(val)
		if name == "" || val == "" || strings.ContainsAny(name, " \t\r\n;=") {
			return
		}
		pairs = append(pairs, name+"="+val)
	}
	parseHeader := func(hdr string) {
		hdr = strings.TrimSpace(hdr)
		if strings.HasPrefix(strings.ToLower(hdr), "cookie:") {
			hdr = strings.TrimSpace(hdr[len("cookie:"):])
		}
		hdr = strings.Trim(hdr, `"'`)
		for _, part := range strings.Split(hdr, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok {
				addPair(k, v)
			}
		}
	}

	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{"):
		type jc struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
		}
		var list []jc
		if strings.HasPrefix(s, "[") {
			if err := json.Unmarshal([]byte(s), &list); err != nil {
				return "", fmt.Errorf("JSON Cookie 格式无效：%w", err)
			}
		} else {
			var wrap struct {
				Cookies  []jc   `json:"cookies"`
				AuthUser string `json:"authUser"`
			}
			if err := json.Unmarshal([]byte(s), &wrap); err != nil {
				return "", fmt.Errorf("JSON Cookie 格式无效：%w", err)
			}
			list = wrap.Cookies
			if wrap.AuthUser != "" {
				authUser = wrap.AuthUser
			}
		}
		for _, ck := range list {
			d := strings.ToLower(ck.Domain)
			if d != "" && !strings.Contains(d, "youtube.com") && !strings.Contains(d, "google.com") {
				continue
			}
			addPair(ck.Name, ck.Value)
		}
	case strings.HasPrefix(low, "curl ") || strings.HasPrefix(low, "curl.exe "):
		flat := strings.ReplaceAll(s, "\\\r\n", " ")
		flat = strings.ReplaceAll(flat, "\\\n", " ")
		flat = strings.ReplaceAll(flat, "^\r\n", " ")
		flat = strings.ReplaceAll(flat, "^\n", " ")
		if m := ytCurlAuthUserRe.FindStringSubmatch(flat); len(m) > 1 {
			authUser = strings.TrimSpace(m[1])
		}
		hdr := ""
		if m := ytCurlCookieFlagRe.FindStringSubmatch(flat); len(m) > 1 {
			hdr = m[1]
		} else if m := ytCurlCookieHeaderRe.FindStringSubmatch(flat); len(m) > 1 {
			hdr = m[1]
		}
		if hdr == "" {
			return "", errors.New("未在 cURL 命令中找到 cookie（请右键已登录的 youtube.com 请求选择「以 cURL 复制」）")
		}
		parseHeader(hdr)
	default:
		isNetscape := strings.Contains(s, "# Netscape HTTP Cookie File") || strings.Contains(s, "# HTTP Cookie File")
		if !isNetscape {
			for _, line := range strings.Split(s, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				isNetscape = strings.Count(line, "\t") >= 6
				break
			}
		}
		if isNetscape {
			for _, line := range strings.Split(s, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "#HttpOnly_") {
					line = strings.TrimPrefix(line, "#HttpOnly_")
				} else if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				parts := strings.Split(line, "\t")
				if len(parts) < 7 {
					continue
				}
				d := strings.ToLower(strings.TrimSpace(parts[0]))
				if d != "" && !strings.Contains(d, "youtube.com") && !strings.Contains(d, "google.com") {
					continue
				}
				addPair(parts[5], parts[6])
			}
		} else {
			for _, line := range strings.Split(s, "\n") {
				line = strings.TrimSpace(line)
				if after, ok := strings.CutPrefix(strings.ToLower(line), "# authuser="); ok {
					authUser = strings.TrimSpace(after)
					continue
				}
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				parseHeader(line)
			}
		}
	}

	if len(pairs) == 0 {
		return "", errors.New("未解析到有效的 YouTube Cookie")
	}
	seen := make(map[string]int, len(pairs))
	dedup := make([]string, 0, len(pairs))
	hasAuth := false
	for _, kv := range pairs {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "SAPISID", "__Secure-3PAPISID", "__Secure-1PAPISID", "SID", "__Secure-1PSID", "__Secure-3PSID", "LOGIN_INFO":
			hasAuth = true
		}
		if idx, ok := seen[k]; ok {
			dedup[idx] = kv
		} else {
			seen[k] = len(dedup)
			dedup = append(dedup, kv)
		}
	}
	if !hasAuth {
		return "", errors.New("未检测到 YouTube 登录凭据（缺少 SAPISID / __Secure-3PAPISID / LOGIN_INFO）")
	}
	cookieLine := strings.Join(dedup, "; ")
	if authUser != "" && authUser != "0" {
		return "# authuser=" + authUser + "\n" + cookieLine, nil
	}
	return cookieLine, nil
}

// persistedSession is what youtube-session.json keeps: the TV OAuth token
// from the device-code login and the account it belongs to.
type persistedSession struct {
	OAuth   *oauthToken `json:"oauth,omitempty"`
	Account Account     `json:"account,omitempty"`
}

func (c *Client) applyVisitorHeader(req *http.Request) {
	c.mu.RLock()
	visitor := c.visitorData
	c.mu.RUnlock()
	if visitor != "" {
		req.Header.Set("X-Goog-Visitor-Id", visitor)
	}
}

// webAuth parses c.cfg.WebCookies() into the Cookie header and X-Goog-AuthUser index.
func (c *Client) webAuth() (cookie, authUser string) {
	if c.cfg.WebCookies == nil {
		return "", "0"
	}
	raw := strings.TrimSpace(c.cfg.WebCookies())
	if raw == "" {
		return "", "0"
	}
	authUser = "0"
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if after, ok := strings.CutPrefix(strings.ToLower(line), "# authuser="); ok {
			if v := strings.TrimSpace(after); v != "" {
				authUser = v
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "; "), authUser
}

// webCookie is the Cookie header of the web sign-in, "" without one.
func (c *Client) webCookie() string {
	ck, _ := c.webAuth()
	return ck
}

func (c *Client) webAuthUser() string {
	_, au := c.webAuth()
	return au
}

// sapisidHash is the Authorization YouTube's web app sends with a signed-in
// cookie: "SAPISIDHASH <unix>_<sha1 of '<unix> <SAPISID> <origin>'>", plus
// SAPISID1PHASH / SAPISID3PHASH when __Secure-1PAPISID / __Secure-3PAPISID exist.
func sapisidHash(cookie, origin string, now time.Time) string {
	var sapisid, p1, p3 string
	for _, kv := range strings.Split(cookie, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		switch k {
		case "SAPISID":
			sapisid = v
		case "__Secure-1PAPISID":
			p1 = v
		case "__Secure-3PAPISID":
			p3 = v
		}
	}
	if sapisid == "" {
		sapisid = p3
	}
	if sapisid == "" {
		sapisid = p1
	}
	if sapisid == "" {
		return ""
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	hashOne := func(scheme, val string) string {
		sum := sha1.Sum([]byte(ts + " " + val + " " + origin))
		return scheme + " " + ts + "_" + hex.EncodeToString(sum[:])
	}
	parts := []string{hashOne("SAPISIDHASH", sapisid)}
	if p1 != "" {
		parts = append(parts, hashOne("SAPISID1PHASH", p1))
	}
	if p3 != "" {
		parts = append(parts, hashOne("SAPISID3PHASH", p3))
	}
	return strings.Join(parts, " ")
}

func (c *Client) sessionPath() string {
	if strings.TrimSpace(c.cfg.ProfileDir) == "" {
		return ""
	}
	return filepath.Join(c.cfg.ProfileDir, sessionFilename)
}

func (c *Client) replaceSessionLocked(s persistedSession) {
	c.sessionGen++
	c.session = s
}

func (c *Client) loadSavedSession() {
	path := c.sessionPath()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var s persistedSession
	if err := json.Unmarshal(b, &s); err != nil {
		return
	}
	if hasOAuthSession(s.OAuth) {
		c.mu.Lock()
		c.replaceSessionLocked(s)
		c.mu.Unlock()
	}
}

func (c *Client) saveSession() error {
	path := c.sessionPath()
	if path == "" {
		return nil
	}
	// Take the snapshot in disk-write order, including when logout removes the file.
	c.sessionSaveMu.Lock()
	defer c.sessionSaveMu.Unlock()
	c.mu.RLock()
	s := c.session
	c.mu.RUnlock()
	if !hasOAuthSession(s.OAuth) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
