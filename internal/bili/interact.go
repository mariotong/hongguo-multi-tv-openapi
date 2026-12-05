package bili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errNotLoggedIn = errors.New("请先扫码登录 B 站账号")

func (c *Client) requireLogin() error {
	if !c.LoggedIn() {
		return errNotLoggedIn
	}
	return nil
}

// VideoRelation queries the signed-in user's like, coin, and favorite status
// for bvid concurrently.
func (c *Client) VideoRelation(ctx context.Context, bvid string) (VideoRelation, error) {
	if !c.LoggedIn() || strings.TrimSpace(bvid) == "" {
		return VideoRelation{}, nil
	}
	ref := "https://www.bilibili.com/video/" + bvid + "/"
	var (
		wg  sync.WaitGroup
		rel VideoRelation
		mu  sync.Mutex
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		data, _, err := c.getAPI(ctx, "/x/web-interface/archive/has/like", map[string]string{"bvid": bvid}, false, ref)
		if err == nil {
			var v int
			if json.Unmarshal(data, &v) == nil && v == 1 {
				mu.Lock()
				rel.Liked = true
				mu.Unlock()
			}
		}
	}()
	go func() {
		defer wg.Done()
		data, _, err := c.getAPI(ctx, "/x/web-interface/archive/coins", map[string]string{"bvid": bvid}, false, ref)
		if err == nil {
			var v struct {
				Multiply int `json:"multiply"`
			}
			if json.Unmarshal(data, &v) == nil {
				mu.Lock()
				rel.Coins = v.Multiply
				mu.Unlock()
			}
		}
	}()
	go func() {
		defer wg.Done()
		data, _, err := c.getAPI(ctx, "/x/v2/fav/video/favoured", map[string]string{"aid": bvid}, false, ref)
		if err == nil {
			var v struct {
				Favoured bool `json:"favoured"`
			}
			if json.Unmarshal(data, &v) == nil {
				mu.Lock()
				rel.Favorited = v.Favoured
				mu.Unlock()
			}
		}
	}()
	wg.Wait()
	return rel, nil
}

// AuthorRelation reports whether the signed-in user follows uploader mid.
func (c *Client) AuthorRelation(ctx context.Context, mid int64) (bool, error) {
	if !c.LoggedIn() || mid <= 0 {
		return false, nil
	}
	data, _, err := c.getAPI(ctx, "/x/relation", map[string]string{"fid": strconv.FormatInt(mid, 10)}, false, defaultReferer)
	if err != nil {
		return false, err
	}
	var payload struct {
		Attribute int `json:"attribute"` // 2 = following, 6 = mutual
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return false, err
	}
	return payload.Attribute == 2 || payload.Attribute == 6, nil
}

// LikeVideo likes (like=true) or unlikes (like=false) a video.
func (c *Client) LikeVideo(ctx context.Context, bvid string, like bool) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	act := "2"
	if like {
		act = "1"
	}
	form := url.Values{
		"bvid": {strings.TrimSpace(bvid)},
		"like": {act},
	}
	ref := "https://www.bilibili.com/video/" + strings.TrimSpace(bvid) + "/"
	_, code, err := c.postAPI(ctx, "/x/web-interface/archive/like", form, ref)
	if code == 65006 && like {
		return nil // already liked
	}
	return err
}

// CoinVideo adds 1 or 2 coins to a video, optionally also liking it.
func (c *Client) CoinVideo(ctx context.Context, bvid string, count int, alsoLike bool) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	if count != 1 && count != 2 {
		count = 1
	}
	selLike := "0"
	if alsoLike {
		selLike = "1"
	}
	form := url.Values{
		"bvid":        {strings.TrimSpace(bvid)},
		"multiply":    {itoa(count)},
		"select_like": {selLike},
	}
	ref := "https://www.bilibili.com/video/" + strings.TrimSpace(bvid) + "/"
	_, _, err := c.postAPI(ctx, "/x/web-interface/coin/add", form, ref)
	return err
}

// TripleVideo performs Bilibili's one-click like + 2 coins + default favorite.
func (c *Client) TripleVideo(ctx context.Context, bvid string) (VideoRelation, error) {
	if err := c.requireLogin(); err != nil {
		return VideoRelation{}, err
	}
	form := url.Values{"bvid": {strings.TrimSpace(bvid)}}
	ref := "https://www.bilibili.com/video/" + strings.TrimSpace(bvid) + "/"
	data, _, err := c.postAPI(ctx, "/x/web-interface/archive/like/triple", form, ref)
	if err != nil {
		return VideoRelation{}, err
	}
	var payload struct {
		Like     bool `json:"like"`
		Coin     bool `json:"coin"`
		Fav      bool `json:"fav"`
		Multiply int  `json:"multiply"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return VideoRelation{}, err
	}
	coins := payload.Multiply
	if coins == 0 && payload.Coin {
		coins = 2
	}
	return VideoRelation{
		Liked:     payload.Like,
		Coins:     coins,
		Favorited: payload.Fav,
	}, nil
}

// FavFolders lists the signed-in user's favorite folders and marks which ones
// already contain video aid.
func (c *Client) FavFolders(ctx context.Context, aid int64) ([]FavFolder, error) {
	if err := c.requireLogin(); err != nil {
		return nil, err
	}
	mid := c.CurrentAccount().MID
	if mid <= 0 {
		acc, ok, err := c.NavAccount(ctx)
		if err != nil {
			return nil, err
		}
		if !ok || acc.MID <= 0 {
			return nil, errNotLoggedIn
		}
		mid = acc.MID
	}
	params := map[string]string{
		"up_mid": strconv.FormatInt(mid, 10),
		"type":   "2",
	}
	if aid > 0 {
		params["rid"] = strconv.FormatInt(aid, 10)
	}
	data, _, err := c.getAPI(ctx, "/x/v3/fav/folder/created/list-all", params, false, defaultReferer)
	if err != nil {
		return nil, err
	}
	var payload struct {
		List []struct {
			ID         int64  `json:"id"`
			Title      string `json:"title"`
			MediaCount int    `json:"media_count"`
			FavState   int    `json:"fav_state"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	out := make([]FavFolder, 0, len(payload.List))
	for _, f := range payload.List {
		out = append(out, FavFolder{
			ID:       f.ID,
			Title:    strings.TrimSpace(f.Title),
			Count:    f.MediaCount,
			Contains: f.FavState == 1,
		})
	}
	return out, nil
}

// FavoriteVideo adds/removes video aid across the specified favorite folder IDs.
func (c *Client) FavoriteVideo(ctx context.Context, aid int64, addIDs, delIDs []int64) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	if aid <= 0 {
		return errors.New("bili: missing video aid")
	}
	joinIDs := func(ids []int64) string {
		parts := make([]string, 0, len(ids))
		for _, id := range ids {
			if id > 0 {
				parts = append(parts, strconv.FormatInt(id, 10))
			}
		}
		return strings.Join(parts, ",")
	}
	form := url.Values{
		"rid":           {strconv.FormatInt(aid, 10)},
		"type":          {"2"},
		"add_media_ids": {joinIDs(addIDs)},
		"del_media_ids": {joinIDs(delIDs)},
	}
	_, _, err := c.postAPI(ctx, "/x/v3/fav/resource/deal", form, defaultReferer)
	return err
}

// FollowAuthor follows (follow=true) or unfollows (follow=false) an uploader.
func (c *Client) FollowAuthor(ctx context.Context, mid int64, follow bool) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	if mid <= 0 {
		return errors.New("bili: missing uploader mid")
	}
	act := "2"
	if follow {
		act = "1"
	}
	form := url.Values{
		"fid":    {strconv.FormatInt(mid, 10)},
		"act":    {act},
		"re_src": {"11"},
	}
	_, _, err := c.postAPI(ctx, "/x/relation/modify", form, defaultReferer)
	return err
}

// PostComment publishes a top-level video comment (rootRPID==0) or reply.
func (c *Client) PostComment(ctx context.Context, aid, rootRPID, parentRPID int64, message string) (Comment, error) {
	if err := c.requireLogin(); err != nil {
		return Comment{}, err
	}
	message = strings.TrimSpace(message)
	if aid <= 0 || message == "" {
		return Comment{}, errors.New("bili: 评论内容不能为空")
	}
	form := url.Values{
		"type":    {"1"},
		"oid":     {strconv.FormatInt(aid, 10)},
		"message": {message},
		"plat":    {"1"},
	}
	if rootRPID > 0 {
		form.Set("root", strconv.FormatInt(rootRPID, 10))
		if parentRPID <= 0 {
			parentRPID = rootRPID
		}
		form.Set("parent", strconv.FormatInt(parentRPID, 10))
	}
	data, _, err := c.postAPI(ctx, "/x/v2/reply/add", form, defaultReferer)
	if err != nil {
		return Comment{}, err
	}
	var payload struct {
		RPID  int64    `json:"rpid"`
		Reply rawReply `json:"reply"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return Comment{}, err
	}
	cm := payload.Reply.toComment()
	if cm.RPID == 0 {
		cm.RPID = payload.RPID
	}
	if cm.Content == "" {
		cm.Content = message
	}
	if cm.Author == "" {
		acc := c.CurrentAccount()
		cm.Author = acc.Name
		cm.Avatar = acc.Avatar
		cm.MID = acc.MID
	}
	if cm.Created.IsZero() {
		cm.Created = c.now()
	}
	return cm, nil
}

// LikeComment likes or unlikes comment rpid on video aid.
func (c *Client) LikeComment(ctx context.Context, aid, rpid int64, like bool) error {
	if err := c.requireLogin(); err != nil {
		return err
	}
	if aid <= 0 || rpid <= 0 {
		return errors.New("bili: invalid comment id")
	}
	act := "0"
	if like {
		act = "1"
	}
	form := url.Values{
		"type":   {"1"},
		"oid":    {strconv.FormatInt(aid, 10)},
		"rpid":   {strconv.FormatInt(rpid, 10)},
		"action": {act},
	}
	_, _, err := c.postAPI(ctx, "/x/v2/reply/action", form, defaultReferer)
	return err
}

// SendDanmaku posts a bullet comment onto video (aid, cid) at timestamp at.
func (c *Client) SendDanmaku(ctx context.Context, aid, cid int64, at time.Duration, text string, color uint32, mode int) (int64, error) {
	if err := c.requireLogin(); err != nil {
		return 0, err
	}
	text = strings.TrimSpace(text)
	if cid <= 0 || text == "" {
		return 0, errors.New("bili: 弹幕内容不能为空")
	}
	if mode != 1 && mode != 4 && mode != 5 {
		mode = 1
	}
	if color == 0 {
		color = 0xFFFFFF
	}
	progMS := max(int64(0), at.Milliseconds())
	form := url.Values{
		"type":     {"1"},
		"oid":      {strconv.FormatInt(cid, 10)},
		"msg":      {text},
		"progress": {strconv.FormatInt(progMS, 10)},
		"color":    {strconv.FormatUint(uint64(color&0xFFFFFF), 10)},
		"fontsize": {"25"},
		"pool":     {"0"},
		"mode":     {itoa(mode)},
		"rnd":      {fmt.Sprintf("%d", c.now().UnixMicro())},
		"plat":     {"1"},
	}
	if aid > 0 {
		form.Set("aid", strconv.FormatInt(aid, 10))
	}
	data, _, err := c.postAPI(ctx, "/x/v2/dm/post", form, defaultReferer)
	if err != nil {
		return 0, err
	}
	var payload struct {
		DMID int64 `json:"dmid"`
	}
	_ = json.Unmarshal(data, &payload)
	return payload.DMID, nil
}

// ReportProgress syncs watch progress to Bilibili cloud history.
func (c *Client) ReportProgress(ctx context.Context, aid, cid int64, progress time.Duration) error {
	if !c.LoggedIn() || aid <= 0 || cid <= 0 {
		return nil
	}
	sec := max(int64(0), int64(progress/time.Second))
	form := url.Values{
		"aid":      {strconv.FormatInt(aid, 10)},
		"cid":      {strconv.FormatInt(cid, 10)},
		"progress": {strconv.FormatInt(sec, 10)},
	}
	_, _, err := c.postAPI(ctx, "/x/v2/history/report", form, defaultReferer)
	return err
}
