package bili

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultPassportURL = "https://passport.bilibili.com"
	defaultWebURL      = "https://www.bilibili.com"

	// Official Bilibili Web Cookie Refresh RSA-OAEP public key (1024-bit).
	biliCookieRefreshPubKeyPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDLgd2OAkcGVtoE3ThUREbio0Eg
Uc/prcajMKXvkCKFCWhJYJcLkcM2DKKcSeFpD/j6Boy538YXnR6VhcuUJOhH2x71
nzPjfdTcqMz7djHum0qSZA0AyCBDABUqCrfNgCiJ00Ra7GmRj+YCK1NJEuewlb40
JNrRuoEUXpabUzGB8QIDAQAB
-----END PUBLIC KEY-----`
)

var (
	correspondKeyOnce sync.Once
	correspondPubKey  *rsa.PublicKey
	correspondKeyErr  error
	correspondCSRFRe  = regexp.MustCompile(`<div\s+id="1-name">([^<]+)</div>`)
)

func loadCorrespondPubKey() (*rsa.PublicKey, error) {
	correspondKeyOnce.Do(func() {
		block, _ := pem.Decode([]byte(biliCookieRefreshPubKeyPEM))
		if block == nil {
			correspondKeyErr = errors.New("bili: invalid cookie refresh RSA PEM")
			return
		}
		pub, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			correspondKeyErr = err
			return
		}
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			correspondKeyErr = errors.New("bili: cookie refresh key is not RSA")
			return
		}
		correspondPubKey = rsaPub
	})
	return correspondPubKey, correspondKeyErr
}

// CorrespondPath encrypts "refresh_<unixMilli>" with Bilibili's RSA-OAEP
// (SHA-256) public key and returns the lowercase hex string for
// /correspond/1/<path>.
func CorrespondPath(ts time.Time) (string, error) {
	pub, err := loadCorrespondPubKey()
	if err != nil {
		return "", err
	}
	plain := fmt.Sprintf("refresh_%d", ts.UnixMilli())
	ct, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(plain), nil)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(ct), nil
}

func (c *Client) sessionFile() string {
	if strings.TrimSpace(c.cfg.ProfileDir) == "" {
		return ""
	}
	return filepath.Join(c.cfg.ProfileDir, "bilibili-session.json")
}

func (c *Client) loadSavedSession() {
	path := c.sessionFile()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var s Session
	if json.Unmarshal(data, &s) == nil && s.SESSDATA != "" && s.BiliJCT != "" {
		c.session = s
	}
}

func (c *Client) saveSessionLocked() {
	path := c.sessionFile()
	if path == "" {
		return
	}
	if c.session.SESSDATA == "" {
		_ = os.Remove(path)
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	raw, err := json.MarshalIndent(c.session, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (c *Client) clearSession() {
	c.mu.Lock()
	c.session = Session{}
	c.wbiKey = ""
	c.wbiAt = time.Time{}
	c.saveSessionLocked()
	c.mu.Unlock()
}

// LoggedIn reports whether a Bilibili user session cookie is currently stored.
func (c *Client) LoggedIn() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session.SESSDATA != "" && c.session.BiliJCT != ""
}

// CurrentAccount returns the last known signed-in account profile.
func (c *Client) CurrentAccount() Account {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session.Account
}

func (c *Client) csrfToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session.BiliJCT
}

// SetSession installs a session directly (useful for tests or session restore).
func (c *Client) SetSession(s Session) {
	c.mu.Lock()
	c.session = s
	c.wbiKey = ""
	c.wbiAt = time.Time{}
	c.saveSessionLocked()
	c.mu.Unlock()
}

// QRGenerate requests a new Web login QR code from passport.bilibili.com.
func (c *Client) QRGenerate(ctx context.Context) (QRCode, error) {
	cookie := c.cookieHeader(ctx)
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			URL       string `json:"url"`
			QRCodeKey string `json:"qrcode_key"`
		} `json:"data"`
	}
	if err := c.doRawJSON(ctx, c.passportURL+"/x/passport-login/web/qrcode/generate", nil, defaultReferer, cookie, &resp); err != nil {
		return QRCode{}, err
	}
	if resp.Code != 0 {
		return QRCode{}, &apiError{Code: resp.Code, Message: resp.Message}
	}
	if resp.Data.URL == "" || resp.Data.QRCodeKey == "" {
		return QRCode{}, errors.New("bili: 登录二维码数据为空")
	}
	return QRCode{URL: resp.Data.URL, Key: resp.Data.QRCodeKey}, nil
}

// QRPoll checks the scan/confirmation state of a generated QR code. On login
// success it persists the returned cookies + refresh_token and loads Account.
func (c *Client) QRPoll(ctx context.Context, key string) (QRPollResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return QRPollResult{}, errors.New("bili: empty qrcode_key")
	}
	cookie := c.cookieHeader(ctx)
	u := c.passportURL + "/x/passport-login/web/qrcode/poll?qrcode_key=" + url.QueryEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return QRPollResult{}, err
	}
	req.Header.Set("User-Agent", DefaultUA)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", defaultReferer)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return QRPollResult{}, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
	resp.Body.Close()
	if rerr != nil {
		return QRPollResult{}, rerr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QRPollResult{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			URL          string `json:"url"`
			RefreshToken string `json:"refresh_token"`
			Timestamp    int64  `json:"timestamp"`
			Code         int    `json:"code"`
			Message      string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return QRPollResult{}, fmt.Errorf("解析扫码状态失败：%w", err)
	}
	if payload.Code != 0 {
		return QRPollResult{}, &apiError{Code: payload.Code, Message: payload.Message}
	}

	switch payload.Data.Code {
	case 86101:
		return QRPollResult{Status: QRWaiting, Message: "请使用哔哩哔哩 App 扫码登录"}, nil
	case 86090:
		return QRPollResult{Status: QRScanned, Message: "已扫码，请在手机上点击确认"}, nil
	case 86038:
		return QRPollResult{Status: QRExpired, Message: "二维码已过期，请点击刷新"}, nil
	case 0:
		sess := extractSessionCookies(resp.Cookies(), payload.Data.URL)
		sess.RefreshToken = strings.TrimSpace(payload.Data.RefreshToken)
		if sess.SESSDATA == "" || sess.BiliJCT == "" {
			return QRPollResult{}, errors.New("bili: 登录成功但未返回有效凭证")
		}
		c.mu.Lock()
		c.session = sess
		c.wbiKey = ""
		c.wbiAt = time.Time{}
		c.saveSessionLocked()
		c.mu.Unlock()

		acc, _, _ := c.NavAccount(ctx)
		return QRPollResult{Status: QRSuccess, Message: "登录成功", Account: acc}, nil
	default:
		msg := strings.TrimSpace(payload.Data.Message)
		if msg == "" {
			msg = fmt.Sprintf("扫码状态码 %d", payload.Data.Code)
		}
		return QRPollResult{Status: QRWaiting, Message: msg}, nil
	}
}

func extractSessionCookies(cookies []*http.Cookie, callbackURL string) Session {
	var s Session
	apply := func(name, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		switch name {
		case "SESSDATA":
			if s.SESSDATA == "" {
				s.SESSDATA = val
			}
		case "bili_jct":
			if s.BiliJCT == "" {
				s.BiliJCT = val
			}
		case "DedeUserID":
			if s.DedeUserID == "" {
				s.DedeUserID = val
			}
		case "DedeUserID__ckMd5":
			if s.DedeUserIDMd5 == "" {
				s.DedeUserIDMd5 = val
			}
		}
	}
	for _, ck := range cookies {
		apply(ck.Name, ck.Value)
	}
	if u, err := url.Parse(strings.TrimSpace(callbackURL)); err == nil {
		q := u.Query()
		for _, k := range []string{"SESSDATA", "bili_jct", "DedeUserID", "DedeUserID__ckMd5"} {
			apply(k, q.Get(k))
		}
	}
	return s
}

// NavAccount fetches /x/web-interface/nav to verify the stored login state,
// populate the signed-in Account profile, and refresh cached WBI keys.
func (c *Client) NavAccount(ctx context.Context) (Account, bool, error) {
	cookie := c.cookieHeader(ctx)
	var resp struct {
		Code int `json:"code"`
		Data struct {
			IsLogin   bool      `json:"isLogin"`
			MID       flexInt64 `json:"mid"`
			Uname     string    `json:"uname"`
			Face      string    `json:"face"`
			Money     float64   `json:"money"`
			VIPType   flexInt64 `json:"vipType"`
			VIPStatus flexInt64 `json:"vipStatus"`
			VIP       struct {
				Type   flexInt64 `json:"type"`
				Status flexInt64 `json:"status"`
				Label  struct {
					Text string `json:"text"`
				} `json:"label"`
			} `json:"vip"`
			LevelInfo struct {
				CurrentLevel flexInt64 `json:"current_level"`
			} `json:"level_info"`
			VIPLabel struct {
				Text string `json:"text"`
			} `json:"vip_label"`
			WbiImg struct {
				ImgURL string `json:"img_url"`
				SubURL string `json:"sub_url"`
			} `json:"wbi_img"`
		} `json:"data"`
	}
	if err := c.doRawJSON(ctx, c.baseURL+"/x/web-interface/nav", nil, defaultReferer, cookie, &resp); err != nil {
		return Account{}, false, err
	}

	if imgKey, subKey := extractWBIKey(resp.Data.WbiImg.ImgURL), extractWBIKey(resp.Data.WbiImg.SubURL); imgKey != "" && subKey != "" {
		if mixin := wbiMixinKey(imgKey, subKey); len(mixin) == 32 {
			c.mu.Lock()
			c.wbiKey = mixin
			c.wbiAt = c.now()
			c.mu.Unlock()
		}
	}

	if resp.Code != 0 || !resp.Data.IsLogin || resp.Data.MID <= 0 {
		if c.LoggedIn() {
			c.clearSession()
		}
		return Account{}, false, nil
	}

	vipType := 0
	if resp.Data.VIPStatus == 1 || resp.Data.VIP.Status == 1 {
		vipType = int(resp.Data.VIPType)
		if vipType == 0 {
			vipType = int(resp.Data.VIP.Type)
		}
		if vipType == 0 {
			vipType = 1
		}
	}
	vipLabel := strings.TrimSpace(resp.Data.VIPLabel.Text)
	if vipLabel == "" {
		vipLabel = strings.TrimSpace(resp.Data.VIP.Label.Text)
	}
	acc := Account{
		MID:      int64(resp.Data.MID),
		Name:     strings.TrimSpace(resp.Data.Uname),
		Avatar:   NormalizeImageURL(resp.Data.Face),
		Level:    int(resp.Data.LevelInfo.CurrentLevel),
		VIPType:  vipType,
		VIPLabel: vipLabel,
		Coins:    resp.Data.Money,
	}
	c.mu.Lock()
	c.session.Account = acc
	c.saveSessionLocked()
	c.mu.Unlock()
	return acc, true, nil
}

// CheckAndRefreshCookie checks /x/passport-login/web/cookie/info and performs
// the 4-step RSA-OAEP cookie refresh flow when Bilibili requests rotation.
func (c *Client) CheckAndRefreshCookie(ctx context.Context) (bool, error) {
	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess.SESSDATA == "" || sess.BiliJCT == "" || sess.RefreshToken == "" {
		return false, nil
	}

	cookie := c.cookieHeader(ctx)
	var infoResp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Refresh   bool  `json:"refresh"`
			Timestamp int64 `json:"timestamp"`
		} `json:"data"`
	}
	if err := c.doRawJSON(ctx, c.passportURL+"/x/passport-login/web/cookie/info", map[string]string{
		"csrf": sess.BiliJCT,
	}, defaultReferer, cookie, &infoResp); err != nil {
		return false, err
	}
	if infoResp.Code != 0 {
		return false, &apiError{Code: infoResp.Code, Message: infoResp.Message}
	}
	if !infoResp.Data.Refresh {
		return false, nil
	}

	ts := c.now()
	if infoResp.Data.Timestamp > 0 {
		ts = time.UnixMilli(infoResp.Data.Timestamp)
	}
	correspond, err := CorrespondPath(ts)
	if err != nil {
		return false, err
	}

	// Step 2: Fetch refresh_csrf from https://www.bilibili.com/correspond/1/<hex>
	cReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webURL+"/correspond/1/"+correspond, nil)
	if err != nil {
		return false, err
	}
	cReq.Header.Set("User-Agent", DefaultUA)
	cReq.Header.Set("Referer", defaultReferer)
	cReq.Header.Set("Cookie", cookie)
	cResp, err := c.http.Do(cReq)
	if err != nil {
		return false, err
	}
	htmlBody, rerr := io.ReadAll(io.LimitReader(cResp.Body, maxJSONBodyBytes))
	cResp.Body.Close()
	if rerr != nil {
		return false, rerr
	}
	if cResp.StatusCode < 200 || cResp.StatusCode >= 300 {
		return false, fmt.Errorf("bili correspond HTTP %d", cResp.StatusCode)
	}
	m := correspondCSRFRe.FindSubmatch(htmlBody)
	if len(m) < 2 || strings.TrimSpace(string(m[1])) == "" {
		return false, errors.New("bili: 未获取到 refresh_csrf")
	}
	refreshCSRF := strings.TrimSpace(string(m[1]))

	// Step 3: POST /x/passport-login/web/cookie/refresh
	form := url.Values{
		"csrf":          {sess.BiliJCT},
		"refresh_csrf":  {refreshCSRF},
		"source":        {"main_web"},
		"refresh_token": {sess.RefreshToken},
	}
	rReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.passportURL+"/x/passport-login/web/cookie/refresh", strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	rReq.Header.Set("User-Agent", DefaultUA)
	rReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rReq.Header.Set("Referer", defaultReferer)
	rReq.Header.Set("Origin", defaultWebURL)
	rReq.Header.Set("Cookie", cookie)
	rResp, err := c.http.Do(rReq)
	if err != nil {
		return false, err
	}
	rBody, rerr := io.ReadAll(io.LimitReader(rResp.Body, maxJSONBodyBytes))
	rResp.Body.Close()
	if rerr != nil {
		return false, rerr
	}
	if rResp.StatusCode < 200 || rResp.StatusCode >= 300 {
		return false, fmt.Errorf("bili cookie refresh HTTP %d", rResp.StatusCode)
	}
	var refreshPayload struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rBody, &refreshPayload); err != nil {
		return false, err
	}
	if refreshPayload.Code != 0 {
		return false, &apiError{Code: refreshPayload.Code, Message: refreshPayload.Message}
	}

	nextSess := extractSessionCookies(rResp.Cookies(), "")
	if nextSess.SESSDATA == "" {
		nextSess.SESSDATA = sess.SESSDATA
	}
	if nextSess.BiliJCT == "" {
		nextSess.BiliJCT = sess.BiliJCT
	}
	if nextSess.DedeUserID == "" {
		nextSess.DedeUserID = sess.DedeUserID
	}
	if nextSess.DedeUserIDMd5 == "" {
		nextSess.DedeUserIDMd5 = sess.DedeUserIDMd5
	}
	nextSess.RefreshToken = strings.TrimSpace(refreshPayload.Data.RefreshToken)
	if nextSess.RefreshToken == "" {
		nextSess.RefreshToken = sess.RefreshToken
	}
	nextSess.Account = sess.Account

	oldRefreshToken := sess.RefreshToken
	c.mu.Lock()
	c.session = nextSess
	c.wbiKey = ""
	c.wbiAt = time.Time{}
	c.saveSessionLocked()
	c.mu.Unlock()

	// Step 4: Confirm refresh with NEW cookie + NEW csrf and OLD refresh_token.
	confirmForm := url.Values{
		"csrf":          {nextSess.BiliJCT},
		"refresh_token": {oldRefreshToken},
	}
	newCookie := c.cookieHeader(ctx)
	confReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.passportURL+"/x/passport-login/web/confirm/refresh", strings.NewReader(confirmForm.Encode()))
	if err == nil {
		confReq.Header.Set("User-Agent", DefaultUA)
		confReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		confReq.Header.Set("Referer", defaultReferer)
		confReq.Header.Set("Origin", defaultWebURL)
		confReq.Header.Set("Cookie", newCookie)
		if confResp, cerr := c.http.Do(confReq); cerr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(confResp.Body, 64<<10))
			confResp.Body.Close()
		}
	}
	return true, nil
}

// Logout signs out of Bilibili Web (best-effort) and clears local credentials.
func (c *Client) Logout(ctx context.Context) error {
	csrf := c.csrfToken()
	cookie := c.cookieHeader(ctx)
	if csrf != "" && cookie != "" {
		form := url.Values{"biliCSRF": {csrf}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.passportURL+"/login/exit/v2", strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("User-Agent", DefaultUA)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Referer", defaultReferer)
			req.Header.Set("Cookie", cookie)
			if resp, err := c.http.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
			}
		}
	}
	c.clearSession()
	return nil
}
