package rr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type storedSession struct {
	DeviceID string  `json:"deviceId"`
	Token    string  `json:"token,omitempty"`
	Account  Account `json:"account,omitempty"`
}

func (c *Client) sessionFile() string {
	dir := strings.TrimSpace(c.cfg.ProfileDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "renren-session.json")
}

func (c *Client) loadSession() {
	path := c.sessionFile()
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			var s storedSession
			if json.Unmarshal(raw, &s) == nil {
				c.deviceID = strings.TrimSpace(s.DeviceID)
				c.token = strings.TrimSpace(s.Token)
				c.account = s.Account
				if c.token != "" && c.account.Token == "" {
					c.account.Token = c.token
				}
			}
		}
	}
	if c.deviceID == "" {
		c.deviceID = newDeviceUUID()
		if path != "" {
			c.saveSessionLocked()
		}
	}
}

func (c *Client) saveSessionLocked() {
	path := c.sessionFile()
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	s := storedSession{
		DeviceID: c.deviceID,
		Token:    c.token,
		Account:  c.account,
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (c *Client) clearAuth() {
	c.mu.Lock()
	c.token = ""
	c.account = Account{}
	c.saveSessionLocked()
	c.mu.Unlock()
}

// LoggedIn reports whether a Renren user token is currently stored.
func (c *Client) LoggedIn() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token != ""
}

// CurrentAccount returns the last known signed-in account profile.
func (c *Client) CurrentAccount() Account {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.account
}

type rawVIPMedal struct {
	IsExpired flexBool   `json:"isExpired"`
	EndTime   flexString `json:"endTime"`
}

type rawUserInfo struct {
	ID         flexString   `json:"id"`
	NickName   string       `json:"nickName"`
	HeadImgURL string       `json:"headImgUrl"`
	Mobile     string       `json:"mobile"`
	Level      flexInt64    `json:"level"`
	VIPMedal   *rawVIPMedal `json:"vipMedal"`
}

func parseVIPMedal(m *rawVIPMedal) (bool, time.Time) {
	if m == nil {
		return false, time.Time{}
	}
	endAt := parseFlexTime(m.EndTime.String())
	return !bool(m.IsExpired), endAt
}

func parseFlexTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n >= 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	for _, layout := range []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006/01/02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func buildAccount(u *rawUserInfo, topMedal *rawVIPMedal, token string) Account {
	if u == nil {
		return Account{Token: token}
	}
	medal := u.VIPMedal
	if medal == nil {
		medal = topMedal
	}
	isVIP, endAt := parseVIPMedal(medal)
	return Account{
		ID:       u.ID.String(),
		Nickname: strings.TrimSpace(u.NickName),
		Avatar:   NormalizeImageURL(u.HeadImgURL, false),
		Mobile:   strings.TrimSpace(u.Mobile),
		Level:    int(u.Level),
		IsVIP:    isVIP,
		VIPEndAt: endAt,
		Token:    token,
	}
}

// QRStart requests a new PC QR login mark from /m-station/user/scan/mark.
func (c *Client) QRStart(ctx context.Context) (QRSession, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/user/scan/mark", nil, nil, false, "")
	if err != nil {
		return QRSession{}, err
	}
	var payload struct {
		Mark string `json:"mark"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return QRSession{}, fmt.Errorf("rr: parse qr mark: %w", err)
	}
	mark := strings.TrimSpace(payload.Mark)
	if mark == "" {
		return QRSession{}, errors.New("rr: empty qr login mark")
	}
	return QRSession{Mark: mark, Content: mark}, nil
}

// QRPoll checks scan status for mark via /m-station/user/scan/status.
// On success it stores and persists the returned token and account profile.
func (c *Client) QRPoll(ctx context.Context, mark string) (QRPollResult, error) {
	mark = strings.TrimSpace(mark)
	if mark == "" {
		return QRPollResult{}, errors.New("rr: empty qr mark")
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/user/scan/status", url.Values{"mark": {mark}}, nil, false, "")
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == "2002" {
			return QRPollResult{Status: QRExpired, Message: ae.Msg}, nil
		}
		return QRPollResult{}, err
	}
	trimmed := strings.TrimSpace(string(env.Data))
	if trimmed == "" || trimmed == "null" {
		return QRPollResult{Status: QRWaiting}, nil
	}

	acc, tok, err := parseAuthLoginPayload(env.Data)
	if err != nil {
		return QRPollResult{}, fmt.Errorf("rr: parse qr poll: %w", err)
	}
	if tok == "" {
		return QRPollResult{Status: QRWaiting}, nil
	}
	c.saveAuth(tok, acc)

	return QRPollResult{
		Status:  QRSuccess,
		Account: acc,
		Message: "登录成功",
	}, nil
}

func parseAuthLoginPayload(raw json.RawMessage) (Account, string, error) {
	var payload struct {
		Token      string       `json:"token"`
		User       *rawUserInfo `json:"user"`
		VIPMedal   *rawVIPMedal `json:"vipMedal"`
		ID         flexString   `json:"id"`
		NickName   string       `json:"nickName"`
		HeadImgURL string       `json:"headImgUrl"`
		Mobile     string       `json:"mobile"`
		Level      flexInt64    `json:"level"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Account{}, "", err
	}
	tok := strings.TrimSpace(payload.Token)
	if tok == "" {
		return Account{}, "", nil
	}
	user := payload.User
	if user == nil {
		user = &rawUserInfo{
			ID:         payload.ID,
			NickName:   payload.NickName,
			HeadImgURL: payload.HeadImgURL,
			Mobile:     payload.Mobile,
			Level:      payload.Level,
			VIPMedal:   payload.VIPMedal,
		}
	}
	return buildAccount(user, payload.VIPMedal, tok), tok, nil
}

func (c *Client) saveAuth(tok string, acc Account) {
	c.mu.Lock()
	c.token = tok
	c.account = acc
	c.saveSessionLocked()
	c.mu.Unlock()
}

func isValidMainlandMobile(s string) bool {
	if len(s) != 11 || s[0] != '1' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidSMSCode(s string) bool {
	if len(s) < 4 || len(s) > 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// SendSMSCode requests an SMS verification code via /m-station/user/send/code.
// When the server requests Shumei slider verification (verificationCode == 3001),
// it returns ErrCaptchaRequired so the UI can obtain rid and retry.
func (c *Client) SendSMSCode(ctx context.Context, mobile, rid string) error {
	mobile = strings.TrimSpace(mobile)
	if !isValidMainlandMobile(mobile) {
		return errors.New("请输入正确的 11 位手机号")
	}
	body := map[string]any{"mobile": mobile}
	if r := strings.TrimSpace(rid); r != "" {
		body["rid"] = r
	}
	env, err := c.doAPI(ctx, http.MethodPost, "/m-station/user/send/code", nil, body, false, "")
	if err != nil {
		return err
	}
	var resp struct {
		VerificationCode flexInt64 `json:"verificationCode"`
	}
	if trimmed := strings.TrimSpace(string(env.Data)); trimmed != "" && trimmed != "null" {
		_ = json.Unmarshal(env.Data, &resp)
	}
	switch int(resp.VerificationCode) {
	case 3001:
		return ErrCaptchaRequired
	case 3000:
		if strings.TrimSpace(rid) != "" {
			return ErrCaptchaInvalid
		}
	}
	return nil
}

// LoginWithSMS completes phone + SMS verification login via /m-station/user/login
// and persists the resulting token and account profile.
func (c *Client) LoginWithSMS(ctx context.Context, mobile, code string) (Account, error) {
	mobile = strings.TrimSpace(mobile)
	code = strings.TrimSpace(code)
	if !isValidMainlandMobile(mobile) {
		return Account{}, errors.New("请输入正确的 11 位手机号")
	}
	if !isValidSMSCode(code) {
		return Account{}, errors.New("请输入 4-6 位短信验证码")
	}
	body := map[string]any{
		"mobile":  mobile,
		"captcha": code,
	}
	env, err := c.doAPI(ctx, http.MethodPost, "/m-station/user/login", nil, body, false, "")
	if err != nil {
		return Account{}, err
	}
	acc, tok, err := parseAuthLoginPayload(env.Data)
	if err != nil {
		return Account{}, fmt.Errorf("rr: parse sms login: %w", err)
	}
	if tok == "" {
		return Account{}, errors.New("登录未返回有效凭证，请重试")
	}
	if acc.Mobile == "" {
		acc.Mobile = mobile
	}
	c.saveAuth(tok, acc)
	return acc, nil
}

// SaveToken validates a raw token against /m-station/user/profile and persists
// it on success. Invalid tokens leave any existing session unchanged.
func (c *Client) SaveToken(ctx context.Context, token string) (Account, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return Account{}, ErrNeedLogin
	}
	acc, ok, err := c.fetchProfile(ctx, tok)
	if err != nil {
		return Account{}, fmt.Errorf("%w: %v", ErrNeedLogin, err)
	}
	if !ok {
		return Account{}, ErrNeedLogin
	}
	c.mu.Lock()
	c.token = tok
	c.account = acc
	c.saveSessionLocked()
	c.mu.Unlock()
	return acc, nil
}

// Profile verifies the stored token via /m-station/user/profile and refreshes
// the cached account. Expired tokens (codes 1024 / 10032) are cleared.
func (c *Client) Profile(ctx context.Context) (Account, bool, error) {
	c.mu.RLock()
	tok := c.token
	c.mu.RUnlock()
	if tok == "" {
		return Account{}, false, nil
	}
	acc, ok, err := c.fetchProfile(ctx, tok)
	if err != nil {
		return Account{}, false, err
	}
	if !ok {
		// A login that landed while the check was out keeps its new token.
		c.mu.Lock()
		if c.token == tok {
			c.token = ""
			c.account = Account{}
			c.saveSessionLocked()
		}
		c.mu.Unlock()
		return Account{}, false, nil
	}
	c.mu.Lock()
	if c.token == tok {
		c.account = acc
		c.saveSessionLocked()
	}
	c.mu.Unlock()
	return acc, true, nil
}

func (c *Client) fetchProfile(ctx context.Context, tok string) (Account, bool, error) {
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/user/profile", nil, nil, false, tok)
	if err != nil {
		if errors.Is(err, ErrNeedLogin) {
			return Account{}, false, nil
		}
		return Account{}, false, err
	}
	trimmed := strings.TrimSpace(string(env.Data))
	if trimmed == "" || trimmed == "null" {
		return Account{}, false, nil
	}
	var payload struct {
		User       *rawUserInfo `json:"user"`
		VIPMedal   *rawVIPMedal `json:"vipMedal"`
		ID         flexString   `json:"id"`
		NickName   string       `json:"nickName"`
		HeadImgURL string       `json:"headImgUrl"`
		Mobile     string       `json:"mobile"`
		Level      flexInt64    `json:"level"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return Account{}, false, fmt.Errorf("rr: parse profile: %w", err)
	}
	user := payload.User
	if user == nil {
		user = &rawUserInfo{
			ID:         payload.ID,
			NickName:   payload.NickName,
			HeadImgURL: payload.HeadImgURL,
			Mobile:     payload.Mobile,
			Level:      payload.Level,
			VIPMedal:   payload.VIPMedal,
		}
	}
	if user.ID.String() == "" && strings.TrimSpace(user.NickName) == "" {
		return Account{}, false, nil
	}
	return buildAccount(user, payload.VIPMedal, tok), true, nil
}

// Logout sends a best-effort POST /m-station/user/logout and clears local auth.
func (c *Client) Logout(ctx context.Context) error {
	if c.LoggedIn() {
		_, _ = c.doAPI(ctx, http.MethodPost, "/m-station/user/logout", nil, nil, false, "")
	}
	c.clearAuth()
	return nil
}

// History fetches synced watch history from /user/history/list.
func (c *Client) History(ctx context.Context, pageNum, pageSize int) (Page[HistoryItem], error) {
	if !c.LoggedIn() {
		return Page[HistoryItem]{}, ErrNeedLogin
	}
	if pageNum < 1 {
		pageNum = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	q := url.Values{
		"pageNum":  {strconv.Itoa(pageNum)},
		"pageSize": {strconv.Itoa(pageSize)},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/user/history/list", q, nil, false, "")
	if err != nil {
		return Page[HistoryItem]{}, err
	}
	var payload struct {
		Content     []rawHistoryItem `json:"content"`
		Total       flexInt64        `json:"total"`
		CurrentPage flexInt64        `json:"currentPage"`
		IsEnd       *flexBool        `json:"isEnd"`
		End         *flexBool        `json:"end"`
	}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			return Page[HistoryItem]{}, fmt.Errorf("rr: parse history: %w", err)
		}
	}
	items := make([]HistoryItem, 0, len(payload.Content))
	for _, raw := range payload.Content {
		it := raw.toHistoryItem()
		if it.DramaID == "" {
			continue
		}
		items = append(items, it)
	}
	hasMore := len(items) >= pageSize
	if payload.IsEnd != nil {
		hasMore = !bool(*payload.IsEnd) && len(items) > 0
	} else if payload.End != nil {
		hasMore = !bool(*payload.End) && len(items) > 0
	}
	return Page[HistoryItem]{
		Items:   items,
		Page:    pageNum,
		Total:   int(payload.Total),
		HasMore: hasMore,
	}, nil
}

type rawHistoryItem struct {
	ID               flexString `json:"id"`
	SeasonID         flexString `json:"seasonId"`
	DramaID          flexString `json:"dramaId"`
	EpisodeID        flexString `json:"episodeId"`
	EpisodeSID       flexString `json:"episodeSid"`
	Episode          flexInt64  `json:"episode"`
	EpisodeNo        flexInt64  `json:"episodeNo"`
	Title            string     `json:"title"`
	VerticalCoverURL string     `json:"verticalCoverUrl"`
	CoverURL         string     `json:"coverUrl"`
	DramaType        string     `json:"dramaType"`
	Quality          string     `json:"quality"`
	SeekToPosition   flexInt64  `json:"seekToPosition"`
	TotalLen         flexInt64  `json:"totalLen"`
	Finish           flexBool   `json:"finish"`
	LocalTime        flexInt64  `json:"localTime"`
	CloseMovieTime   flexInt64  `json:"closeMovieTime"`
	UpdateTime       flexInt64  `json:"updateTime"`
}

func (r rawHistoryItem) toHistoryItem() HistoryItem {
	dramaID := firstNonEmpty(r.SeasonID.String(), r.DramaID.String(), r.ID.String())
	epSID := firstNonEmpty(r.EpisodeSID.String(), r.EpisodeID.String())
	epNo := int(r.Episode)
	if epNo == 0 {
		epNo = int(r.EpisodeNo)
	}
	cover := NormalizeImageURL(firstNonEmpty(r.VerticalCoverURL, r.CoverURL), false)
	posMs := int64(r.SeekToPosition)
	totalRaw := int64(r.TotalLen)
	var dur time.Duration
	if totalRaw > 0 {
		// Renren web history records sometimes store totalLen in seconds while
		// seekToPosition is in milliseconds (matching profile page normalization).
		if posMs > totalRaw {
			dur = time.Duration(totalRaw) * time.Second
		} else {
			dur = time.Duration(totalRaw) * time.Millisecond
		}
	}
	tsMs := int64(r.LocalTime)
	if tsMs == 0 {
		tsMs = int64(r.CloseMovieTime)
	}
	if tsMs == 0 {
		tsMs = int64(r.UpdateTime)
	}
	var updated time.Time
	if tsMs > 0 {
		if tsMs >= 1e12 {
			updated = time.UnixMilli(tsMs)
		} else {
			updated = time.Unix(tsMs, 0)
		}
	}
	return HistoryItem{
		DramaID:    dramaID,
		EpisodeSID: epSID,
		EpisodeNo:  epNo,
		Title:      strings.TrimSpace(r.Title),
		CoverURL:   cover,
		DramaType:  strings.TrimSpace(r.DramaType),
		Quality:    strings.TrimSpace(r.Quality),
		Position:   time.Duration(posMs) * time.Millisecond,
		Duration:   dur,
		Finished:   bool(r.Finish),
		UpdatedAt:  updated,
	}
}

// SaveHistory posts a watch progress record to /user/history/save.
// When logged out, it returns nil as a no-op.
func (c *Client) SaveHistory(ctx context.Context, item HistoryItem) error {
	if !c.LoggedIn() {
		return nil
	}
	dramaID := strings.TrimSpace(item.DramaID)
	if dramaID == "" {
		return nil
	}
	nowMs := c.now().UnixMilli()
	if !item.UpdatedAt.IsZero() {
		nowMs = item.UpdatedAt.UnixMilli()
	}
	posMs := item.Position.Milliseconds()
	if posMs < 0 {
		posMs = 0
	}
	totalMs := item.Duration.Milliseconds()
	if totalMs < 0 {
		totalMs = 0
	}
	finished := item.Finished
	if !finished && totalMs > 0 && totalMs-posMs < 30_000 {
		finished = true
	}
	epNo := item.EpisodeNo
	if epNo <= 0 {
		epNo = 1
	}

	entry := map[string]any{
		"title":          strings.TrimSpace(item.Title),
		"seasonId":       dramaID,
		"episodeId":      strings.TrimSpace(item.EpisodeSID),
		"episode":        epNo,
		"coverUrl":       strings.TrimSpace(item.CoverURL),
		"totalLen":       totalMs,
		"seekToPosition": posMs,
		"closeMovieTime": nowMs,
		"quality":        strings.TrimSpace(item.Quality),
		"type":           1,
		"localTime":      nowMs,
		"finish":         finished,
		"realPlayTime":   posMs,
		"linkUrl":        fmt.Sprintf("/drama/%s?episodeNo=%d", dramaID, epNo),
	}
	if dt := strings.TrimSpace(item.DramaType); dt != "" {
		entry["dramaType"] = dt
	}

	_, err := c.doAPI(ctx, http.MethodPost, "/user/history/save", nil, []any{entry}, false, "")
	return err
}

// Favorites fetches the signed-in user's collected dramas via /m-station/user/behavior/page.
func (c *Client) Favorites(ctx context.Context, pageNum, pageSize int) (Page[Drama], error) {
	if !c.LoggedIn() {
		return Page[Drama]{}, ErrNeedLogin
	}
	if pageNum < 1 {
		pageNum = 1
	}
	if pageSize < 1 {
		pageSize = 30
	}
	q := url.Values{
		"order": {"DESC"},
		"page":  {strconv.Itoa(pageNum)},
		"rows":  {strconv.Itoa(pageSize)},
		"sort":  {"CreateTime"},
	}
	env, err := c.doAPI(ctx, http.MethodGet, "/m-station/user/behavior/page", q, nil, false, "")
	if err != nil {
		return Page[Drama]{}, err
	}
	var payload struct {
		Results []rawDrama `json:"results"`
		Content []rawDrama `json:"content"`
		Total   flexInt64  `json:"total"`
		IsEnd   *flexBool  `json:"isEnd"`
	}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			return Page[Drama]{}, fmt.Errorf("rr: parse favorites: %w", err)
		}
	}
	rawList := payload.Results
	if len(rawList) == 0 {
		rawList = payload.Content
	}
	items := make([]Drama, 0, len(rawList))
	for _, r := range rawList {
		d := r.toDrama()
		if d.ID == "" {
			continue
		}
		items = append(items, d)
	}
	hasMore := len(items) >= pageSize
	if payload.IsEnd != nil {
		hasMore = !bool(*payload.IsEnd) && len(items) > 0
	}
	total := int(payload.Total)
	if total == 0 && env.RecordsTotal > 0 {
		total = int(env.RecordsTotal)
	}
	return Page[Drama]{
		Items:   items,
		Page:    pageNum,
		Total:   total,
		HasMore: hasMore,
	}, nil
}

// SetFavorite adds or removes a drama from the signed-in user's favorites.
func (c *Client) SetFavorite(ctx context.Context, dramaID string, fav bool) error {
	if !c.LoggedIn() {
		return ErrNeedLogin
	}
	id := strings.TrimSpace(dramaID)
	if id == "" {
		return errors.New("rr: empty drama id")
	}
	q := url.Values{"seasonId": {id}}
	if fav {
		_, err := c.doAPI(ctx, http.MethodPost, "/m-station/behavior/add", q, nil, false, "")
		return err
	}
	_, err := c.doAPI(ctx, http.MethodDelete, "/m-station/behavior/delete", q, nil, false, "")
	return err
}
