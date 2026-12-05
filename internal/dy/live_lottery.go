package dy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// LiveLottery describes a room's 福袋. A zero DrawAt on an event ends it.
type LiveLottery struct {
	ID     uint64
	DrawAt time.Time
	Prize  string
}

const lotteryInProgress = 1

// LiveLottery reads the active 福袋 for viewers who enter after it opened.
func (c *Client) LiveLottery(ctx context.Context, room Live) (LiveLottery, error) {
	const origin = "https://live.douyin.com"
	const endpoint = "/webcast/lottery/melon/lottery_info/"
	query := url.Values{
		"aid": {"6383"}, "app_name": {"douyin_web"}, "live_id": {"1"},
		"device_platform": {"web"}, "query_from": {"1"}, "room_id": {room.RoomID},
	}
	encoded := query.Encode()
	address := origin + endpoint + "?" + encoded + "&a_bogus=" + url.QueryEscape(c.signer.Sign(encoded, ""))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return LiveLottery{}, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", origin+"/"+room.WebRID)
	req.Header.Set("Cookie", c.cookies().cookie)
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return LiveLottery{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return LiveLottery{}, fmt.Errorf("dy: %s HTTP %d", endpoint, resp.StatusCode)
	}
	var reply struct {
		Status int `json:"status_code"`
		Data   struct {
			Info struct {
				ID     uint64      `json:"lottery_id"`
				Status int         `json:"status"`
				DrawAt json.Number `json:"draw_time"`
				Prize  struct {
					Name string `json:"name"`
				} `json:"prize_info"`
			} `json:"lottery_info"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return LiveLottery{}, err
	}
	if reply.Status != 0 {
		return LiveLottery{}, fmt.Errorf("dy: %s status %d", endpoint, reply.Status)
	}
	info := reply.Data.Info
	draw, _ := info.DrawAt.Int64()
	if info.ID == 0 || info.Status != lotteryInProgress || draw <= 0 {
		return LiveLottery{}, nil
	}
	return LiveLottery{ID: info.ID, DrawAt: time.Unix(draw, 0), Prize: info.Prize.Name}, nil
}
