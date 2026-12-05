package dy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"douyin/internal/sign"
)

// A conversation as the inbox sends it decodes to its peer and its
// messages: whose, Douyin's tips with their templates filled, text, and
// something else as a placeholder; the user's own sec_uid tells theirs.
func TestChatDecode(t *testing.T) {
	person := func(uid uint64, sec string) []byte { return pb(nil).uint(1, uid).str(5, sec) }
	info := pb(nil).str(1, "0:1:1:2").bytes(6, pb(nil).bytes(1, person(1, "me")).bytes(1, person(2, "them")))
	msg := func(kind, from uint64, content string, ms uint64) []byte {
		return pb(nil).uint(6, kind).uint(7, from).str(8, content).uint(10, ms)
	}
	conv := pb(nil).bytes(1, info).
		bytes(2, msg(1, 1, `{"tips":"请遵守{{0}}","template":[{"key":"0","name":"《公约》"}]}`, 1000)).
		bytes(2, msg(1, 1, `{"tips":"火花当天重燃 {{0}}","template":[{"key":0,"name":"去聊天"}]}`, 1500)).
		bytes(2, msg(7, 2, `{"text":"你好"}`, 2000)).
		bytes(2, msg(7, 1, `{"text":"在的"}`, 3000)).
		bytes(2, msg(70, 2, `{"actions":{}}`, 4000)).
		bytes(2, msg(8, 2, `{"aweType":800,"itemId":"7097473243912621351","content_title":"猫 ","cover_url":{"url_list":["https://p/c.jpg"]}}`, 5000)).
		bytes(2, msg(8, 1, `{"aweType":800,"itemId":"7097473243912621352","content_title":""}`, 6000)).
		bytes(2, msg(105, 1, `{"aweType":10500,"itemId":"7097473243912621353","comment":"说得好","comment_user_name":"某人"}`, 7000)).
		bytes(2, msg(77, 2, `{"aweType":0,"itemId":"7097473243912621354","content_title":"文案"}`, 8000))
	ch, err := chat(conv, "me")
	if err != nil {
		t.Fatal(err)
	}
	want := []Message{
		{Mine: true, Tip: true, Text: "请遵守《公约》", Time: time.UnixMilli(1000)},
		{Mine: true, Tip: true, Text: "火花当天重燃 去聊天", Time: time.UnixMilli(1500)},
		{Text: "你好", Time: time.UnixMilli(2000)},
		{Mine: true, Text: "在的", Time: time.UnixMilli(3000)},
		{Text: "[分享或卡片，请在抖音里查看]", Time: time.UnixMilli(4000)},
		{Text: "[视频] 猫", Share: Share{ID: "7097473243912621351", Title: "猫", Cover: "https://p/c.jpg"}, Time: time.UnixMilli(5000)},
		{Mine: true, Text: "[视频]", Share: Share{ID: "7097473243912621352"}, Time: time.UnixMilli(6000)},
		{Mine: true, Text: "[评论] 说得好", Share: Share{ID: "7097473243912621353", Comment: "说得好", Commenter: "某人"}, Time: time.UnixMilli(7000)},
		{Text: "[图文] 文案", Share: Share{ID: "7097473243912621354", Album: true, Title: "文案"}, Time: time.UnixMilli(8000)},
	}
	if ch.ID != "0:1:1:2" || ch.Peer.ID != "them" || len(ch.Msgs) != len(want) {
		t.Fatalf("got %+v", ch)
	}
	for i, m := range ch.Msgs {
		if m != want[i] {
			t.Errorf("message %d: %+v, want %+v", i, m, want[i])
		}
	}
	// A chat with oneself, which a video shared to oneself makes, has the
	// user as its peer.
	self := pb(nil).bytes(1, pb(nil).str(1, "0:1:1:1").bytes(6, pb(nil).bytes(1, person(1, "me")).bytes(1, person(1, "me"))))
	if ch, err := chat(self, "me"); err != nil || ch.Peer.ID != "me" {
		t.Errorf("self chat: peer %q (%v)", ch.Peer.ID, err)
	}
	if _, err := fields([]byte{0x0a, 0x05, 'a'}); err == nil {
		t.Error("a field longer than its message decoded")
	}
}

func TestChatStickerDecode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		label   string
		sticker Sticker
	}{
		{"互动表情", `{"aweType":507,"display_name":"晚上好","width":200,"height":200,"url":{"uri":"https://cdn.example/still.png","url_list":["https://cdn.example/motion.webp"]}}`, "[表情] 晚上好", Sticker{URLs: []string{"https://cdn.example/still.png", "https://cdn.example/motion.webp"}, Width: 200, Height: 200}},
		{"骰子", `{"aweType":507,"display_name":"摇骰子","url":{"url_list":["https://cdn.example/result.png"]},"animate_url":{"static_url":{"url_list":["https://cdn.example/roll.webp"]}}}`, "[表情] 摇骰子", Sticker{URLs: []string{"https://cdn.example/result.png", "https://cdn.example/roll.webp"}}},
		{"收藏表情", `{"aweType":501,"url":{"uri":"joker/object-id","url_list":["https://cdn.example/sticker.gif"],"width":240,"height":160}}`, "[表情]", Sticker{URLs: []string{"https://cdn.example/sticker.gif"}, Width: 240, Height: 160}},
		{"失效表情", `{"aweType":507,"display_name":"比心","url":{"url_list":["file:///var/sticker.png"]}}`, "[表情] 比心", Sticker{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, err := chat(pb(nil).bytes(2, pb(nil).uint(6, 5).str(8, tc.content)), "me")
			if err != nil || len(ch.Msgs) != 1 {
				t.Fatalf("chat: %+v, %v", ch, err)
			}
			m := ch.Msgs[0]
			if m.Share.ID != "" || m.Text != tc.label || !reflect.DeepEqual(m.Sticker, &tc.sticker) {
				t.Fatalf("message = %+v, sticker = %+v", m, m.Sticker)
			}
		})
	}
}

// A definition is the smallest H.264 mp4 of it, which has the sound: never
// the dash gear beside it, the picture alone, however small.
func TestPlayURLQualities(t *testing.T) {
	type gear = struct {
		Name   string `json:"gear_name"`
		H265   int    `json:"is_h265"`
		Format string
		Addr   addr `json:"play_addr"`
	}
	g := func(name, format string, w, h int, size int64) gear {
		return gear{Name: name, Format: format, Addr: addr{URLs: []string{"https://x/aweme/v1/play/?" + name + format}, W: w, H: h, Size: size}}
	}
	u, _, qs := playURL(addr{}, []gear{
		g("normal_720_0", "mp4", 1280, 720, 40),
		g("low_720_0", "dash", 1280, 720, 39),
		g("lower_540_0", "mp4", 1024, 576, 31),
		g("low_540_0", "dash", 1024, 576, 30),
		g("adapt_low_540_0", "mp4", 1024, 576, 25),
		func() gear { x := g("1080_1_1", "mp4", 1920, 1080, 20); x.H265 = 1; return x }(),
	}, true)
	if u != "https://x/aweme/v1/play/?lower_540_0mp4" {
		t.Fatalf("智能 picked %s", u)
	}
	if len(qs) != 2 || qs[0].Name != "720P" || qs[0].Size != 40 || qs[1].Name != "540P" || qs[1].Size != 31 {
		t.Fatalf("qualities %+v", qs)
	}
}

func TestPlayURLSupports4KAnd2K(t *testing.T) {
	type gear = struct {
		Name   string `json:"gear_name"`
		H265   int    `json:"is_h265"`
		Format string
		Addr   addr `json:"play_addr"`
	}
	g := func(name, format string, h265, w, h int, size int64) gear {
		return gear{Name: name, Format: format, H265: h265, Addr: addr{URLs: []string{"https://x/aweme/v1/play/?" + name + "_" + format}, W: w, H: h, Size: size}}
	}
	gears := []gear{
		g("ame_bvc1_adapt_lower_4_1", "mp4", 1, 4096, 2048, 624),
		g("ame_bvc1_adapt_lowest_4_1", "mp4", 1, 4096, 2048, 418),
		g("ame_bvc1_adapt_lowest_4_1", "dash", 1, 4096, 2048, 391),
		g("adapt_lowest_1440_1", "mp4", 1, 2880, 1440, 266),
		g("normal_1080_0", "mp4", 0, 2160, 1080, 221),
		g("normal_720_0", "mp4", 0, 1440, 720, 175),
		g("lower_540_0", "mp4", 0, 1152, 576, 116),
	}
	type quality struct {
		name string
		size int64
	}
	for _, tc := range []struct {
		hevc bool
		want []quality
	}{
		{true, []quality{{"4K", 418}, {"2K", 266}, {"1080P", 221}, {"720P", 175}, {"540P", 116}}},
		// No HEVC decoder (Windows without the extension): 4K and 2K exist
		// only as HEVC, so they are not offered at all (#127).
		{false, []quality{{"1080P", 221}, {"720P", 175}, {"540P", 116}}},
	} {
		u, _, qs := playURL(addr{}, gears, tc.hevc)
		if u != "https://x/aweme/v1/play/?lower_540_0_mp4" {
			t.Fatalf("hevc=%v: 智能 picked %s", tc.hevc, u)
		}
		if len(qs) != len(tc.want) {
			t.Fatalf("hevc=%v: qualities %+v", tc.hevc, qs)
		}
		for i, w := range tc.want {
			if qs[i].Name != w.name || qs[i].Size != w.size {
				t.Fatalf("hevc=%v: quality[%d] = %+v, want %+v", tc.hevc, i, qs[i], w)
			}
		}
	}
}

// groupConv is a group chat's info as Douyin sends it (ConversationInfoV2):
// its short ID, type 2, whether the user is in it, and its core info.
func groupConv(short uint64, name, icon string, member bool, ext map[string]string) []byte {
	core := pb(nil).str(5, name).str(7, icon)
	for k, v := range ext {
		core = core.bytes(11, pb(nil).str(1, k).str(2, v))
	}
	return pb(nil).str(1, fmt.Sprint("0:2:", short)).uint(2, short).uint(3, 2).uint(8, uint64(b2i(member))).bytes(50, core)
}

// fakeIMClient answers as Douyin did on 2026-12-04: im/user/info with
// 参数不合法 past 50 sec_uids, else the named ones it is asked of;
// im/spotlight/relation with spotlight, its recent shares only when asked as
// the web page asks; the IM's get_info_list (610) with the groups asked of.
func fakeIMClient(t *testing.T, spotlight string, names map[string]string, groups map[uint64][]byte) *Client {
	t.Helper()
	c := &Client{http: &http.Client{Transport: funcRT(func(r *http.Request) (*http.Response, error) {
		body := `{"status_code":0}`
		switch r.URL.Path {
		case "/v2/conversation/get_info_list":
			req, _ := io.ReadAll(r.Body)
			reply := pb(nil)
			envelope, _ := fields(req)
			for _, e := range envelope {
				if e.n != 8 {
					continue
				}
				cmds, _ := fields(e.raw)
				for _, cmd := range cmds {
					asked, _ := fields(cmd.raw)
					for _, a := range asked {
						conv, _ := fields(a.raw)
						for _, f := range conv {
							if info, ok := groups[f.v]; ok && f.n == 2 {
								reply = reply.bytes(1, info)
							}
						}
					}
				}
			}
			out := pb(nil).uint(3, 0).bytes(6, pb(nil).bytes(610, reply))
			return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(out))}, nil
		case "/aweme/v1/web/im/user/info/":
			b, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(b))
			var ids []string
			json.Unmarshal([]byte(form.Get("sec_user_ids")), &ids)
			if len(ids) > 50 {
				body = `{"status_code":5,"status_msg":"参数不合法","data":null}`
				break
			}
			var data []map[string]any
			for _, id := range ids {
				if n, ok := names[id]; ok {
					data = append(data, map[string]any{"sec_uid": id, "nickname": n, "avatar_thumb": map[string]any{"url_list": []string{"https://p/" + id}}})
				}
			}
			out, _ := json.Marshal(map[string]any{"status_code": 0, "data": data})
			body = string(out)
		case "/aweme/v1/web/im/spotlight/relation/":
			body = spotlight
			if r.URL.Query().Get("source") != "coldup" {
				var m map[string]any
				json.Unmarshal([]byte(spotlight), &m)
				m["mix_recent_share_users"] = nil
				out, _ := json.Marshal(m)
				body = string(out)
			}
		default:
			t.Errorf("asked %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}, signer: sign.New(ua)}
	c.login.Store(&login{cookie: "sessionid=s"})
	return c
}

// Every chat of an inbox longer than Douyin answers names for at once gets
// its peer's name and picture (#134), and a group chat's messages who sent
// them; the group keeps its own name.
func TestChatNamesLongInbox(t *testing.T) {
	names := map[string]string{}
	var chats []Chat
	for i := range 90 {
		id := fmt.Sprint("peer", i)
		names[id] = fmt.Sprint("朋友", i)
		chats = append(chats, Chat{Peer: User{ID: id}})
	}
	names["member"] = "群友"
	chats = append(chats, Chat{Group: true, Peer: User{Name: "羽毛球群"}, Msgs: []Message{{Sender: User{ID: "member"}, Text: "几点"}, {Mine: true, Text: "八点"}}})
	c := fakeIMClient(t, "", names, nil)
	if err := c.names(chats); err != nil {
		t.Fatal(err)
	}
	for _, ch := range chats[:90] {
		if ch.Peer.Name != names[ch.Peer.ID] || ch.Peer.Avatar != "https://p/"+ch.Peer.ID {
			t.Fatalf("chat with %s: %+v", ch.Peer.ID, ch.Peer)
		}
	}
	if g := chats[90]; g.Peer.Name != "羽毛球群" || g.Msgs[0].Sender.Name != "群友" || g.Msgs[0].Sender.Avatar != "https://p/member" || g.Msgs[1].Sender.Name != "" {
		t.Fatalf("group chat %+v", g)
	}
}

// A group chat in the inbox is the group, by its name and the picture the
// web page shows first, and says who sent each message not the user's; the
// user's own are theirs by their sec_uid, as a group's first page of
// members may leave the user out.
func TestGroupChatDecode(t *testing.T) {
	msg := func(sec string, text string, ms uint64) []byte {
		return pb(nil).uint(6, 7).uint(7, 9).str(8, `{"text":"`+text+`"}`).uint(10, ms).str(14, sec)
	}
	info := groupConv(77, "羽毛球群", "https://p/icon", true, map[string]string{"a:ab_avatar": "https://p/ab"})
	ch, err := chat(pb(nil).bytes(1, info).bytes(2, msg("them", "几点", 1000)).bytes(2, msg("me", "八点", 2000)), "me")
	if err != nil {
		t.Fatal(err)
	}
	want := Chat{ID: "0:2:77", Group: true, Peer: User{Name: "羽毛球群", Avatar: "https://p/ab"}, Msgs: []Message{
		{Sender: User{ID: "them"}, Text: "几点", Time: time.UnixMilli(1000)},
		{Mine: true, Text: "八点", Time: time.UnixMilli(2000)},
	}}
	if !reflect.DeepEqual(ch, want) {
		t.Fatalf("got %+v\nwant %+v", ch, want)
	}
}

// Whom 分享 offers comes as Douyin's own panel lists them: those shared to
// lately, group chats among them, and those it sorts first, then mutual
// follows, then the rest followed, then others; not whom the panel hides,
// blocked ones, groups the user left, nor banned ones (#134).
func TestShareFriendsListsAsDouyinPanel(t *testing.T) {
	spotlight := `{"status_code":0,
		"remove_share_panel_info":[{"sec_uid":"hidden"},{"conv_id":"66"}],
		"mix_recent_share_users":[{"sec_uid":"recent","conv_id":"c1"},{"conv_id":"77"},{"sec_uid":"hidden"},{"conv_id":"66"}],
		"sorted_info":[{"sec_uid":"close"},{"sec_uid":"recent"},{"conv_short_id_str":"88"},{"conv_short_id_str":"99"},{"conv_short_id_str":"55"}],
		"followings":[
			{"sec_uid":"shop","nickname":"店铺","follow_status":1},
			{"sec_uid":"mutual","nickname":"互关","follow_status":2},
			{"sec_uid":"recent","nickname":"最近分享","follow_status":2},
			{"sec_uid":"blocked","nickname":"拉黑","follow_status":2,"is_block":true},
			{"sec_uid":"fan","nickname":"粉丝","follow_status":0}]}`
	groups := map[uint64][]byte{
		77: groupConv(77, "羽毛球群", "https://p/77", true, nil),
		66: groupConv(66, "隐藏的群", "", true, nil),
		88: groupConv(88, "退了的群", "", false, nil),
		99: groupConv(99, "封了的群", "", true, map[string]string{"a:s_banned": "1"}),
		55: groupConv(55, "家人群", "https://p/55", true, map[string]string{"a:ab_avatar": "https://p/ab55"}),
	}
	c := fakeIMClient(t, spotlight, map[string]string{"recent": "最近分享", "close": "常聊", "hidden": "隐藏"}, groups)
	us, err := c.ShareFriends()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range us {
		got = append(got, u.Name)
	}
	if want := []string{"最近分享", "羽毛球群", "常聊", "家人群", "互关", "店铺", "粉丝"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("share list %q, want %q", got, want)
	}
	if g := us[3]; g != (Sharee{ID: "55", Name: "家人群", Avatar: "https://p/ab55", Group: true}) || us[0].Group {
		t.Fatalf("group %+v, account %+v", g, us[0])
	}
}
