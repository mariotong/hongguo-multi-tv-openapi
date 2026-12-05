package bili

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DynamicVideos fetches video updates from followed uploaders via
// /x/polymer/web-dynamic/v1/feed/all (requires login).
func (c *Client) DynamicVideos(ctx context.Context, offset string) (DynamicPage, error) {
	if err := c.requireLogin(); err != nil {
		return DynamicPage{}, err
	}
	params := map[string]string{
		"type":            "video",
		"timezone_offset": "-480",
	}
	if strings.TrimSpace(offset) != "" {
		params["offset"] = strings.TrimSpace(offset)
	}
	data, _, err := c.getAPI(ctx, "/x/polymer/web-dynamic/v1/feed/all", params, false, "https://t.bilibili.com/")
	if err != nil {
		return DynamicPage{}, err
	}
	type rawDynamicArchive struct {
		AID          flexInt64 `json:"aid"`
		BVID         string    `json:"bvid"`
		Title        string    `json:"title"`
		Cover        string    `json:"cover"`
		Desc         string    `json:"desc"`
		DurationText string    `json:"duration_text"`
		Stat         struct {
			Play    flexString `json:"play"`
			Danmaku flexString `json:"danmaku"`
		} `json:"stat"`
	}
	var payload struct {
		HasMore bool   `json:"has_more"`
		Offset  string `json:"offset"`
		Items   []struct {
			Type    string `json:"type"`
			Modules struct {
				Author struct {
					MID     flexInt64 `json:"mid"`
					Name    string    `json:"name"`
					Face    string    `json:"face"`
					PubTS   flexInt64 `json:"pub_ts"`
					PubTime string    `json:"pub_time"`
				} `json:"module_author"`
				Dynamic struct {
					Major struct {
						Archive   *rawDynamicArchive `json:"archive"`
						UGCSeason *rawDynamicArchive `json:"ugc_season"`
					} `json:"major"`
				} `json:"module_dynamic"`
			} `json:"modules"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return DynamicPage{}, err
	}
	out := make([]Video, 0, len(payload.Items))
	for _, it := range payload.Items {
		arc := it.Modules.Dynamic.Major.Archive
		if arc == nil {
			arc = it.Modules.Dynamic.Major.UGCSeason
		}
		if arc == nil || strings.TrimSpace(arc.BVID) == "" {
			continue
		}
		var pub time.Time
		if it.Modules.Author.PubTS > 0 {
			pub = time.Unix(int64(it.Modules.Author.PubTS), 0)
		}
		out = append(out, Video{
			AID:      int64(arc.AID),
			BVID:     strings.TrimSpace(arc.BVID),
			Title:    cleanHTMLText(arc.Title),
			Cover:    NormalizeImageURL(arc.Cover),
			Desc:     strings.TrimSpace(arc.Desc),
			Duration: parseClockDuration(arc.DurationText),
			PubDate:  pub,
			PubText:  strings.TrimSpace(it.Modules.Author.PubTime),
			Owner: Author{
				MID:    int64(it.Modules.Author.MID),
				Name:   strings.TrimSpace(it.Modules.Author.Name),
				Avatar: NormalizeImageURL(it.Modules.Author.Face),
			},
			Stat: Stat{
				View:    parseCNCount(string(arc.Stat.Play)),
				Danmaku: parseCNCount(string(arc.Stat.Danmaku)),
			},
		})
	}
	return DynamicPage{
		Items:      out,
		NextOffset: strings.TrimSpace(payload.Offset),
		HasMore:    payload.HasMore && payload.Offset != "" && payload.Offset != offset,
	}, nil
}

// History fetches cloud watch history via /x/web-interface/history/cursor
// (supporting both UGC archive videos and Bangumi/PGC episodes).
func (c *Client) History(ctx context.Context, cursor HistoryCursor) (HistoryPage, error) {
	if err := c.requireLogin(); err != nil {
		return HistoryPage{}, err
	}
	params := map[string]string{
		"ps": "20",
	}
	if cursor.Business != "" {
		params["business"] = cursor.Business
	}
	if cursor.Max > 0 {
		params["max"] = strconv.FormatInt(cursor.Max, 10)
	}
	if cursor.ViewAt > 0 {
		params["view_at"] = strconv.FormatInt(cursor.ViewAt, 10)
	}
	data, _, err := c.getAPI(ctx, "/x/web-interface/history/cursor", params, false, defaultReferer)
	if err != nil {
		return HistoryPage{}, err
	}
	var payload struct {
		Cursor struct {
			Max      flexInt64 `json:"max"`
			ViewAt   flexInt64 `json:"view_at"`
			Business string    `json:"business"`
			PS       flexInt64 `json:"ps"`
		} `json:"cursor"`
		List []struct {
			Title       string    `json:"title"`
			ShowTitle   string    `json:"show_title"`
			Cover       string    `json:"cover"`
			Kid         flexInt64 `json:"kid"`
			Duration    flexInt64 `json:"duration"`
			Progress    flexInt64 `json:"progress"`
			ViewAt      flexInt64 `json:"view_at"`
			AuthorName  string    `json:"author_name"`
			AuthorFace  string    `json:"author_face"`
			AuthorMID   flexInt64 `json:"author_mid"`
			TagName     string    `json:"tag_name"`
			Badge       string    `json:"badge"`
			HistoryInfo struct {
				OID      flexInt64 `json:"oid"`
				EPID     flexInt64 `json:"epid"`
				BVID     string    `json:"bvid"`
				CID      flexInt64 `json:"cid"`
				Part     string    `json:"part"`
				Business string    `json:"business"`
			} `json:"history"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return HistoryPage{}, err
	}
	items := make([]HistoryItem, 0, len(payload.List))
	for _, it := range payload.List {
		biz := strings.TrimSpace(it.HistoryInfo.Business)
		bvid := strings.TrimSpace(it.HistoryInfo.BVID)
		isPGC := biz == "pgc" && (it.HistoryInfo.EPID > 0 || it.HistoryInfo.OID > 0 || it.Kid > 0)
		if !isPGC && bvid == "" {
			continue
		}
		var prog time.Duration
		if it.Progress < 0 {
			prog = -time.Second // finished watching sentinel
		} else {
			prog = time.Duration(int64(it.Progress)) * time.Second
		}
		var viewAt time.Time
		if it.ViewAt > 0 {
			viewAt = time.Unix(int64(it.ViewAt), 0)
		}
		partTitle := strings.TrimSpace(it.HistoryInfo.Part)
		if partTitle == "" {
			partTitle = strings.TrimSpace(it.ShowTitle)
		}
		var seasonID, epID int64
		if isPGC {
			seasonID = int64(it.HistoryInfo.OID)
			if seasonID == 0 {
				seasonID = int64(it.Kid)
			}
			epID = int64(it.HistoryInfo.EPID)
			if bvid == "" {
				bvid = "ep" + strconv.FormatInt(epID, 10)
			}
		}
		ownerName := strings.TrimSpace(it.AuthorName)
		if ownerName == "" && isPGC {
			ownerName = strings.TrimSpace(it.Badge)
		}
		items = append(items, HistoryItem{
			Video: Video{
				AID:      int64(it.HistoryInfo.OID),
				BVID:     bvid,
				CID:      int64(it.HistoryInfo.CID),
				Title:    cleanHTMLText(it.Title),
				Cover:    NormalizeImageURL(it.Cover),
				Duration: time.Duration(int64(it.Duration)) * time.Second,
				TName:    strings.TrimSpace(it.TagName),
				Owner: Author{
					MID:    int64(it.AuthorMID),
					Name:   ownerName,
					Avatar: NormalizeImageURL(it.AuthorFace),
				},
			},
			Progress:  prog,
			ViewAt:    viewAt,
			PartTitle: partTitle,
			Business:  biz,
			SeasonID:  seasonID,
			EPID:      epID,
		})
	}
	next := HistoryCursor{
		Max:      int64(payload.Cursor.Max),
		ViewAt:   int64(payload.Cursor.ViewAt),
		Business: strings.TrimSpace(payload.Cursor.Business),
	}
	hasMore := len(payload.List) > 0 && (next.Max > 0 || next.ViewAt > 0) && next != cursor
	return HistoryPage{Items: items, Next: next, HasMore: hasMore}, nil
}

// FavResources fetches videos inside favorite folder folderID.
func (c *Client) FavResources(ctx context.Context, folderID int64, page int) ([]Video, bool, error) {
	if err := c.requireLogin(); err != nil {
		return nil, false, err
	}
	if folderID <= 0 {
		return nil, false, errors.New("bili: missing folder id")
	}
	if page < 1 {
		page = 1
	}
	params := map[string]string{
		"media_id": strconv.FormatInt(folderID, 10),
		"pn":       itoa(page),
		"ps":       "20",
		"platform": "web",
	}
	data, _, err := c.getAPI(ctx, "/x/v3/fav/resource/list", params, false, defaultReferer)
	if err != nil {
		return nil, false, err
	}
	var payload struct {
		HasMore bool `json:"has_more"`
		Medias  []struct {
			ID       flexInt64 `json:"id"`
			BVID     string    `json:"bvid"`
			Title    string    `json:"title"`
			Cover    string    `json:"cover"`
			Intro    string    `json:"intro"`
			Duration flexInt64 `json:"duration"`
			PubTime  flexInt64 `json:"pubtime"`
			Attr     flexInt64 `json:"attr"` // non-zero bit 0/9 indicates invalid/deleted video
			Upper    struct {
				MID  flexInt64 `json:"mid"`
				Name string    `json:"name"`
				Face string    `json:"face"`
			} `json:"upper"`
			CntInfo struct {
				Play    flexInt64 `json:"play"`
				Danmaku flexInt64 `json:"danmaku"`
				Collect flexInt64 `json:"collect"`
			} `json:"cnt_info"`
		} `json:"medias"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, err
	}
	out := make([]Video, 0, len(payload.Medias))
	for _, m := range payload.Medias {
		if m.BVID == "" || m.Title == "已失效视频" {
			continue
		}
		var pub time.Time
		if m.PubTime > 0 {
			pub = time.Unix(int64(m.PubTime), 0)
		}
		out = append(out, Video{
			AID:      int64(m.ID),
			BVID:     strings.TrimSpace(m.BVID),
			Title:    cleanHTMLText(m.Title),
			Cover:    NormalizeImageURL(m.Cover),
			Desc:     strings.TrimSpace(m.Intro),
			Duration: time.Duration(int64(m.Duration)) * time.Second,
			PubDate:  pub,
			Owner: Author{
				MID:    int64(m.Upper.MID),
				Name:   strings.TrimSpace(m.Upper.Name),
				Avatar: NormalizeImageURL(m.Upper.Face),
			},
			Stat: Stat{
				View:     int64(m.CntInfo.Play),
				Danmaku:  int64(m.CntInfo.Danmaku),
				Favorite: int64(m.CntInfo.Collect),
			},
		})
	}
	return out, payload.HasMore && len(out) > 0, nil
}

// WatchLater fetches the signed-in user's "稍后再看" queue (/x/v2/history/toview).
func (c *Client) WatchLater(ctx context.Context) ([]Video, error) {
	if err := c.requireLogin(); err != nil {
		return nil, err
	}
	data, _, err := c.getAPI(ctx, "/x/v2/history/toview", nil, false, defaultReferer)
	if err != nil {
		return nil, err
	}
	var payload struct {
		List []rawVideo `json:"list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	out := make([]Video, 0, len(payload.List))
	for _, it := range payload.List {
		v := it.toVideo()
		if v.BVID != "" {
			out = append(out, v)
		}
	}
	return out, nil
}

// AddWatchLater appends a video to the user's Watch Later list.
func (c *Client) AddWatchLater(ctx context.Context, bvid string) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	bvid = strings.TrimSpace(bvid)
	if bvid == "" {
		return errors.New("bili: empty bvid")
	}
	_, _, err := c.postAPI(ctx, "/x/v2/history/toview/add", url.Values{"bvid": {bvid}}, defaultReferer)
	return err
}

// RemoveWatchLater deletes a video from the user's Watch Later list.
func (c *Client) RemoveWatchLater(ctx context.Context, aid int64) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	if aid <= 0 {
		return errors.New("bili: invalid aid")
	}
	_, _, err := c.postAPI(ctx, "/x/v2/history/toview/del", url.Values{"aid": {strconv.FormatInt(aid, 10)}}, defaultReferer)
	return err
}

// SpaceProfile fetches an uploader's card, follower/like stats, and follow
// state via /x/web-interface/card (stable for both guests and signed-in users).
func (c *Client) SpaceProfile(ctx context.Context, mid int64) (SpaceProfile, error) {
	if mid <= 0 {
		return SpaceProfile{}, errors.New("bili: invalid uploader mid")
	}
	ref := "https://space.bilibili.com/" + strconv.FormatInt(mid, 10) + "/"
	var (
		wg        sync.WaitGroup
		cardData  json.RawMessage
		cardErr   error
		following bool
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		cardData, _, cardErr = c.getAPI(ctx, "/x/web-interface/card", map[string]string{
			"mid":   strconv.FormatInt(mid, 10),
			"photo": "true",
		}, false, ref)
	}()
	if c.LoggedIn() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := c.AuthorRelation(ctx, mid); err == nil {
				following = ok
			}
		}()
	}
	wg.Wait()
	if cardErr != nil {
		return SpaceProfile{}, cardErr
	}
	var payload struct {
		Card struct {
			MID       flexInt64 `json:"mid"`
			Name      string    `json:"name"`
			Face      string    `json:"face"`
			Sign      string    `json:"sign"`
			Attention flexInt64 `json:"attention"`
			Fans      flexInt64 `json:"fans"`
			LevelInfo struct {
				CurrentLevel flexInt64 `json:"current_level"`
			} `json:"level_info"`
			VIP struct {
				Status flexInt64 `json:"status"`
				Label  struct {
					Text string `json:"text"`
				} `json:"label"`
			} `json:"vip"`
			Official struct {
				Title string `json:"title"`
			} `json:"Official"`
		} `json:"card"`
		ArchiveCount flexInt64 `json:"archive_count"`
		Follower     flexInt64 `json:"follower"`
		LikeNum      flexInt64 `json:"like_num"`
		Following    bool      `json:"following"`
	}
	if err := json.Unmarshal(cardData, &payload); err != nil {
		return SpaceProfile{}, err
	}
	fans := int64(payload.Follower)
	if fans == 0 {
		fans = int64(payload.Card.Fans)
	}
	vipLabel := ""
	if payload.Card.VIP.Status == 1 {
		vipLabel = strings.TrimSpace(payload.Card.VIP.Label.Text)
	}
	return SpaceProfile{
		MID:          mid,
		Name:         strings.TrimSpace(payload.Card.Name),
		Avatar:       NormalizeImageURL(payload.Card.Face),
		Sign:         strings.TrimSpace(payload.Card.Sign),
		Level:        int(payload.Card.LevelInfo.CurrentLevel),
		VIPLabel:     vipLabel,
		Official:     strings.TrimSpace(payload.Card.Official.Title),
		Fans:         fans,
		Following:    int64(payload.Card.Attention),
		Likes:        int64(payload.LikeNum),
		ArchiveCount: int64(payload.ArchiveCount),
		IsFollowing:  following || payload.Following,
	}, nil
}

// SpaceVideos lists videos uploaded by mid via /x/space/wbi/arc/search.
// Because Bilibili frequently applies -412/-352 anti-bot limits on guest
// space archive requests, guest failures automatically fall back to public
// seasons_series + search results filtered by mid (guestFallback=true).
func (c *Client) SpaceVideos(ctx context.Context, mid int64, page int, order, fallbackAuthor string) ([]Video, bool, bool, error) {
	if mid <= 0 {
		return nil, false, false, errors.New("bili: invalid mid")
	}
	if page < 1 {
		page = 1
	}
	if order != "click" && order != "stow" {
		order = "pubdate"
	}
	ref := "https://space.bilibili.com/" + strconv.FormatInt(mid, 10) + "/"
	params := map[string]string{
		"mid":          strconv.FormatInt(mid, 10),
		"ps":           "20",
		"pn":           itoa(page),
		"order":        order,
		"tid":          "0",
		"platform":     "web",
		"web_location": "1550101",
	}
	data, code, err := c.getAPI(ctx, "/x/space/wbi/arc/search", params, true, ref)
	if err == nil {
		var payload struct {
			List struct {
				VList []struct {
					AID         flexInt64 `json:"aid"`
					BVID        string    `json:"bvid"`
					Title       string    `json:"title"`
					Pic         string    `json:"pic"`
					Author      string    `json:"author"`
					MID         flexInt64 `json:"mid"`
					Length      string    `json:"length"`
					Created     flexInt64 `json:"created"`
					Play        flexInt64 `json:"play"` // Bilibili returns "--" for charging/new videos
					VideoReview flexInt64 `json:"video_review"`
					Comment     flexInt64 `json:"comment"`
					Description string    `json:"description"`
				} `json:"vlist"`
			} `json:"list"`
			Page struct {
				PN    flexInt64 `json:"pn"`
				PS    flexInt64 `json:"ps"`
				Count flexInt64 `json:"count"`
			} `json:"page"`
		}
		if uerr := json.Unmarshal(data, &payload); uerr != nil {
			return nil, false, false, uerr
		}
		out := make([]Video, 0, len(payload.List.VList))
		for _, it := range payload.List.VList {
			if it.BVID == "" {
				continue
			}
			var pub time.Time
			if it.Created > 0 {
				pub = time.Unix(int64(it.Created), 0)
			}
			out = append(out, Video{
				AID:      int64(it.AID),
				BVID:     strings.TrimSpace(it.BVID),
				Title:    cleanHTMLText(it.Title),
				Cover:    NormalizeImageURL(it.Pic),
				Duration: parseClockDuration(it.Length),
				PubDate:  pub,
				Desc:     strings.TrimSpace(it.Description),
				Owner: Author{
					MID:  mid,
					Name: strings.TrimSpace(it.Author),
				},
				Stat: Stat{
					View:    int64(it.Play),
					Danmaku: int64(it.VideoReview),
					Reply:   int64(it.Comment),
				},
			})
		}
		hasMore := page*max(1, int(payload.Page.PS)) < int(payload.Page.Count) && len(out) > 0
		return out, hasMore, false, nil
	}

	// Guest anti-bot fallback when /x/space/wbi/arc/search returns -412 / -352.
	if !c.LoggedIn() && (code == riskCodeRateLimit || code == riskCodeBlocked || code == riskCodeForbidden) {
		items := c.spaceVideosGuestFallback(ctx, mid, page, fallbackAuthor, ref)
		return items, false, true, nil
	}
	return nil, false, false, err
}

func (c *Client) spaceVideosGuestFallback(ctx context.Context, mid int64, page int, authorName, ref string) []Video {
	if page > 1 {
		return nil
	}
	seen := map[string]bool{}
	var out []Video
	add := func(v Video) {
		if v.BVID == "" || seen[v.BVID] {
			return
		}
		seen[v.BVID] = true
		out = append(out, v)
	}

	// 1. Pinned / masterpiece video.
	if d, _, err := c.getAPI(ctx, "/x/space/top/arc", map[string]string{"vmid": strconv.FormatInt(mid, 10)}, false, ref); err == nil {
		var rv rawVideo
		if json.Unmarshal(d, &rv) == nil {
			add(rv.toVideo())
		}
	}

	// 2. Public seasons & series collections on the UP's homepage.
	if d, _, err := c.getAPI(ctx, "/x/polymer/web-space/home/seasons_series", map[string]string{
		"mid": strconv.FormatInt(mid, 10), "page_num": "1", "page_size": "20",
	}, false, ref); err == nil {
		var payload struct {
			ItemsLists struct {
				SeasonsList []struct {
					Archives []struct {
						AID      int64  `json:"aid"`
						BVID     string `json:"bvid"`
						Title    string `json:"title"`
						Pic      string `json:"pic"`
						Duration int64  `json:"duration"`
						PubDate  int64  `json:"pubdate"`
						Stat     struct {
							View int64 `json:"view"`
						} `json:"stat"`
					} `json:"archives"`
				} `json:"seasons_list"`
				SeriesList []struct {
					Archives []struct {
						AID      int64  `json:"aid"`
						BVID     string `json:"bvid"`
						Title    string `json:"title"`
						Pic      string `json:"pic"`
						Duration int64  `json:"duration"`
						PubDate  int64  `json:"pubdate"`
						Stat     struct {
							View int64 `json:"view"`
						} `json:"stat"`
					} `json:"archives"`
				} `json:"series_list"`
			} `json:"items_lists"`
		}
		if json.Unmarshal(d, &payload) == nil {
			for _, s := range payload.ItemsLists.SeasonsList {
				for _, a := range s.Archives {
					add(Video{
						AID: a.AID, BVID: a.BVID, Title: cleanHTMLText(a.Title),
						Cover: NormalizeImageURL(a.Pic), Duration: time.Duration(a.Duration) * time.Second,
						PubDate: time.Unix(a.PubDate, 0), Owner: Author{MID: mid, Name: authorName},
						Stat: Stat{View: a.Stat.View},
					})
				}
			}
			for _, s := range payload.ItemsLists.SeriesList {
				for _, a := range s.Archives {
					add(Video{
						AID: a.AID, BVID: a.BVID, Title: cleanHTMLText(a.Title),
						Cover: NormalizeImageURL(a.Pic), Duration: time.Duration(a.Duration) * time.Second,
						PubDate: time.Unix(a.PubDate, 0), Owner: Author{MID: mid, Name: authorName},
						Stat: Stat{View: a.Stat.View},
					})
				}
			}
		}
	}

	// 3. Supplement with video search filtered strictly to Owner.MID == mid.
	if strings.TrimSpace(authorName) != "" && len(out) < 12 {
		if sr, _, err := c.Search(ctx, authorName, 1); err == nil {
			for _, v := range sr {
				if v.Owner.MID == mid {
					add(v)
				}
			}
		}
	}
	return out
}

// SearchUsers searches Bilibili uploaders via search_type=bili_user.
func (c *Client) SearchUsers(ctx context.Context, keyword string, page int) ([]SearchUser, bool, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, false, nil
	}
	if page < 1 {
		page = 1
	}
	params := map[string]string{
		"search_type": "bili_user",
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
			MID    flexInt64 `json:"mid"`
			Uname  string    `json:"uname"`
			UPic   string    `json:"upic"`
			USign  string    `json:"usign"`
			Fans   flexInt64 `json:"fans"`
			Videos flexInt64 `json:"videos"`
			Level  flexInt64 `json:"level"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, err
	}
	out := make([]SearchUser, 0, len(payload.Result))
	for _, u := range payload.Result {
		if u.MID <= 0 {
			continue
		}
		out = append(out, SearchUser{
			MID:    int64(u.MID),
			Name:   cleanHTMLText(u.Uname),
			Avatar: NormalizeImageURL(u.UPic),
			Sign:   strings.TrimSpace(u.USign),
			Fans:   int64(u.Fans),
			Videos: int64(u.Videos),
			Level:  int(u.Level),
		})
	}
	return out, len(out) > 0 && (payload.NumPages == 0 || page < int(payload.NumPages)), nil
}

// parseCNCount converts Bilibili dynamic stat strings like "12.3万" or "456" to int64.
func parseCNCount(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" {
		return 0
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "亿"):
		mult = 1e8
		s = strings.TrimSuffix(s, "亿")
	case strings.HasSuffix(s, "万"):
		mult = 1e4
		s = strings.TrimSuffix(s, "万")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return int64(v * mult)
}
