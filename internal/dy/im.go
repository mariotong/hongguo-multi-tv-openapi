package dy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Direct messages come from imapi.douyin.com as protobuf, the cookies their
// only credential: a request is the IM SDK's envelope around a body keyed by
// its command, and so is the reply. The schema is not published; the field
// numbers here are read off the web page's own requests (2026-11-16).

// pb appends protobuf fields to a buffer: varints, and strings or messages.
type pb []byte

func (b pb) varint(v uint64) pb {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func (b pb) uint(field int, v uint64) pb { return b.varint(uint64(field) << 3).varint(v) }

func (b pb) bytes(field int, v []byte) pb {
	return append(b.varint(uint64(field)<<3|2).varint(uint64(len(v))), v...)
}

func (b pb) str(field int, v string) pb { return b.bytes(field, []byte(v)) }

// field is a decoded protobuf field: a varint's value, or a length-delimited
// field's bytes, a string or a message.
type field struct {
	n   int
	v   uint64
	raw []byte
}

// fields decodes one protobuf message's fields, in order.
func fields(b []byte) ([]field, error) {
	var out []field
	for len(b) > 0 {
		k, n := uvarint(b)
		if n == 0 {
			return nil, errors.New("dy: bad protobuf key")
		}
		b = b[n:]
		f := field{n: int(k >> 3)}
		switch k & 7 {
		case 0:
			if f.v, n = uvarint(b); n == 0 {
				return nil, errors.New("dy: bad protobuf varint")
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[4:]
		case 2:
			l, n := uvarint(b)
			if n == 0 || uint64(len(b)-n) < l {
				return nil, io.ErrUnexpectedEOF
			}
			f.raw, b = b[n:n+int(l)], b[n+int(l):]
		default:
			return nil, fmt.Errorf("dy: protobuf wire type %d", k&7)
		}
		out = append(out, f)
	}
	return out, nil
}

func uvarint(b []byte) (uint64, int) {
	var x uint64
	for i, c := range b {
		if i == 10 {
			return 0, 0
		}
		x |= uint64(c&0x7f) << (7 * i)
		if c < 0x80 {
			return x, i + 1
		}
	}
	return 0, 0
}

// imCall sends the IM command cmd with its body, a message, and returns the
// reply's body for it.
func (c *Client) imCall(path string, cmd int, body pb) ([]byte, error) {
	req := pb(nil).uint(1, uint64(cmd)).uint(2, uint64(10000+c.imSeq.Add(1))).str(3, "0.1.8").str(4, "").
		uint(5, 3).uint(6, 1).str(7, "0d50935:feat/pc-im-group").bytes(8, pb(nil).bytes(cmd, body)).
		str(9, "0").str(11, "douyin_pc").str(14, "360000")
	for _, kv := range [][2]string{{"session_aid", "6383"}, {"session_did", "0"}, {"app_name", "douyin_pc"},
		{"priority_region", "cn"}, {"user_agent", ua}, {"cookie_enabled", "true"},
		{"browser_language", "zh-CN"}, {"browser_platform", "MacIntel"}} {
		req = req.bytes(15, pb(nil).str(1, kv[0]).str(2, kv[1]))
	}
	req = req.uint(18, 1).str(21, "douyin_web").str(22, "web_sdk")

	hr, err := http.NewRequest("POST", "https://imapi.douyin.com"+path, bytes.NewReader(req))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/x-protobuf")
	hr.Header.Set("Accept", "application/x-protobuf")
	hr.Header.Set("User-Agent", ua)
	hr.Header.Set("Referer", "https://www.douyin.com/")
	hr.Header.Set("Cookie", c.cookies().cookie)
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("dy: %s %s", path, resp.Status)
	}
	fs, err := fields(b)
	if err != nil {
		return nil, fmt.Errorf("dy: %s: %w", path, err)
	}
	var status uint64
	var msg string
	for _, f := range fs {
		switch f.n {
		case 3:
			status = f.v
		case 4:
			msg = string(f.raw)
		case 6:
			inner, err := fields(f.raw)
			if err != nil {
				return nil, fmt.Errorf("dy: %s: %w", path, err)
			}
			for _, g := range inner {
				if g.n == cmd {
					return g.raw, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("dy: %s: status %d %s", path, status, msg)
}

// Chat is a conversation of direct messages, with the messages the inbox
// holds of it, oldest first. A group chat's Peer is the group, its name and
// picture, with no ID.
type Chat struct {
	ID    string
	Group bool
	Peer  User
	Msgs  []Message
}

// Message is a direct message. Tip marks Douyin's own notes in a chat, as
// "对方回复或关注你之前，只能发送一条文字消息". Text is what the inbox's list
// shows of it, a share's too.
type Message struct {
	Mine, Tip bool
	Sender    User // in a group chat, who sent one not the user's
	Text      string
	Share     Share // what it shares, its ID "" for none
	Sticker   *Sticker
	Time      time.Time
}

// Sticker is a standalone DM emoji with the preview addresses supplied by Douyin.
type Sticker struct {
	URLs          []string
	Width, Height int
}

// Share is a work a message shares, or a comment on one, as the message
// carries it: no author's name, and a comment's work no title, which the
// work itself has.
type Share struct {
	ID                 string // the work's aweme_id
	Album              bool   // a 图文 post
	Title, Cover       string
	Comment, Commenter string // a shared comment's
}

// Chats returns the logged-in user's conversations, the latest first, each
// with its recent messages. It marks nothing read.
// shortcut: only the messages the inbox's first sync carries; older ones need get_by_conversation (cmd 301), whose fields past the anchor are not read off yet.
func (c *Client) Chats() ([]Chat, error) {
	me, err := c.Self()
	if err != nil {
		return nil, err
	}
	var chats []Chat
	byID := map[string]int{}
	var cursor uint64
	for range 10 { // pages, which one has held all so far
		// The cursor is the body's field 1, the page size its field 3; field 2
		// is ignored, and sending the cursor there fetched the first page
		// again and again (issue #68). The first page has no field 1: a 0
		// there gets no conversations.
		body := pb(nil)
		if cursor != 0 {
			body = body.uint(1, cursor)
		}
		b, err := c.imCall("/v1/message/get_message_by_init", 2043, body)
		if err != nil {
			return nil, err
		}
		fs, err := fields(b)
		if err != nil {
			return nil, err
		}
		more := false
		for _, f := range fs {
			switch f.n {
			case 1:
				ch, err := chat(f.raw, me.ID)
				if err != nil {
					return nil, err
				}
				if i, ok := byID[ch.ID]; ok {
					chats[i].Msgs = append(chats[i].Msgs, ch.Msgs...)
				} else {
					byID[ch.ID] = len(chats)
					chats = append(chats, ch)
				}
			case 2:
				more = f.v != 0
			case 3:
				cursor = f.v
			}
		}
		if !more {
			break
		}
	}
	for i := range chats {
		sort.SliceStable(chats[i].Msgs, func(a, b int) bool { return chats[i].Msgs[a].Time.Before(chats[i].Msgs[b].Time) })
	}
	sort.SliceStable(chats, func(a, b int) bool { return last(chats[a]).After(last(chats[b])) })
	return chats, c.names(chats)
}

func last(ch Chat) time.Time {
	if len(ch.Msgs) == 0 {
		return time.Time{}
	}
	return ch.Msgs[len(ch.Msgs)-1].Time
}

// chat decodes a conversation of the inbox: its info (1), whose
// participants (6.1) hold uids (1) and sec_uids (5), and whose group
// groupInfo reads, and its messages (2): the sender's uid (7) and sec_uid
// (14), the content (8), the time in ms (10) and the type (6): 1 Douyin's
// tips, 5 stickers, 7 text, 8 a shared video, 77 a shared 图文 post, 105 a
// shared comment with its video, others shares and cards.
func chat(b []byte, mySecUID string) (Chat, error) {
	var ch Chat
	var myUID uint64
	parts, err := fields(b)
	if err != nil {
		return ch, err
	}
	for _, p := range parts {
		if p.n != 1 {
			continue
		}
		info, err := fields(p.raw)
		if err != nil {
			return ch, err
		}
		if g, ok, _ := groupInfo(info); ok {
			ch.Group, ch.Peer = true, User{Name: cmp.Or(g.Name, "群聊"), Avatar: g.Avatar}
		}
		for _, x := range info {
			switch x.n {
			case 1:
				ch.ID = string(x.raw)
			case 6:
				people, _ := fields(x.raw)
				for _, who := range people {
					if who.n != 1 {
						continue
					}
					var uid uint64
					var sec string
					ws, _ := fields(who.raw)
					for _, w := range ws {
						switch w.n {
						case 1:
							uid = w.v
						case 5:
							sec = string(w.raw)
						}
					}
					if sec == mySecUID {
						myUID = uid
					} else if !ch.Group {
						ch.Peer.ID = sec
					}
				}
			}
		}
	}
	if !ch.Group && ch.Peer.ID == "" && myUID != 0 { // a chat with oneself, as sharing a video to oneself makes
		ch.Peer.ID = mySecUID
	}
	for _, p := range parts {
		if p.n != 2 {
			continue
		}
		ms, err := fields(p.raw)
		if err != nil {
			return ch, err
		}
		var m Message
		var kind, from uint64
		var content []byte
		var sender string
		for _, x := range ms {
			switch x.n {
			case 6:
				kind = x.v
			case 7:
				from = x.v
			case 8:
				content = x.raw
			case 10:
				m.Time = time.UnixMilli(int64(x.v))
			case 14:
				sender = string(x.raw)
			}
		}
		var body struct {
			Text, Tips string
			Template   []struct {
				Key  any
				Name string
			} // fills the tips' {{key}}s; a key is a number, as {"key":0}, or a string
			ItemID    string `json:"itemId"` // a shared work's
			Title     string `json:"content_title"`
			Cover     addr   `json:"cover_url"`
			Comment   string // a shared comment's, on the work
			Commenter string `json:"comment_user_name"`
			AweType   int    `json:"aweType"`
			Name      string `json:"display_name"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			URL       struct {
				addr
				URI string `json:"uri"`
			} `json:"url"`
			Animate struct {
				Static addr `json:"static_url"`
			} `json:"animate_url"`
		}
		json.Unmarshal(content, &body)
		for _, t := range body.Template {
			body.Tips = strings.ReplaceAll(body.Tips, "{{"+fmt.Sprint(t.Key)+"}}", t.Name)
		}
		switch {
		case kind == 1 || body.Tips != "":
			m.Tip, m.Text = true, body.Tips
		case kind == 5 || kind == 51 || body.AweType >= 500 && body.AweType <= 508 || body.AweType == 510:
			m.Text = strings.TrimSpace("[表情] " + body.Name)
			var urls []string
			if body.AweType == 507 {
				urls = append(urls, body.URL.URI) // the interactive emoji's still image
			}
			urls = append(urls, body.URL.URLs...)
			urls = append(urls, body.Animate.Static.URLs...)
			if body.AweType != 507 {
				urls = append(urls, body.URL.URI)
			}
			m.Sticker = &Sticker{Width: max(body.Width, body.URL.W), Height: max(body.Height, body.URL.H)}
			for _, raw := range urls {
				u, err := url.Parse(raw)
				if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
					m.Sticker.URLs = append(m.Sticker.URLs, raw)
				}
			}
		case body.Text != "":
			m.Text = body.Text
		case body.ItemID != "":
			m.Share = Share{ID: body.ItemID, Album: kind == 77, Title: strings.TrimSpace(body.Title), Cover: body.Cover.first(),
				Comment: body.Comment, Commenter: body.Commenter}
			switch {
			case body.Comment != "":
				m.Text = "[评论] " + body.Comment
			case m.Share.Album:
				m.Text = strings.TrimSpace("[图文] " + m.Share.Title)
			default:
				m.Text = strings.TrimSpace("[视频] " + m.Share.Title)
			}
		default:
			m.Text = "[分享或卡片，请在抖音里查看]"
		}
		if m.Text == "" {
			continue
		}
		m.Mine = sender != "" && sender == mySecUID || myUID != 0 && from == myUID
		if ch.Group && !m.Mine && !m.Tip {
			m.Sender.ID = sender
		}
		ch.Msgs = append(ch.Msgs, m)
	}
	return ch, nil
}

// names fills in the names and pictures of the chats' peers and of who sent
// a group chat's messages, which the inbox leaves out, as the web page asks
// for them.
func (c *Client) names(chats []Chat) error {
	var ids []string
	for _, ch := range chats {
		ids = append(ids, ch.Peer.ID)
		for _, m := range ch.Msgs {
			ids = append(ids, m.Sender.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && ids[0] == "" {
		ids = ids[1:]
	}
	users, err := c.imUsers(ids)
	name := func(u *User) {
		if got, ok := users[u.ID]; ok {
			u.Name, u.Avatar = got.Nickname, got.Avatar.first()
		}
	}
	for i := range chats {
		name(&chats[i].Peer)
		for j := range chats[i].Msgs {
			name(&chats[i].Msgs[j].Sender)
		}
	}
	return err
}

// groupInfo reads a conversation's info (ConversationInfoV2) as a group's:
// its short ID (2), its type (3), 2 for a group, whether the user is in it
// (8), and its core info (50), with the name (5), the icon (7) and ext (11),
// whose a:ab_avatar the web page shows before the icon. ok is false for a
// conversation not a group; shareable is whether Douyin's share panel lists
// it, not for one the user left, a banned one (a:s_banned) nor one of group
// type 1021 (the page's ShareContent and IM chunks, 2026-12-04).
func groupInfo(info []field) (g Sharee, ok, shareable bool) {
	var icon string
	var member bool
	ext := map[string]string{}
	for _, x := range info {
		switch x.n {
		case 2:
			g.ID = strconv.FormatUint(x.v, 10)
		case 3:
			ok = x.v == 2
		case 8:
			member = x.v != 0
		case 50:
			core, _ := fields(x.raw)
			for _, y := range core {
				switch y.n {
				case 5:
					g.Name = string(y.raw)
				case 7:
					icon = string(y.raw)
				case 11:
					var k, v string
					kv, _ := fields(y.raw)
					for _, z := range kv {
						switch z.n {
						case 1:
							k = string(z.raw)
						case 2:
							v = string(z.raw)
						}
					}
					ext[k] = v
				}
			}
		}
	}
	g.Group, g.Avatar = true, cmp.Or(ext["a:ab_avatar"], icon)
	return g, ok, ok && member && ext["a:s_banned"] != "1" && ext["a:s_group_type"] != "1021"
}

// imGroups asks for the group chats with the given short IDs
// (GET_CONVERSATION_INFO_LIST_V2, 610), and returns those Douyin's share
// panel lists. A short ID and the type are all it needs.
func (c *Client) imGroups(shortIDs []string) (map[string]Sharee, error) {
	out := map[string]Sharee{}
	if len(shortIDs) == 0 {
		return out, nil
	}
	body := pb(nil)
	for _, id := range shortIDs {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			continue
		}
		body = body.bytes(1, pb(nil).uint(2, n).uint(3, 2))
	}
	b, err := c.imCall("/v2/conversation/get_info_list", 610, body)
	if err != nil {
		return out, err
	}
	fs, err := fields(b)
	if err != nil {
		return out, err
	}
	for _, f := range fs {
		if f.n != 1 {
			continue
		}
		info, err := fields(f.raw)
		if err != nil {
			return out, err
		}
		if g, ok, shareable := groupInfo(info); ok && shareable && g.Name != "" {
			out[g.ID] = g
		}
	}
	return out, nil
}

// imUser is an account as im/user/info and the share panel's list carry it.
type imUser struct {
	SecUID       string `json:"sec_uid"`
	Nickname     string
	Avatar       addr `json:"avatar_thumb"`
	FollowStatus int  `json:"follow_status"`
	Blocked      bool `json:"is_block"`
}

func (u imUser) sharee() Sharee {
	return Sharee{ID: u.SecUID, Name: u.Nickname, Avatar: u.Avatar.first()}
}

// imUsers asks for the accounts with the given sec_uids, 40 at a time as the
// web page does: Douyin answers more than 50 with 参数不合法 and no one, which
// left every chat of a long inbox nameless (#134).
func (c *Client) imUsers(ids []string) (map[string]imUser, error) {
	out := make(map[string]imUser, len(ids))
	for batch := range slices.Chunk(ids, 40) {
		list, _ := json.Marshal(batch)
		var r struct {
			status
			Data []imUser
		}
		if err := c.callJSON("POST", "/aweme/v1/web/im/user/info/", "", "sec_user_ids="+url.QueryEscape(string(list)), &r); err != nil {
			return out, err
		}
		for _, u := range r.Data {
			out[u.SecUID] = u
		}
	}
	return out, nil
}
