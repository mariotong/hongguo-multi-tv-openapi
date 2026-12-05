package yt

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const sessionFilename = "youtube-session.json"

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

// webCookie is the Cookie header of the web sign-in, "" without one.
func (c *Client) webCookie() string {
	if c.cfg.WebCookies == nil {
		return ""
	}
	return strings.TrimSpace(c.cfg.WebCookies())
}

// sapisidHash is the Authorization YouTube's web app sends with a signed-in
// cookie: "SAPISIDHASH <unix>_<sha1 of '<unix> <SAPISID> <origin>'>", "" when
// the cookie has no SAPISID.
func sapisidHash(cookie, origin string, now time.Time) string {
	var sapisid string
	for _, kv := range strings.Split(cookie, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		if k == "SAPISID" || (k == "__Secure-3PAPISID" && sapisid == "") {
			sapisid = v
		}
	}
	if sapisid == "" {
		return ""
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	sum := sha1.Sum([]byte(ts + " " + sapisid + " " + origin))
	return "SAPISIDHASH " + ts + "_" + hex.EncodeToString(sum[:])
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
