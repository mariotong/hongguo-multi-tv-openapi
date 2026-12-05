package bili

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestReplyParsesEmotesMentionsAndWhomItAnswers(t *testing.T) {
	const raw = `{"rpid":801,"mid":"78","ctime":1795615706,"like":3,"rcount":0,
		"member":{"uname":"观众B","avatar":"http://i0.hdslb.com/bfs/face/b.jpg","level_info":{"current_level":6},"vip":{"vipStatus":1}},
		"content":{"message":"回复 @玉米君cc : 感谢课代表[doge] @矮乐多Aliga 来看",
			"emote":{"[doge]":{"url":"http://i0.hdslb.com/bfs/emote/doge.png"}},
			"members":[{"mid":"23008572","uname":"玉米君cc"},{"mid":"259333","uname":"矮乐多Aliga"}],
			"pictures":[{"img_src":"http://i0.hdslb.com/bfs/new_dyn/p.jpg","img_width":715,"img_height":1073}]}}`
	var r rawReply
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	cm := r.toComment()
	if cm.ReplyTo != "玉米君cc" || cm.ReplyToMID != 23008572 || cm.Content != "感谢课代表[doge] @矮乐多Aliga 来看" {
		t.Fatalf("reply target = %q/%d, content = %q", cm.ReplyTo, cm.ReplyToMID, cm.Content)
	}
	if cm.Level != 6 || !cm.VIP {
		t.Fatalf("level = %d, vip = %v", cm.Level, cm.VIP)
	}
	want := []CommentSegment{
		{Text: "感谢课代表"},
		{Kind: SegmentEmote, Text: "[doge]", URL: "https://i0.hdslb.com/bfs/emote/doge.png"},
		{Text: " "},
		{Kind: SegmentMention, Text: "@矮乐多Aliga", MID: 259333},
		{Text: " 来看"},
	}
	if !reflect.DeepEqual(cm.Segments, want) {
		t.Fatalf("segments = %+v", cm.Segments)
	}
	if len(cm.Pictures) != 1 || cm.Pictures[0].Width != 715 || cm.Pictures[0].URL != "https://i0.hdslb.com/bfs/new_dyn/p.jpg" {
		t.Fatalf("pictures = %+v", cm.Pictures)
	}
}
