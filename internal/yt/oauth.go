package yt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	defaultTVClientID      = "861556708454-d6dlm3lh05idd8npek18k6be8ba3oc68.apps.googleusercontent.com"
	defaultTVClientSecret  = "SboVhoG9s0rNafixCSGGKXAT"
	defaultTVClientVersion = "7.20261125.00.00"
	tvCobaltUA             = "Mozilla/5.0 (Cobalt/24.lts.1.1030645-gold) Cobalt/24"
	tvOAuthScope           = "http://gdata.youtube.com https://www.googleapis.com/auth/youtube-paid-content"
)

var (
	reTVOAuthPair = regexp.MustCompile(`clientId:"(861556708454-[^"]+\.apps\.googleusercontent\.com)",u:"([^"]+)"`)
	reTVClientVer = regexp.MustCompile(`"INNERTUBE_CLIENT_VERSION":"(7\.[^"]+)"`)
)

type oauthToken struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken"`
	ExpiresAt    time.Time `json:"expiresAt"`
	ClientID     string    `json:"clientId"`
	ClientSecret string    `json:"clientSecret"`
	DeviceID     string    `json:"deviceId"`
}

func hasOAuthSession(t *oauthToken) bool {
	return t != nil && (t.RefreshToken != "" || t.AccessToken != "")
}

func (c *Client) oauthSession() (*oauthToken, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session.OAuth, c.sessionGen
}

func (c *Client) hasOAuth() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return hasOAuthSession(c.session.OAuth)
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// resolveTVOAuthClient fetches current YouTube TV OAuth client metadata from
// /tv HTML (cached per Client), falling back to verified defaults if unreachable.
func (c *Client) resolveTVOAuthClient(ctx context.Context) (clientID, clientSecret, tvVer string) {
	c.mu.RLock()
	cid, csec, ver := c.tvClientID, c.tvClientSecret, c.tvClientVersion
	c.mu.RUnlock()
	if cid != "" && csec != "" && ver != "" {
		return cid, csec, ver
	}
	cid, csec, ver = defaultTVClientID, defaultTVClientSecret, defaultTVClientVersion
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/tv", nil)
	if err == nil {
		req.Header.Set("User-Agent", tvCobaltUA)
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
		if resp, rerr := c.http.Do(req); rerr == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				htmlStr := string(raw)
				// Pick the TV device-flow client (d6dlm3lh...) when multiple clientIds exist.
				for _, m := range reTVOAuthPair.FindAllStringSubmatch(htmlStr, -1) {
					if len(m) == 3 && !strings.Contains(m[1], "912i5jlic") {
						cid, csec = m[1], m[2]
						break
					}
				}
				if mv := reTVClientVer.FindStringSubmatch(htmlStr); len(mv) == 2 {
					ver = mv[1]
				}
			}
		}
	}
	c.mu.Lock()
	c.tvClientID = cid
	c.tvClientSecret = csec
	c.tvClientVersion = ver
	c.mu.Unlock()
	return cid, csec, ver
}

// StartDeviceLogin initiates YouTube's official Google OAuth2 Device Code flow
// (RFC 8628). The returned ActivateURL pre-fills user_code on youtube.com/activate
// so the user only needs one click in their system browser or phone scan.
func (c *Client) StartDeviceLogin(ctx context.Context) (DeviceAuthCode, error) {
	cid, csec, _ := c.resolveTVOAuthClient(ctx)
	devID := randomUUIDv4()

	payload := map[string]any{
		"client_id":    cid,
		"scope":        tvOAuthScope,
		"device_id":    devID,
		"device_model": "ytlr::",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return DeviceAuthCode{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/o/oauth2/device/code", bytes.NewReader(raw))
	if err != nil {
		return DeviceAuthCode{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvCobaltUA)

	resp, err := c.http.Do(req)
	if err != nil {
		return DeviceAuthCode{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return DeviceAuthCode{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DeviceAuthCode{}, fmt.Errorf("yt: 获取授权码失败 (HTTP %d)", resp.StatusCode)
	}
	var res struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		VerificationURL string `json:"verification_url"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return DeviceAuthCode{}, fmt.Errorf("yt: 解析授权码失败：%w", err)
	}
	if res.Error != "" {
		return DeviceAuthCode{}, fmt.Errorf("yt: 授权码请求失败：%s", res.Error)
	}
	if res.DeviceCode == "" || res.UserCode == "" {
		return DeviceAuthCode{}, errors.New("yt: 返回授权码为空")
	}
	if res.Interval <= 0 {
		res.Interval = 5
	}
	if res.ExpiresIn <= 0 {
		res.ExpiresIn = 1800
	}
	if res.VerificationURL == "" {
		res.VerificationURL = "https://www.google.com/device"
	}

	c.mu.Lock()
	c.pendingDeviceID = devID
	c.tvClientID = cid
	c.tvClientSecret = csec
	c.mu.Unlock()

	activateURL := c.baseURL + "/activate?user_code=" + url.QueryEscape(res.UserCode)
	return DeviceAuthCode{
		DeviceCode:      res.DeviceCode,
		UserCode:        res.UserCode,
		VerificationURL: res.VerificationURL,
		ActivateURL:     activateURL,
		ExpiresIn:       res.ExpiresIn,
		Interval:        res.Interval,
	}, nil
}

// PollDeviceLogin checks whether the user has approved the device code in their
// browser or phone. On approval it persists the OAuth refresh token and loads
// the signed-in YouTube account profile.
func (c *Client) PollDeviceLogin(ctx context.Context, deviceCode string) (DeviceAuthPollResult, error) {
	if strings.TrimSpace(deviceCode) == "" {
		return DeviceAuthPollResult{}, errors.New("yt: empty device_code")
	}
	c.mu.RLock()
	gen := c.sessionGen
	cid, csec, devID := c.tvClientID, c.tvClientSecret, c.pendingDeviceID
	c.mu.RUnlock()
	if cid == "" || csec == "" {
		cid, csec = defaultTVClientID, defaultTVClientSecret
	}
	if devID == "" {
		devID = randomUUIDv4()
	}

	payload := map[string]any{
		"client_id":     cid,
		"client_secret": csec,
		"code":          deviceCode,
		"grant_type":    "http://oauth.net/grant_type/device/1.0",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return DeviceAuthPollResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/o/oauth2/token", bytes.NewReader(raw))
	if err != nil {
		return DeviceAuthPollResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvCobaltUA)

	resp, err := c.http.Do(req)
	if err != nil {
		return DeviceAuthPollResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return DeviceAuthPollResult{}, err
	}
	var res struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return DeviceAuthPollResult{}, fmt.Errorf("yt: 解析授权状态失败：%w", err)
	}

	switch res.Error {
	case "authorization_pending":
		return DeviceAuthPollResult{Status: DeviceAuthWaiting, Message: "等待在浏览器或手机上点击「允许」…"}, nil
	case "slow_down":
		return DeviceAuthPollResult{Status: DeviceAuthSlowDown, Message: "等待授权确认…"}, nil
	case "expired_token":
		return DeviceAuthPollResult{Status: DeviceAuthExpired, Message: "授权码已过期，请点击刷新"}, nil
	case "access_denied":
		return DeviceAuthPollResult{Status: DeviceAuthDenied, Message: "已取消授权，可重新发起登录"}, nil
	}
	if res.Error != "" {
		return DeviceAuthPollResult{}, fmt.Errorf("yt: 授权失败：%s", res.Error)
	}
	if res.AccessToken == "" {
		return DeviceAuthPollResult{Status: DeviceAuthWaiting, Message: "等待确认授权…"}, nil
	}
	expSec := res.ExpiresIn
	if expSec <= 0 {
		expSec = 3600
	}
	tok := &oauthToken{
		AccessToken:  res.AccessToken,
		RefreshToken: res.RefreshToken,
		ExpiresAt:    c.now().Add(time.Duration(expSec) * time.Second),
		ClientID:     cid,
		ClientSecret: csec,
		DeviceID:     devID,
	}
	c.mu.Lock()
	if c.sessionGen != gen {
		c.mu.Unlock()
		return DeviceAuthPollResult{}, ErrNeedLogin
	}
	c.replaceSessionLocked(persistedSession{OAuth: tok, Account: Account{Name: "YouTube 用户"}})
	gen = c.sessionGen
	c.mu.Unlock()
	_ = c.saveSession()

	acc, err := c.accountForSession(ctx, gen)
	if err != nil {
		return DeviceAuthPollResult{}, err
	}
	return DeviceAuthPollResult{
		Status:  DeviceAuthSuccess,
		Message: "登录成功",
		Account: acc,
	}, nil
}

func (c *Client) ensureAccessToken(ctx context.Context, forceRefresh bool) (string, error) {
	tok, gen := c.oauthSession()
	return c.accessTokenForSession(ctx, forceRefresh, tok, gen)
}

func (c *Client) accessTokenForSession(ctx context.Context, forceRefresh bool, tok *oauthToken, gen uint64) (string, error) {
	if tok == nil {
		return "", ErrNeedLogin
	}
	if !forceRefresh && tok.AccessToken != "" && (tok.ExpiresAt.IsZero() || c.now().Add(5*time.Minute).Before(tok.ExpiresAt)) {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		if tok.AccessToken != "" && !forceRefresh {
			return tok.AccessToken, nil
		}
		return "", ErrNeedLogin
	}

	c.oauthMu.Lock()
	defer c.oauthMu.Unlock()

	tok, currentGen := c.oauthSession()
	if currentGen != gen || tok == nil || tok.RefreshToken == "" {
		return "", ErrNeedLogin
	}
	if !forceRefresh && tok.AccessToken != "" && c.now().Add(5*time.Minute).Before(tok.ExpiresAt) {
		return tok.AccessToken, nil
	}

	cid, csec := tok.ClientID, tok.ClientSecret
	if cid == "" || csec == "" {
		cid, csec = defaultTVClientID, defaultTVClientSecret
	}
	payload := map[string]any{
		"client_id":     cid,
		"client_secret": csec,
		"refresh_token": tok.RefreshToken,
		"grant_type":    "refresh_token",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/o/oauth2/token", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvCobaltUA)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", err
	}
	var res struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("yt: 刷新登录态失败：%w", err)
	}
	revoked := res.Error == "invalid_grant" || res.Error == "unauthorized_client"
	if !revoked && res.AccessToken == "" {
		return "", fmt.Errorf("yt: 刷新登录态失败 (%s HTTP %d)", res.Error, resp.StatusCode)
	}
	c.mu.Lock()
	if c.sessionGen != gen || c.session.OAuth != tok {
		c.mu.Unlock()
		return "", ErrNeedLogin
	}
	if revoked {
		c.replaceSessionLocked(persistedSession{})
	} else {
		if res.ExpiresIn <= 0 {
			res.ExpiresIn = 3600
		}
		updated := *tok
		updated.AccessToken = res.AccessToken
		updated.ExpiresAt = c.now().Add(time.Duration(res.ExpiresIn) * time.Second)
		c.session.OAuth = &updated
	}
	c.mu.Unlock()
	_ = c.saveSession()
	if revoked {
		return "", ErrNeedLogin
	}
	return res.AccessToken, nil
}

func (c *Client) tvContext() map[string]any {
	c.mu.RLock()
	ver := c.tvClientVersion
	vis := c.visitorData
	c.mu.RUnlock()
	if ver == "" {
		ver = defaultTVClientVersion
	}
	cl := map[string]any{
		"clientName":    "TVHTML5",
		"clientVersion": ver,
		"hl":            "zh-CN",
		"gl":            "US",
	}
	if vis != "" {
		cl["visitorData"] = vis
	}
	return map[string]any{"client": cl}
}

func (c *Client) postTVInnerTube(ctx context.Context, path string, body map[string]any) (map[string]any, error) {
	return c.postTVWithToken(ctx, path, body, c.ensureAccessToken)
}

func (c *Client) postTVWithToken(ctx context.Context, path string, body map[string]any, accessToken func(context.Context, bool) (string, error)) (map[string]any, error) {
	doOnce := func(forceRefresh bool) (int, []byte, error) {
		token, err := accessToken(ctx, forceRefresh)
		if err != nil {
			return 0, nil, err
		}
		payload := map[string]any{}
		for k, v := range body {
			payload[k] = v
		}
		payload["context"] = c.tvContext()
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		u := c.baseURL + "/youtubei/v1/" + strings.TrimPrefix(path, "/") + "?prettyPrint=false"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", tvCobaltUA)
		req.Header.Set("Origin", defaultBaseURL)
		req.Header.Set("Referer", defaultBaseURL+"/tv")
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := c.http.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
		return resp.StatusCode, data, err
	}

	status, data, err := doOnce(false)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		status, data, err = doOnce(true)
		if err != nil {
			return nil, err
		}
	}
	if status < 200 || status >= 300 {
		if status == http.StatusUnauthorized {
			return nil, ErrNeedLogin
		}
		return nil, fmt.Errorf("yt: %s HTTP %d", path, status)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("yt: decode %s: %w", path, err)
	}
	if vis := asString(getPath(out, "responseContext", "visitorData")); vis != "" {
		c.mu.Lock()
		if c.visitorData == "" {
			c.visitorData = vis
		}
		c.mu.Unlock()
	}
	return out, nil
}

// postAuthInnerTube sends an account's InnerTube operation as the web app
// signed in with the web sign-in's cookies, else through TVHTML5 with the
// OAuth login. The web sign-in comes first: its home is the account's own,
// where the TV client's is what the account watched on TVs.
func (c *Client) postAuthInnerTube(ctx context.Context, path string, body map[string]any) (map[string]any, error) {
	if cookie := c.webCookie(); cookie != "" {
		return c.postInnerTubeAs(ctx, path, body, cookie)
	}
	if c.hasOAuth() {
		return c.postTVInnerTube(ctx, path, body)
	}
	return c.postInnerTube(ctx, path, body)
}
