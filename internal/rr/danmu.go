package rr

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type rawDanmuItem struct {
	D string `json:"d"`
	P string `json:"p"`
}

// Danmaku fetches bullet comments for episodeSID from the static danmaku CDN,
// falling back to FallbackDanmuBase on transport or non-404 errors.
// HTTP 404 (including "Document not found") is treated as an empty danmaku list.
func (c *Client) Danmaku(ctx context.Context, episodeSID string, choiceOnly bool) ([]Danmaku, error) {
	sid := strings.TrimSpace(episodeSID)
	if sid == "" {
		return nil, nil
	}
	path := "/v1/produce/danmu/EPISODE/" + url.PathEscape(sid)
	if choiceOnly {
		path = "/v1/produce/danmu/choice/EPISODE/" + url.PathEscape(sid)
	}

	body, notFound, err := c.fetchDanmuRaw(ctx, c.danmuBase+path)
	if err != nil && c.fallbackDanmuBase != "" && c.fallbackDanmuBase != c.danmuBase {
		body, notFound, err = c.fetchDanmuRaw(ctx, c.fallbackDanmuBase+path)
	}
	if err != nil {
		return nil, err
	}
	if notFound || len(body) == 0 {
		return nil, nil
	}

	return parseDanmakuJSON(body)
}

func (c *Client) fetchDanmuRaw(ctx context.Context, endpoint string) (body []byte, notFound bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("Origin", DefaultWebOrigin)
	req.Header.Set("Referer", DefaultWebReferer)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if strings.Contains(string(raw), "Document not found") {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("rr danmu HTTP %d", resp.StatusCode)
	}
	return raw, false, nil
}

func parseDanmakuJSON(raw []byte) ([]Danmaku, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || strings.Contains(trimmed, "Document not found") {
		return nil, nil
	}
	var items []rawDanmuItem
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, fmt.Errorf("rr: parse danmaku: %w", err)
	}
	out := make([]Danmaku, 0, len(items))
	for _, it := range items {
		text := strings.TrimSpace(it.D)
		if text == "" {
			continue
		}
		dm := parseDanmuAttrs(it.P)
		dm.Text = text
		out = append(out, dm)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].At < out[j].At
	})
	return out, nil
}

// parseDanmuAttrs parses the comma-separated danmaku metadata string:
// seconds,type,fontSize,fontColor,createTime,fixedType,authorId,danmuId,danmuLevel,danmuStyle,danmuLikeCount
func parseDanmuAttrs(p string) Danmaku {
	dm := Danmaku{
		Mode:     1,
		FontSize: 25,
		Color:    0xFFFFFF,
	}
	parts := strings.Split(p, ",")
	if len(parts) > 0 {
		if sec, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); err == nil && sec >= 0 {
			dm.At = time.Duration(sec * float64(time.Second))
		}
	}
	if len(parts) > 1 {
		if m, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && m > 0 {
			dm.Mode = m
		}
	}
	if len(parts) > 2 {
		if fs, err := strconv.Atoi(strings.TrimSpace(parts[2])); err == nil && fs > 0 {
			dm.FontSize = fs
		}
	}
	if len(parts) > 3 {
		if col, ok := parseDanmuColor(parts[3]); ok {
			dm.Color = col
		}
	}
	if len(parts) > 6 {
		dm.AuthorID = strings.TrimSpace(parts[6])
	}
	if len(parts) > 7 {
		dm.ID = strings.TrimSpace(parts[7])
	}
	if len(parts) > 10 {
		if likes, err := strconv.Atoi(strings.TrimSpace(parts[10])); err == nil && likes > 0 {
			dm.Likes = likes
		}
	}
	return dm
}

func parseDanmuColor(s string) (uint32, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if strings.HasPrefix(s, "#") {
		h := strings.TrimPrefix(s, "#")
		if len(h) == 3 {
			h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
		}
		if v, err := strconv.ParseUint(h, 16, 32); err == nil {
			return uint32(v), true
		}
		return 0, false
	}
	if v, err := strconv.ParseUint(s, 10, 32); err == nil {
		return uint32(v), true
	}
	return 0, false
}
