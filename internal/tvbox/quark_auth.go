package tvbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

// QuarkAuthService provides native Quark web QR login + direct cookie push
// into the running TVBox companion's local config center (port 9978).
type QuarkAuthService interface {
	QuarkQRGenerate(ctx context.Context) (token, qrURL string, err error)
	QuarkQRPoll(ctx context.Context, token string) (status, cookie string, err error)
	PushCompanionPanCookie(ctx context.Context, provider, cookie string) error
	ClearCompanionPanCookie(ctx context.Context, provider string) error
}

const (
	quarkClientID = "532"
	quarkUOPBase  = "https://uop.quark.cn/cas/ajax"
	quarkPanBase  = "https://pan.quark.cn"
	quarkDrivePC  = "https://drive-pc.quark.cn"
)

func quarkReqID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// QuarkQRGenerate requests an official pan.quark.cn web-login QR token and
// returns the token and scannable URL.
func (c *Client) QuarkQRGenerate(ctx context.Context) (string, string, error) {
	u := fmt.Sprintf("%s/getTokenForQrcodeLogin?client_id=%s&v=1.2&request_id=%s", quarkUOPBase, quarkClientID, quarkReqID())
	data, _, err := c.do(ctx, http.MethodGet, u, nil, nil, DefaultUserAgent, 1<<20)
	if err != nil {
		return "", "", fmt.Errorf("夸克二维码获取失败：%w", err)
	}
	var resp struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
		Data    struct {
			Members struct {
				Token string `json:"token"`
			} `json:"members"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", "", fmt.Errorf("夸克二维码响应解析失败：%w", err)
	}
	tok := strings.TrimSpace(resp.Data.Members.Token)
	if resp.Status != 2000000 || tok == "" {
		return "", "", fmt.Errorf("夸克二维码生成失败（%d）：%s", resp.Status, resp.Message)
	}
	qrURL := fmt.Sprintf("https://su.quark.cn/4_eMHBJ?token=%s&client_id=%s&ssb=weblogin&uc_param_str=&uc_biz_str=S%%3Acustom%%7COPT%%3ASAREA%%400%%7COPT%%3AIMMERSIVE%%401%%7COPT%%3ABACK_BTN_STYLE%%400",
		url.QueryEscape(tok), quarkClientID)
	return tok, qrURL, nil
}

// QuarkQRPoll checks whether the QR token has been confirmed.
// Status is one of "waiting", "expired", or "ok" (with a non-empty cookie).
func (c *Client) QuarkQRPoll(ctx context.Context, token string) (string, string, error) {
	u := fmt.Sprintf("%s/getServiceTicketByQrcodeToken?client_id=%s&v=1.2&token=%s&request_id=%s",
		quarkUOPBase, quarkClientID, url.QueryEscape(token), quarkReqID())
	data, _, err := c.do(ctx, http.MethodGet, u, nil, nil, DefaultUserAgent, 1<<20)
	if err != nil {
		return "waiting", "", err
	}
	var resp struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
		Data    struct {
			Members struct {
				ServiceTicket string `json:"service_ticket"`
			} `json:"members"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "waiting", "", err
	}
	switch resp.Status {
	case 50004001:
		return "waiting", "", nil
	case 50004002:
		return "expired", "", nil
	case 2000000:
		st := strings.TrimSpace(resp.Data.Members.ServiceTicket)
		if st == "" {
			return "waiting", "", nil
		}
		cookie, cerr := c.quarkExchangeTicket(ctx, st)
		if cerr != nil {
			return "", "", cerr
		}
		return "ok", cookie, nil
	default:
		return "waiting", "", fmt.Errorf("夸克扫码状态异常（%d）：%s", resp.Status, resp.Message)
	}
}

func (c *Client) quarkExchangeTicket(ctx context.Context, st string) (string, error) {
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{
		Transport: c.api.Transport,
		Jar:       jar,
		Timeout:   15 * time.Second,
	}
	doGet := func(target string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", DefaultUserAgent)
		req.Header.Set("Referer", quarkPanBase+"/")
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil
	}
	if err := doGet(quarkPanBase + "/account/info?st=" + url.QueryEscape(st) + "&lw=scan"); err != nil {
		return "", fmt.Errorf("夸克换取 Cookie 失败：%w", err)
	}
	// Touch drive-pc so __puus is issued alongside __pus.
	_ = doGet(quarkDrivePC + "/1/clouddrive/config?pr=ucpro&fr=pc")

	seen := map[string]string{}
	var order []string
	for _, raw := range []string{quarkPanBase, quarkDrivePC} {
		pu, _ := url.Parse(raw)
		for _, ck := range jar.Cookies(pu) {
			if ck.Name == "" || ck.Value == "" {
				continue
			}
			if _, ok := seen[ck.Name]; !ok {
				order = append(order, ck.Name)
			}
			seen[ck.Name] = ck.Value
		}
	}
	if len(order) == 0 {
		return "", errors.New("夸克授权成功但未返回有效 Cookie")
	}
	parts := make([]string, 0, len(order))
	for _, name := range order {
		parts = append(parts, name+"="+seen[name])
	}
	return strings.Join(parts, "; "), nil
}

// PushCompanionPanCookie writes a netdisk cookie into all supported T3 spider
// local config endpoints on port 9978:
//   - 王二小 / PanConfig: /proxy?do=pan&action=set<Provider>Cookie&value=...
//   - 饭太硬 / MDrive:    /proxy?do=<quark|baidu|UC>&type=input&推送=...
//
// Pushing to every active endpoint unifies netdisk logins across subscriptions.
func (c *Client) PushCompanionPanCookie(ctx context.Context, provider, cookie string) error {
	cookie = strings.TrimSpace(cookie)
	if cookie == "" {
		return errors.New("Cookie 不能为空")
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	wexMap := map[string]string{
		"quark":  "setQuarkCookie",
		"baidu":  "setBaiduCookie",
		"uc":     "setUcCookie",
		"pan115": "setPan115Cookie",
	}
	fanMap := map[string]string{
		"quark": "quark",
		"baidu": "baidu",
		"uc":    "UC",
	}
	wexAct := wexMap[prov]
	fanDo := fanMap[prov]
	if wexAct == "" && fanDo == "" {
		return fmt.Errorf("不支持的网盘类型：%s", provider)
	}

	var targets []string
	if wexAct != "" {
		targets = append(targets, fmt.Sprintf("http://127.0.0.1:9978/proxy?do=pan&action=%s&value=%s", wexAct, url.QueryEscape(cookie)))
	}
	if fanDo != "" {
		// 饭太硬's /proxy?do=input&csp=drive double-encodes the cookie value.
		doubleEnc := url.QueryEscape(url.QueryEscape(cookie))
		targets = append(targets, fmt.Sprintf("http://127.0.0.1:9978/proxy?do=%s&type=input&%%E6%%8E%%A8%%E9%%80%%81=%s", fanDo, doubleEnc))
	}

	var okCount int
	var lastErr error
	for _, target := range targets {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := c.companionHTTP().Do(req)
		if err != nil {
			lastErr = fmt.Errorf("写入本地网盘配置失败（请确认 T3 引擎已运行）：%w", err)
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("写入 Cookie 失败（HTTP %d）", resp.StatusCode)
			continue
		}
		var out struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(data, &out) == nil && out.Code != 0 {
			lastErr = errors.New(firstNonEmpty(out.Msg, "写入 Cookie 失败"))
			continue
		}
		okCount++
	}
	if okCount == 0 && lastErr != nil {
		return lastErr
	}
	return nil
}

// ClearCompanionPanCookie clears a saved netdisk cookie in the running T3
// companion so the user can cleanly switch accounts.
func (c *Client) ClearCompanionPanCookie(ctx context.Context, provider string) error {
	actionMap := map[string]string{
		"quark":  "clearQuarkCookie",
		"baidu":  "clearBaiduCookie",
		"uc":     "clearUc",
		"pan115": "clearPan115Cookie",
	}
	act := actionMap[strings.ToLower(strings.TrimSpace(provider))]
	if act == "" {
		return nil
	}
	target := fmt.Sprintf("http://127.0.0.1:9978/proxy?do=pan&action=%s", act)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := c.companionHTTP().Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return nil
}

var _ QuarkAuthService = (*Client)(nil)
