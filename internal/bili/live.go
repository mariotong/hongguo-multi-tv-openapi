package bili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
)

// LiveRecommend fetches recommended live rooms from api.live.bilibili.com
// (page 1 uses webMain/getList, page > 1 uses webMain/getMoreRecList so both
// guests and signed-in users get crisp 2026 live feeds without -352 blocks).
func (c *Client) LiveRecommend(ctx context.Context, page int) ([]LiveRoom, bool, error) {
	if page < 1 {
		page = 1
	}
	endpoint := "/xlive/web-interface/v1/webMain/getList"
	if page > 1 {
		endpoint = "/xlive/web-interface/v1/webMain/getMoreRecList"
	}
	data, _, err := c.getAPIAt(ctx, c.liveBaseURL, endpoint, map[string]string{"platform": "web"}, false, liveReferer)
	if err != nil {
		return nil, false, err
	}
	type rawRoom struct {
		RoomID         flexInt64 `json:"roomid"`
		UID            flexInt64 `json:"uid"`
		Title          string    `json:"title"`
		UName          string    `json:"uname"`
		Face           string    `json:"face"`
		Cover          string    `json:"cover"`
		Keyframe       string    `json:"keyframe"`
		Online         flexInt64 `json:"online"`
		AreaV2Name     string    `json:"area_v2_name"`
		AreaV2Parent   string    `json:"area_v2_parent_name"`
		AreaName       string    `json:"area_name"`
		ParentAreaName string    `json:"parent_area_name"`
	}
	var payload struct {
		RecommendRoomList []rawRoom `json:"recommend_room_list"`
		RankingList       []rawRoom `json:"ranking_list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, err
	}
	seen := map[int64]bool{}
	var out []LiveRoom
	add := func(r rawRoom) {
		rid := int64(r.RoomID)
		if rid <= 0 || seen[rid] {
			return
		}
		seen[rid] = true
		cover := r.Cover
		if cover == "" {
			cover = r.Keyframe
		}
		area := r.AreaV2Name
		if area == "" {
			area = r.AreaName
		}
		parent := r.AreaV2Parent
		if parent == "" {
			parent = r.ParentAreaName
		}
		out = append(out, LiveRoom{
			RoomID:         rid,
			UID:            int64(r.UID),
			Title:          cleanHTMLText(r.Title),
			UName:          strings.TrimSpace(r.UName),
			Face:           NormalizeImageURL(r.Face),
			Cover:          NormalizeImageURL(cover),
			AreaName:       strings.TrimSpace(area),
			ParentAreaName: strings.TrimSpace(parent),
			Online:         int64(r.Online),
			LiveStatus:     1,
		})
	}
	for _, r := range payload.RecommendRoomList {
		add(r)
	}
	for _, r := range payload.RankingList {
		add(r)
	}
	return out, len(out) > 0, nil
}

// SearchLive queries live rooms by keyword via search_type=live_room.
func (c *Client) SearchLive(ctx context.Context, keyword string, page int) ([]LiveRoom, bool, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, false, nil
	}
	if page < 1 {
		page = 1
	}
	params := map[string]string{
		"search_type": "live_room",
		"keyword":     keyword,
		"page":        itoa(page),
	}
	data, _, err := c.getAPI(ctx, "/x/web-interface/wbi/search/type", params, true, searchReferer)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return nil, false, err
	}
	var payload struct {
		NumPages flexInt64 `json:"numPages"`
		Result   []struct {
			RoomID     flexInt64 `json:"roomid"`
			UID        flexInt64 `json:"uid"`
			Title      string    `json:"title"`
			UName      string    `json:"uname"`
			UFace      string    `json:"uface"`
			UserCover  string    `json:"user_cover"`
			Cover      string    `json:"cover"`
			CateName   string    `json:"cate_name"`
			Online     flexInt64 `json:"online"`
			LiveStatus flexInt64 `json:"live_status"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, err
	}
	out := make([]LiveRoom, 0, len(payload.Result))
	for _, r := range payload.Result {
		if r.RoomID <= 0 {
			continue
		}
		cover := r.UserCover
		if cover == "" {
			cover = r.Cover
		}
		out = append(out, LiveRoom{
			RoomID:     int64(r.RoomID),
			UID:        int64(r.UID),
			Title:      cleanHTMLText(r.Title),
			UName:      cleanHTMLText(r.UName),
			Face:       NormalizeImageURL(r.UFace),
			Cover:      NormalizeImageURL(cover),
			AreaName:   strings.TrimSpace(r.CateName),
			Online:     int64(r.Online),
			LiveStatus: int(r.LiveStatus),
		})
	}
	return out, len(out) > 0 && (payload.NumPages == 0 || page < int(payload.NumPages)), nil
}

// LiveRoomInfo fetches room title, live status, viewer count, and area details.
func (c *Client) LiveRoomInfo(ctx context.Context, roomID int64) (LiveRoom, error) {
	if roomID <= 0 {
		return LiveRoom{}, errors.New("bili: invalid live room id")
	}
	ref := fmt.Sprintf("https://live.bilibili.com/%d", roomID)
	data, _, err := c.getAPIAt(ctx, c.liveBaseURL, "/room/v1/Room/get_info", map[string]string{
		"room_id": strconv.FormatInt(roomID, 10),
	}, false, ref)
	if err != nil {
		return LiveRoom{}, err
	}
	var payload struct {
		RoomID         flexInt64 `json:"room_id"`
		UID            flexInt64 `json:"uid"`
		Title          string    `json:"title"`
		UserCover      string    `json:"user_cover"`
		Keyframe       string    `json:"keyframe"`
		Online         flexInt64 `json:"online"`
		LiveStatus     flexInt64 `json:"live_status"`
		AreaName       string    `json:"area_name"`
		ParentAreaName string    `json:"parent_area_name"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return LiveRoom{}, err
	}
	cover := payload.UserCover
	if cover == "" {
		cover = payload.Keyframe
	}
	rid := int64(payload.RoomID)
	if rid == 0 {
		rid = roomID
	}
	return LiveRoom{
		RoomID:         rid,
		UID:            int64(payload.UID),
		Title:          cleanHTMLText(payload.Title),
		Cover:          NormalizeImageURL(cover),
		AreaName:       strings.TrimSpace(payload.AreaName),
		ParentAreaName: strings.TrimSpace(payload.ParentAreaName),
		Online:         int64(payload.Online),
		LiveStatus:     int(payload.LiveStatus),
	}, nil
}

// LivePlayURL resolves native HLS-TS (preferred for both macOS AVFoundation
// and Windows Media Foundation) or fallback stream URLs for a Bilibili live room.
func (c *Client) LivePlayURL(ctx context.Context, roomID int64, qn int) (LivePlayback, error) {
	if roomID <= 0 {
		return LivePlayback{}, errors.New("bili: invalid live room id")
	}
	if qn <= 0 {
		qn = 10000 // 原画; server automatically caps to max allowed for guest/login
	}
	ref := fmt.Sprintf("https://live.bilibili.com/%d", roomID)
	params := map[string]string{
		"room_id":  strconv.FormatInt(roomID, 10),
		"protocol": "0,1",
		"format":   "0,1,2",
		"codec":    "0,1",
		"qn":       itoa(qn),
		"platform": "web",
		"ptype":    "8",
	}
	data, _, err := c.getAPIAt(ctx, c.liveBaseURL, "/xlive/web-room/v2/index/getRoomPlayInfo", params, false, ref)
	if err != nil {
		return LivePlayback{}, err
	}
	var payload struct {
		RoomID      int64 `json:"room_id"`
		LiveStatus  int   `json:"live_status"`
		PlayURLInfo *struct {
			PlayURL struct {
				GQnDesc []struct {
					QN   int    `json:"qn"`
					Desc string `json:"desc"`
				} `json:"g_qn_desc"`
				Stream []struct {
					ProtocolName string `json:"protocol_name"`
					Format       []struct {
						FormatName string `json:"format_name"`
						Codec      []struct {
							CodecName string `json:"codec_name"`
							CurrentQN int    `json:"current_qn"`
							AcceptQN  []int  `json:"accept_qn"`
							BaseURL   string `json:"base_url"`
							URLInfo   []struct {
								Host  string `json:"host"`
								Extra string `json:"extra"`
							} `json:"url_info"`
						} `json:"codec"`
					} `json:"format"`
				} `json:"stream"`
			} `json:"playurl"`
		} `json:"playurl_info"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return LivePlayback{}, err
	}
	rid := payload.RoomID
	if rid == 0 {
		rid = roomID
	}
	if payload.LiveStatus != 1 {
		return LivePlayback{RoomID: rid, LiveStatus: payload.LiveStatus}, errors.New("主播暂未开播")
	}
	if payload.PlayURLInfo == nil {
		return LivePlayback{RoomID: rid, LiveStatus: payload.LiveStatus}, errors.New("未获取到直播流地址")
	}

	qnLabels := map[int]string{}
	for _, d := range payload.PlayURLInfo.PlayURL.GQnDesc {
		if strings.TrimSpace(d.Desc) != "" {
			qnLabels[d.QN] = strings.TrimSpace(d.Desc)
		}
	}

	type candidate struct {
		score    int
		curQN    int
		acceptQN []int
		urls     []string
	}
	var best *candidate
	for _, st := range payload.PlayURLInfo.PlayURL.Stream {
		for _, fm := range st.Format {
			for _, cd := range fm.Codec {
				if cd.BaseURL == "" || len(cd.URLInfo) == 0 {
					continue
				}
				var urls []string
				for _, ui := range cd.URLInfo {
					if ui.Host != "" {
						urls = append(urls, ui.Host+cd.BaseURL+ui.Extra)
					}
				}
				if len(urls) == 0 {
					continue
				}
				score := scoreLiveStream(runtime.GOOS, st.ProtocolName, fm.FormatName, cd.CodecName)
				if best == nil || score > best.score {
					best = &candidate{
						score:    score,
						curQN:    cd.CurrentQN,
						acceptQN: cd.AcceptQN,
						urls:     urls,
					}
				}
			}
		}
	}
	if best == nil || len(best.urls) == 0 {
		return LivePlayback{RoomID: rid, LiveStatus: payload.LiveStatus}, errors.New("未获取到兼容的 HLS 直播流")
	}

	labelFor := func(q int) string {
		if l := qnLabels[q]; l != "" {
			return l
		}
		switch q {
		case 10000:
			return "原画"
		case 400:
			return "蓝光"
		case 250:
			return "超清"
		case 150:
			return "高清"
		case 80:
			return "流畅"
		default:
			return itoa(q)
		}
	}
	var opts []LiveQuality
	for _, aq := range best.acceptQN {
		opts = append(opts, LiveQuality{QN: aq, Label: labelFor(aq)})
	}
	return LivePlayback{
		RoomID:          rid,
		LiveStatus:      payload.LiveStatus,
		Quality:         best.curQN,
		QualityLabel:    labelFor(best.curQN),
		AcceptQualities: opts,
		URLs:            best.urls,
		MediaHeaders: map[string]string{
			"User-Agent": DefaultUA,
			"Referer":    ref,
		},
	}, nil
}

func scoreLiveStream(goos, protocol, format, codec string) int {
	score := 0
	switch protocol {
	case "http_hls":
		score += 1000
	case "http_stream":
		score += 200
	}
	switch format {
	case "fmp4":
		if goos == "darwin" {
			score += 600
		} else {
			score += 300
		}
	case "ts":
		if goos == "windows" && codec == "hevc" {
			// Media Foundation's MPEG-TS demuxer cannot decode HEVC.
			score -= 1000
		} else {
			score += 500
		}
	case "flv":
		score += 50
	}
	switch codec {
	case "avc":
		score += 100
	case "hevc":
		score += 50
	}
	return score
}

// LiveDanmuInfo fetches the WBI-signed live danmaku WebSocket token & host list.
func (c *Client) LiveDanmuInfo(ctx context.Context, roomID int64) (LiveDanmuInfo, error) {
	if roomID <= 0 {
		return LiveDanmuInfo{}, errors.New("bili: invalid live room id")
	}
	ref := fmt.Sprintf("https://live.bilibili.com/%d", roomID)
	params := map[string]string{
		"id":           strconv.FormatInt(roomID, 10),
		"type":         "0",
		"web_location": "444.8",
	}
	data, _, err := c.getAPIAt(ctx, c.liveBaseURL, "/xlive/web-room/v1/index/getDanmuInfo", params, true, ref)
	if err != nil {
		return LiveDanmuInfo{}, err
	}
	var payload struct {
		Token    string `json:"token"`
		HostList []struct {
			Host    string `json:"host"`
			WSSPort int    `json:"wss_port"`
		} `json:"host_list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return LiveDanmuInfo{}, err
	}
	info := LiveDanmuInfo{Token: strings.TrimSpace(payload.Token)}
	for _, h := range payload.HostList {
		if strings.TrimSpace(h.Host) == "" {
			continue
		}
		port := h.WSSPort
		if port <= 0 {
			port = 443
		}
		info.Hosts = append(info.Hosts, LiveDanmuHost{Host: strings.TrimSpace(h.Host), WSSPort: port})
	}
	if len(info.Hosts) == 0 {
		info.Hosts = []LiveDanmuHost{{Host: "broadcastlv.chat.bilibili.com", WSSPort: 443}}
	}
	return info, nil
}

// SendLiveDanmaku sends a chat message to a Bilibili live room (requires login).
func (c *Client) SendLiveDanmaku(ctx context.Context, roomID int64, msg string) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	msg = strings.TrimSpace(msg)
	if roomID <= 0 || msg == "" {
		return errors.New("bili: 弹幕内容不能为空")
	}
	csrf := c.csrfToken()
	cookie := c.cookieHeader(ctx)
	ref := fmt.Sprintf("https://live.bilibili.com/%d", roomID)
	form := url.Values{
		"bubble":     {"0"},
		"msg":        {msg},
		"color":      {"16777215"},
		"mode":       {"1"},
		"fontsize":   {"25"},
		"rnd":        {strconv.FormatInt(c.now().Unix(), 10)},
		"roomid":     {strconv.FormatInt(roomID, 10)},
		"csrf":       {csrf},
		"csrf_token": {csrf},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.liveBaseURL+"/msg/send", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", DefaultUA)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", ref)
	req.Header.Set("Origin", "https://live.bilibili.com")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
	resp.Body.Close()
	if rerr != nil {
		return rerr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var env apiEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if env.Code != 0 {
		return &apiError{Code: env.Code, Message: env.errText()}
	}
	return nil
}
