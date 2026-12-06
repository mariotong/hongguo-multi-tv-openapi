package tiktok

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"douyin/internal/dy"
)

type ttImageURL struct {
	URLList []string `json:"url_list"`
}

type ttLiveStreamURL struct {
	HLS    string            `json:"hls_pull_url"`
	HLSMap map[string]string `json:"hls_pull_url_map"`
	SDK    struct {
		Pull struct {
			Data string `json:"stream_data"`
		} `json:"pull_data"`
	} `json:"live_core_sdk_data"`
}

type ttLiveOwner struct {
	ID          flexInt    `json:"id"`
	IDStr       string     `json:"id_str"`
	SecUID      string     `json:"sec_uid"`
	DisplayID   string     `json:"display_id"`
	UniqueID    string     `json:"uniqueId"`
	Nickname    string     `json:"nickname"`
	AvatarThumb ttImageURL `json:"avatar_thumb"`
	AvatarMed   ttImageURL `json:"avatar_medium"`
}

type ttLiveRoom struct {
	ID        flexInt         `json:"id"`
	IDStr     string          `json:"id_str"`
	RoomID    string          `json:"roomId"`
	Title     string          `json:"title"`
	Status    int             `json:"status"` // 2: live, 4: ended
	UserCount flexInt         `json:"user_count"`
	Cover     ttImageURL      `json:"cover"`
	Owner     ttLiveOwner     `json:"owner"`
	StreamURL ttLiveStreamURL `json:"stream_url"`
}

func formatLiveViewers(n int64) string {
	switch {
	case n <= 0:
		return ""
	case n >= 10000:
		return fmt.Sprintf("%.1f万", float64(n)/10000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func tiktokLiveTier(key string) (name string, rank int) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "origin", "origion":
		return "原画", 6
	case "uhd", "uhd_60", "full_hd1":
		return "蓝光", 5
	case "hd", "hd_60", "hd1":
		return "超清", 4
	case "sd", "sd2":
		return "高清", 3
	case "ld", "sd1":
		return "标清", 2
	case "md":
		return "流畅", 1
	default:
		return "", 0
	}
}

func forceHTTPS(u string) string {
	if strings.HasPrefix(u, "http://") {
		return "https://" + strings.TrimPrefix(u, "http://")
	}
	return u
}

func parseTikTokLiveStream(su ttLiveStreamURL) (hls, h264 string, streams []dy.LiveStream, qs []dy.Quality) {
	byKey := map[string]dy.LiveStream{}

	// 1. Parse live_core_sdk_data.pull_data.stream_data JSON if present.
	if raw := strings.TrimSpace(su.SDK.Pull.Data); raw != "" {
		var sd struct {
			Data map[string]struct {
				Main struct {
					HLS       string `json:"hls"`
					FLV       string `json:"flv"`
					SDKParams string `json:"sdk_params"`
				} `json:"main"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(raw), &sd) == nil {
			for k, v := range sd.Data {
				u := forceHTTPS(firstValidHTTPURL([]string{v.Main.HLS}))
				// Many rooms on the LIVE page come as FLV only; the player
				// takes FLV as it does Douyin's (#41), and plays it first.
				flv := forceHTTPS(firstValidHTTPURL([]string{v.Main.FLV}))
				if u == "" && flv == "" {
					continue
				}
				name, rank := tiktokLiveTier(k)
				if rank == 0 {
					continue
				}
				isH264 := true
				var sp struct {
					VCodec string `json:"VCodec"`
				}
				if json.Unmarshal([]byte(v.Main.SDKParams), &sp) == nil && sp.VCodec != "" {
					isH264 = strings.EqualFold(sp.VCodec, "h264")
				}
				byKey[strings.ToLower(k)] = dy.LiveStream{
					Name:   name,
					SDKKey: strings.ToLower(k),
					URL:    u,
					FLV:    flv,
					H264:   isH264,
					Level:  rank,
				}
			}
		}
	}

	// 2. Supplement from hls_pull_url_map.
	for k, rawU := range su.HLSMap {
		u := forceHTTPS(firstValidHTTPURL([]string{rawU}))
		if u == "" {
			continue
		}
		lk := strings.ToLower(k)
		if existing, ok := byKey[lk]; ok {
			if existing.BackupURL == "" && existing.URL != u {
				existing.BackupURL = u
				byKey[lk] = existing
			}
			continue
		}
		name, rank := tiktokLiveTier(k)
		if rank == 0 {
			name, rank = strings.ToUpper(k), 2
		}
		byKey[lk] = dy.LiveStream{
			Name:   name,
			SDKKey: lk,
			URL:    u,
			H264:   true,
			Level:  rank,
		}
	}

	// 3. Fallback single hls_pull_url.
	primary := forceHTTPS(firstValidHTTPURL([]string{su.HLS}))
	if len(byKey) == 0 && primary != "" {
		byKey["hd"] = dy.LiveStream{
			Name:   "高清",
			SDKKey: "hd",
			URL:    primary,
			H264:   true,
			Level:  3,
		}
	}

	streams = make([]dy.LiveStream, 0, len(byKey))
	for _, st := range byKey {
		streams = append(streams, st)
	}
	sort.Slice(streams, func(i, j int) bool {
		if streams[i].Level != streams[j].Level {
			return streams[i].Level > streams[j].Level
		}
		return streams[i].Name < streams[j].Name
	})

	for _, st := range streams {
		if hls == "" {
			hls = st.URL
		}
		if h264 == "" && st.H264 {
			h264 = st.URL
		}
		qs = append(qs, dy.Quality{
			Name: st.Name,
			URL:  cmp.Or(st.URL, st.FLV),
		})
	}
	if hls == "" {
		hls = primary
	}
	return hls, h264, streams, qs
}

func parseTikTokLiveRoom(rm ttLiveRoom) (dy.Video, bool) {
	roomID := firstNonEmpty(rm.IDStr, rm.RoomID)
	if roomID == "" && rm.ID > 0 {
		roomID = fmt.Sprintf("%d", rm.ID)
	}
	hls, h264, streams, qs := parseTikTokLiveStream(rm.StreamURL)
	if roomID == "" || len(qs) == 0 {
		return dy.Video{}, false
	}
	handle := firstNonEmpty(rm.Owner.DisplayID, rm.Owner.UniqueID)
	author := firstNonEmpty(rm.Owner.Nickname, handle, "TikTok LIVE")
	ownerID := rm.Owner.IDStr
	if ownerID == "" && rm.Owner.ID > 0 {
		ownerID = fmt.Sprintf("%d", rm.Owner.ID)
	}
	cover := firstValidHTTPURL(rm.Cover.URLList)
	avatar := firstNonEmpty(
		firstValidHTTPURL(rm.Owner.AvatarThumb.URLList),
		firstValidHTTPURL(rm.Owner.AvatarMed.URLList),
	)
	desc := strings.TrimSpace(rm.Title)
	if desc == "" {
		desc = author + " 正在直播"
	}
	return dy.Video{
		ID:        "live:" + roomID,
		Desc:      desc,
		Author:    author,
		AuthorID:  firstNonEmpty(rm.Owner.SecUID, handle),
		AuthorUID: ownerID,
		Cover:     cover,
		Poster:    cover,
		Avatar:    avatar,
		Qualities: qs,
		Live: &dy.Live{
			RoomID:  roomID,
			WebRID:  firstNonEmpty(handle, roomID),
			OwnerID: ownerID,
			HLS:     hls,
			H264HLS: h264,
			Ended:   rm.Status == 4,
			Streams: streams,
			Viewers: formatLiveViewers(int64(rm.UserCount)),
		},
	}, true
}

func parseTikTokLiveRooms(rooms []ttLiveRoom) []dy.Video {
	out := make([]dy.Video, 0, len(rooms))
	seen := make(map[string]bool, len(rooms))
	for _, rm := range rooms {
		v, ok := parseTikTokLiveRoom(rm)
		if !ok || seen[v.ID] {
			continue
		}
		seen[v.ID] = true
		out = append(out, v)
	}
	return out
}

// tiktokLivePage is the web app's LIVE page. Only its security SDK signs
// webcast requests (X-Gnarly, X-Dynosaur): the same fetch from /explore is
// sent unsigned and refused with 403, and /api/ calls made from /live are
// refused, so the WebView goes there for the list and comes back after.
const tiktokLivePage = BaseURL + "/live"

// liveFeedJS asks webcast/feed/ for up to n pages of LIVE rooms the way the
// LIVE page does: it copies the page's own feed request (host, region, device
// params), drops the signature so the SDK signs it afresh, and pages on with
// max_time.
const liveFeedJS = `
const [maxTime, n] = %s;
if (!location.pathname.startsWith("/live")) return { why: "page " + location.pathname };
const feeds = () => performance.getEntriesByType("resource").map((e) => e.name)
  .filter((n) => n.includes("/webcast/feed/?"));
for (let i = 0; i < 40 && !feeds().length; i++) await new Promise((r) => setTimeout(r, 200));
const base = feeds()[0];
if (!base) return { why: "no feed request on the page" };
const pages = [];
let mt = maxTime;
for (let i = 0; i < n; i++) {
  const u = new URL(base);
  for (const k of ["X-Bogus", "X-Gnarly", "X-Dynosaur", "msToken"]) u.searchParams.delete(k);
  u.searchParams.set("channel_id", "86");
  u.searchParams.set("content_type", "0");
  u.searchParams.set("req_from", "pc_web_suggested_host");
  u.searchParams.set("max_time", String(mt));
  let status = 0, text = "";
  try {
    const r = await fetch(u.toString(), { credentials: "include", headers: { accept: "application/json, text/plain, */*" } });
    if (r && typeof r.text === "function") {
      status = r.status;
      text = await r.text();
    }
  } catch {}
  if (!text || status !== 200) {
    const xr = await new Promise((resolve) => {
      const xhr = new XMLHttpRequest();
      xhr.open("GET", u.toString(), true);
      xhr.withCredentials = true;
      xhr.setRequestHeader("Accept", "application/json, text/plain, */*");
      xhr.onload = () => resolve({ status: xhr.status, text: xhr.responseText || "" });
      xhr.onerror = () => resolve({ status: 0, text: "" });
      xhr.send();
    });
    status = xr.status;
    text = xr.text;
  }
  if (status !== 200 || !text) {
    if (pages.length) break;
    return { why: "HTTP " + status };
  }
  pages.push(text);
  let d;
  try { d = JSON.parse(text); } catch { break; }
  const next = d && d.extra && Number(d.extra.max_time);
  if (!d || !d.extra || !d.extra.has_more || !next || next === mt) break;
  mt = next;
}
return { pages };`

// livePages is how many pages of rooms one trip to the LIVE page brings.
const livePages = 2

// liveFeed fetches up to livePages pages of webcast/feed/ from the LIVE page
// and puts the WebView back where it was.
func (c *Client) liveFeed(maxTime int64) ([][]byte, error) {
	w := c.getWeb()
	if w == nil {
		return nil, errors.New("TikTok 网页还没准备好")
	}
	// While the WebView is away on the LIVE page, API calls made from it
	// would be refused there, or cut off by the navigation: they wait.
	c.pageMu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			c.pageMu.Unlock()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	path := func(ctx context.Context) string {
		var p string
		if raw, err := w.Eval(ctx, "return location.pathname"); err == nil {
			_ = json.Unmarshal(raw, &p)
		}
		return p
	}
	// Load can come back while the old page is still up: wait for the one
	// wanted to be the one answering (Eval then waits for its SDK too).
	waitPath := func(ctx context.Context, live bool) string {
		p := ""
		for i := 0; i < 60; i++ {
			if p = path(ctx); p != "" && strings.HasPrefix(p, "/live") == live {
				return p
			}
			select {
			case <-ctx.Done():
				return p
			case <-time.After(250 * time.Millisecond):
			}
		}
		return p
	}
	back := ""
	if raw, err := w.Eval(ctx, "return location.href"); err == nil {
		_ = json.Unmarshal(raw, &back)
	}
	if u, err := url.Parse(back); err != nil || u.Host == "" || strings.HasPrefix(u.Path, "/live") {
		back = BaseURL + "/explore"
	}
	// The way back has its own time: a trip that used all of ctx must
	// still leave the WebView where API calls work.
	restoreBack := func() {
		bctx, bcancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer bcancel()
		if err := w.Load(bctx, back, false); err == nil {
			waitPath(bctx, false)
		}
	}
	if !c.preferDirectAnon {
		defer restoreBack()
	}
	if err := w.Load(ctx, tiktokLivePage, false); err != nil {
		return nil, err
	}
	if p := waitPath(ctx, true); !strings.HasPrefix(p, "/live") {
		return nil, fmt.Errorf("直播页没有打开（停在 %s），稍后再试", p)
	}
	args, _ := json.Marshal([]int64{maxTime, livePages})
	raw, err := w.Eval(ctx, "// __cdp_webcast_feed__\n"+fmt.Sprintf(liveFeedJS, args))
	if c.preferDirectAnon {
		unlocked = true
		go func() {
			defer c.pageMu.Unlock()
			restoreBack()
		}()
	}
	if err != nil {
		return nil, err
	}
	var res struct {
		Pages []string `json:"pages"`
		Why   string   `json:"why"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("回复看不懂：%w", err)
	}
	if res.Why != "" {
		return nil, errors.New(res.Why)
	}
	out := make([][]byte, 0, len(res.Pages))
	for _, p := range res.Pages {
		out = append(out, []byte(strings.TrimSpace(p)))
	}
	return out, nil
}

// ErrLiveList is a LIVE list that could not be fetched. Asking again gets
// the same error, not another trip to the LIVE page: the list stops there.
var ErrLiveList = errors.New("TikTok 直播列表没拿到")

// LiveRooms pages through currently broadcasting TikTok LIVE rooms, as the
// web app's LIVE page lists them, a trip to that page at a time.
func (c *Client) LiveRooms() dy.Pager[dy.Video] {
	maxTime := int64(0)
	seen := map[string]bool{}
	var failed error
	fail := func(err error) ([]dy.Video, bool, error) {
		failed = fmt.Errorf("%w：%w", ErrLiveList, err)
		return nil, false, failed
	}
	return pager(func() ([]dy.Video, bool, error) {
		if failed != nil {
			return nil, false, failed
		}
		pages, err := c.liveFeed(maxTime)
		if err != nil {
			return fail(err)
		}
		var out []dy.Video
		more := false
		for _, b := range pages {
			if err := checkTikTokStatus(b); err != nil {
				if len(out) > 0 {
					break
				}
				return fail(err)
			}
			var r struct {
				Data []struct {
					Data *ttLiveRoom `json:"data"`
					Room *ttLiveRoom `json:"room"`
				} `json:"data"`
				Extra struct {
					HasMore bool    `json:"has_more"`
					MaxTime flexInt `json:"max_time"`
				} `json:"extra"`
			}
			if err := json.Unmarshal(b, &r); err != nil {
				if len(out) > 0 {
					break
				}
				return fail(err)
			}
			rooms := make([]ttLiveRoom, 0, len(r.Data))
			for _, entry := range r.Data {
				switch {
				case entry.Data != nil:
					rooms = append(rooms, *entry.Data)
				case entry.Room != nil:
					rooms = append(rooms, *entry.Room)
				}
			}
			for _, v := range parseTikTokLiveRooms(rooms) {
				if !seen[v.ID] {
					seen[v.ID] = true
					out = append(out, v)
				}
			}
			next := int64(r.Extra.MaxTime)
			more = r.Extra.HasMore && next > 0 && next != maxTime
			if next > 0 {
				maxTime = next
			}
		}
		return out, more, nil
	})
}

// LiveRoom refreshes a single TikTok LIVE room's stream URLs by roomId or uniqueId.
func (c *Client) LiveRoom(_ context.Context, roomIDOrHandle string) (dy.Video, error) {
	q := "roomId=" + url.QueryEscape(roomIDOrHandle)
	if strings.Trim(roomIDOrHandle, "0123456789") != "" {
		q = "uniqueId=" + url.QueryEscape(roomIDOrHandle)
	}
	b, err := c.call(http.MethodGet, "/api/live/detail/", q, "")
	if err != nil {
		return dy.Video{}, err
	}
	if err := checkTikTokStatus(b); err != nil {
		return dy.Video{}, err
	}
	var r struct {
		LiveRoomInfo struct {
			RoomID  string `json:"roomId"`
			Status  int    `json:"status"`
			Title   string `json:"title"`
			LiveURL string `json:"liveUrl"`
			Cover   string `json:"coverUrl"`
			Owner   struct {
				UniqueID string `json:"uniqueId"`
				Nickname string `json:"nickname"`
				Avatar   string `json:"avatarThumb"`
				SecUID   string `json:"secUid"`
			} `json:"ownerInfo"`
			Stats struct {
				ViewerCount flexInt `json:"viewerCount"`
			} `json:"liveRoomStats"`
		} `json:"LiveRoomInfo"`
		Data *ttLiveRoom `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return dy.Video{}, err
	}
	if r.Data != nil {
		if r.Data.Status == 4 {
			return dy.Video{}, dy.ErrLiveEnded
		}
		if v, ok := parseTikTokLiveRoom(*r.Data); ok {
			return v, nil
		}
	}
	info := r.LiveRoomInfo
	if info.Status == 4 {
		return dy.Video{}, dy.ErrLiveEnded
	}
	hls := forceHTTPS(firstValidHTTPURL([]string{info.LiveURL}))
	if hls == "" {
		return dy.Video{}, dy.ErrLiveEnded
	}
	rm := ttLiveRoom{
		RoomID:    firstNonEmpty(info.RoomID, roomIDOrHandle),
		Title:     info.Title,
		Status:    info.Status,
		UserCount: info.Stats.ViewerCount,
		Cover:     ttImageURL{URLList: []string{info.Cover}},
		Owner: ttLiveOwner{
			SecUID:      info.Owner.SecUID,
			UniqueID:    info.Owner.UniqueID,
			Nickname:    info.Owner.Nickname,
			AvatarThumb: ttImageURL{URLList: []string{info.Owner.Avatar}},
		},
		StreamURL: ttLiveStreamURL{HLS: hls},
	}
	v, ok := parseTikTokLiveRoom(rm)
	if !ok {
		return dy.Video{}, dy.ErrLiveEnded
	}
	return v, nil
}
