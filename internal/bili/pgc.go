package bili

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PGCIndex fetches Bilibili's Bangumi / Guochuang / Documentary / Movie / TV
// season catalog (/pgc/season/index/result).
func (c *Client) PGCIndex(ctx context.Context, seasonType int, page int) ([]PGCSeason, bool, error) {
	if seasonType <= 0 {
		seasonType = 1
	}
	if page < 1 {
		page = 1
	}
	params := map[string]string{
		"season_type": itoa(seasonType),
		"type":        "1",
		"pagesize":    "20",
		"page":        itoa(page),
	}
	data, _, err := c.getAPI(ctx, "/pgc/season/index/result", params, false, defaultReferer)
	if err != nil {
		return nil, false, err
	}
	var payload struct {
		HasNext flexInt64 `json:"has_next"`
		List    []struct {
			SeasonID  flexInt64  `json:"season_id"`
			MediaID   flexInt64  `json:"media_id"`
			Title     string     `json:"title"`
			Cover     string     `json:"cover"`
			Badge     string     `json:"badge"`
			IndexShow string     `json:"index_show"`
			Score     flexString `json:"score"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, err
	}
	out := make([]PGCSeason, 0, len(payload.List))
	for _, it := range payload.List {
		if it.SeasonID <= 0 {
			continue
		}
		out = append(out, PGCSeason{
			SeasonID:  int64(it.SeasonID),
			MediaID:   int64(it.MediaID),
			Title:     cleanHTMLText(it.Title),
			Cover:     NormalizeImageURL(it.Cover),
			Badge:     strings.TrimSpace(it.Badge),
			IndexShow: strings.TrimSpace(it.IndexShow),
			Score:     strings.TrimSpace(string(it.Score)),
		})
	}
	return out, payload.HasNext == 1 && len(out) > 0, nil
}

// SearchPGC concurrently searches both media_bangumi (anime/guochuang) and
// media_ft (movies/documentaries/TV) and merges results deduplicated by SeasonID.
func (c *Client) SearchPGC(ctx context.Context, keyword string, page int) ([]PGCSeason, bool, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, false, nil
	}
	if page < 1 {
		page = 1
	}

	searchOne := func(st string) ([]PGCSeason, bool, error) {
		params := map[string]string{
			"search_type": st,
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
				SeasonID       flexInt64 `json:"season_id"`
				MediaID        flexInt64 `json:"media_id"`
				Title          string    `json:"title"`
				Cover          string    `json:"cover"`
				IndexShow      string    `json:"index_show"`
				SeasonTypeName string    `json:"season_type_name"`
				Areas          string    `json:"areas"`
				Desc           string    `json:"desc"`
				MediaScore     *struct {
					Score float64 `json:"score"`
				} `json:"media_score"`
			} `json:"result"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, false, err
		}
		items := make([]PGCSeason, 0, len(payload.Result))
		for _, r := range payload.Result {
			if r.SeasonID <= 0 {
				continue
			}
			score := ""
			if r.MediaScore != nil && r.MediaScore.Score > 0 {
				score = strconv.FormatFloat(r.MediaScore.Score, 'f', 1, 64)
			}
			items = append(items, PGCSeason{
				SeasonID:   int64(r.SeasonID),
				MediaID:    int64(r.MediaID),
				Title:      cleanHTMLText(r.Title),
				Cover:      NormalizeImageURL(r.Cover),
				IndexShow:  strings.TrimSpace(r.IndexShow),
				SeasonType: strings.TrimSpace(r.SeasonTypeName),
				Areas:      strings.TrimSpace(r.Areas),
				Evaluate:   strings.TrimSpace(r.Desc),
				Score:      score,
			})
		}
		return items, len(items) > 0 && page < int(payload.NumPages), nil
	}

	var (
		wg            sync.WaitGroup
		bgItems, ftItems []PGCSeason
		bgMore, ftMore   bool
		bgErr, ftErr     error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		bgItems, bgMore, bgErr = searchOne("media_bangumi")
	}()
	go func() {
		defer wg.Done()
		ftItems, ftMore, ftErr = searchOne("media_ft")
	}()
	wg.Wait()

	if bgErr != nil && ftErr != nil {
		return nil, false, bgErr
	}
	seen := map[int64]bool{}
	merged := make([]PGCSeason, 0, len(bgItems)+len(ftItems))
	for _, list := range [][]PGCSeason{bgItems, ftItems} {
		for _, it := range list {
			if seen[it.SeasonID] {
				continue
			}
			seen[it.SeasonID] = true
			merged = append(merged, it)
		}
	}
	return merged, bgMore || ftMore, nil
}

// PGCSeasonDetail fetches full PGC season metadata and episode list via
// /pgc/view/web/season (accepting either seasonID or epID).
func (c *Client) PGCSeasonDetail(ctx context.Context, seasonID, epID int64) (PGCSeason, error) {
	params := map[string]string{}
	if seasonID > 0 {
		params["season_id"] = strconv.FormatInt(seasonID, 10)
	} else if epID > 0 {
		params["ep_id"] = strconv.FormatInt(epID, 10)
	} else {
		return PGCSeason{}, errors.New("bili: missing season_id or ep_id")
	}

	cookie := c.cookieHeader(ctx)
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := c.doRawJSON(ctx, c.baseURL+"/pgc/view/web/season", params, defaultReferer, cookie, &env); err != nil {
		return PGCSeason{}, err
	}
	if env.Code != 0 {
		return PGCSeason{}, &apiError{Code: env.Code, Message: env.Message}
	}

	type rawPGCEpisode struct {
		ID        flexInt64 `json:"id"`
		AID       flexInt64 `json:"aid"`
		CID       flexInt64 `json:"cid"`
		BVID      string    `json:"bvid"`
		Title     string    `json:"title"`
		LongTitle string    `json:"long_title"`
		Cover     string    `json:"cover"`
		Badge     string    `json:"badge"`
		Duration  flexInt64 `json:"duration"` // ms
	}
	var res struct {
		SeasonID flexInt64 `json:"season_id"`
		MediaID  flexInt64 `json:"media_id"`
		Title    string    `json:"title"`
		Cover    string    `json:"cover"`
		Evaluate string    `json:"evaluate"`
		NewEp    struct {
			Desc string `json:"desc"`
		} `json:"new_ep"`
		Rating *struct {
			Score float64 `json:"score"`
		} `json:"rating"`
		Areas []struct {
			Name string `json:"name"`
		} `json:"areas"`
		Episodes []rawPGCEpisode `json:"episodes"`
		Section  []struct {
			Title    string          `json:"title"`
			Episodes []rawPGCEpisode `json:"episodes"`
		} `json:"section"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return PGCSeason{}, err
	}
	var areaNames []string
	for _, a := range res.Areas {
		if s := strings.TrimSpace(a.Name); s != "" {
			areaNames = append(areaNames, s)
		}
	}
	score := ""
	if res.Rating != nil && res.Rating.Score > 0 {
		score = strconv.FormatFloat(res.Rating.Score, 'f', 1, 64)
	}
	season := PGCSeason{
		SeasonID:  int64(res.SeasonID),
		MediaID:   int64(res.MediaID),
		Title:     cleanHTMLText(res.Title),
		Cover:     NormalizeImageURL(res.Cover),
		IndexShow: strings.TrimSpace(res.NewEp.Desc),
		Evaluate:  strings.TrimSpace(res.Evaluate),
		Score:     score,
		Areas:     strings.Join(areaNames, " / "),
	}
	rawEps := res.Episodes
	if len(rawEps) == 0 {
		for _, sec := range res.Section {
			if len(sec.Episodes) > 0 {
				rawEps = sec.Episodes
				break
			}
		}
	}
	for _, ep := range rawEps {
		if ep.ID <= 0 || ep.CID <= 0 {
			continue
		}
		dur := time.Duration(int64(ep.Duration)) * time.Millisecond
		season.Episodes = append(season.Episodes, PGCEpisode{
			EPID:      int64(ep.ID),
			AID:       int64(ep.AID),
			CID:       int64(ep.CID),
			BVID:      strings.TrimSpace(ep.BVID),
			Title:     strings.TrimSpace(ep.Title),
			LongTitle: strings.TrimSpace(ep.LongTitle),
			Cover:     NormalizeImageURL(ep.Cover),
			Badge:     strings.TrimSpace(ep.Badge),
			Duration:  dur,
		})
	}
	return season, nil
}

// PGCPlayURL resolves playable DASH or durl media streams for a Bangumi / PGC
// episode using /pgc/player/web/v2/playurl (normal user credentials only;
// respects Bilibili's VIP / region authorization).
func (c *Client) PGCPlayURL(ctx context.Context, epID, cid int64, qn int) (Playback, error) {
	if epID <= 0 || cid <= 0 {
		return Playback{}, errors.New("bili: missing ep_id or cid")
	}
	loggedIn := c.LoggedIn()
	wantDASH := loggedIn || qn == -1
	reqQN := qn
	if reqQN <= 0 {
		if wantDASH {
			reqQN = 120
		} else {
			reqQN = 64
		}
	}
	fnval := "1"
	if wantDASH {
		fnval = "4048"
	}
	ref := "https://www.bilibili.com/bangumi/play/ep" + strconv.FormatInt(epID, 10)
	params := map[string]string{
		"ep_id": strconv.FormatInt(epID, 10),
		"cid":   strconv.FormatInt(cid, 10),
		"qn":    itoa(reqQN),
		"fnval": fnval,
		"fnver": "0",
		"fourk": "1",
	}

	cookie := c.cookieHeader(ctx)
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := c.doRawJSON(ctx, c.baseURL+"/pgc/player/web/v2/playurl", params, ref, cookie, &env); err != nil {
		return Playback{}, err
	}
	if env.Code != 0 {
		return Playback{}, &apiError{Code: env.Code, Message: env.Message}
	}

	// /pgc/player/web/v2/playurl wraps stream info inside result.video_info.
	var wrapper struct {
		VideoInfo json.RawMessage `json:"video_info"`
	}
	streamData := env.Result
	if json.Unmarshal(env.Result, &wrapper) == nil && len(wrapper.VideoInfo) > 2 && string(wrapper.VideoInfo) != "null" {
		streamData = wrapper.VideoInfo
	}
	return c.parsePlayURLPayload(streamData, "ep"+strconv.FormatInt(epID, 10), cid, qn, ref, loggedIn)
}
