package bili

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/coder/websocket"
)

const (
	liveHeaderLen = 16

	liveProtoJSON   uint16 = 0
	liveProtoInt    uint16 = 1
	liveProtoZlib   uint16 = 2
	liveProtoBrotli uint16 = 3

	liveOpHeartbeat      uint32 = 2
	liveOpHeartbeatReply uint32 = 3
	liveOpCommand        uint32 = 5
	liveOpAuth           uint32 = 7
	liveOpAuthReply      uint32 = 8

	liveMaxDecompressBytes = 8 << 20
	liveHeartbeatInterval  = 30 * time.Second
)

type liveFrame struct {
	protoVer uint16
	op       uint32
	body     []byte
}

// encodeLivePacket builds one 16-byte-header Bilibili live WebSocket binary frame.
func encodeLivePacket(protoVer uint16, op uint32, body []byte) []byte {
	pkt := make([]byte, liveHeaderLen+len(body))
	binary.BigEndian.PutUint32(pkt[0:4], uint32(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], liveHeaderLen)
	binary.BigEndian.PutUint16(pkt[6:8], protoVer)
	binary.BigEndian.PutUint32(pkt[8:12], op)
	binary.BigEndian.PutUint32(pkt[12:16], 1)
	copy(pkt[liveHeaderLen:], body)
	return pkt
}

// decodeLiveFrames unpacks one or more concatenated Bilibili live packets,
// transparently decompressing ProtoVer 2 (zlib) and ProtoVer 3 (brotli) batches.
func decodeLiveFrames(raw []byte) ([]liveFrame, error) {
	return decodeLiveFramesDepth(raw, 0)
}

func decodeLiveFramesDepth(raw []byte, depth int) ([]liveFrame, error) {
	if depth > 4 {
		return nil, errors.New("bili live: packet nesting too deep")
	}
	var out []liveFrame
	pos := 0
	for pos+liveHeaderLen <= len(raw) {
		pktLen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		hdrLen := int(binary.BigEndian.Uint16(raw[pos+4 : pos+6]))
		protoVer := binary.BigEndian.Uint16(raw[pos+6 : pos+8])
		op := binary.BigEndian.Uint32(raw[pos+8 : pos+12])
		if pktLen < liveHeaderLen || hdrLen < liveHeaderLen || hdrLen > pktLen || pos+pktLen > len(raw) {
			break
		}
		body := raw[pos+hdrLen : pos+pktLen]
		pos += pktLen

		switch protoVer {
		case liveProtoZlib:
			zr, err := zlib.NewReader(bytes.NewReader(body))
			if err != nil {
				continue
			}
			inflated, rerr := io.ReadAll(io.LimitReader(zr, liveMaxDecompressBytes))
			_ = zr.Close()
			if rerr != nil {
				continue
			}
			nested, _ := decodeLiveFramesDepth(inflated, depth+1)
			out = append(out, nested...)
		case liveProtoBrotli:
			br := brotli.NewReader(bytes.NewReader(body))
			inflated, rerr := io.ReadAll(io.LimitReader(br, liveMaxDecompressBytes))
			if rerr != nil {
				continue
			}
			nested, _ := decodeLiveFramesDepth(inflated, depth+1)
			out = append(out, nested...)
		default:
			out = append(out, liveFrame{protoVer: protoVer, op: op, body: body})
		}
	}
	return out, nil
}

// parseLiveCommand decodes a Bilibili live JSON command payload into a LiveEvent.
func parseLiveCommand(body []byte) (LiveEvent, bool) {
	var head struct {
		Cmd  string            `json:"cmd"`
		Info []json.RawMessage `json:"info"`
		Data json.RawMessage   `json:"data"`
	}
	if err := json.Unmarshal(body, &head); err != nil || head.Cmd == "" {
		return LiveEvent{}, false
	}
	// Some DANMU_MSG commands carry suffixes such as "DANMU_MSG:4:0:2:2:2:0".
	cmd := head.Cmd
	if idx := strings.IndexByte(cmd, ':'); idx > 0 {
		cmd = cmd[:idx]
	}

	switch cmd {
	case "DANMU_MSG":
		if len(head.Info) < 3 {
			return LiveEvent{}, false
		}
		var text string
		if json.Unmarshal(head.Info[1], &text) != nil {
			return LiveEvent{}, false
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return LiveEvent{}, false
		}
		var user string
		var uArr []json.RawMessage
		if json.Unmarshal(head.Info[2], &uArr) == nil && len(uArr) >= 2 {
			_ = json.Unmarshal(uArr[1], &user)
		}
		var color uint32 = 0xFFFFFF
		var metaArr []json.RawMessage
		if json.Unmarshal(head.Info[0], &metaArr) == nil && len(metaArr) >= 4 {
			var c uint32
			if json.Unmarshal(metaArr[3], &c) == nil && c > 0 {
				color = c & 0xFFFFFF
			}
		}
		return LiveEvent{
			Kind:  LiveEventDanmaku,
			User:  strings.TrimSpace(user),
			Text:  text,
			Color: color,
		}, true

	case "SEND_GIFT":
		var d struct {
			UName    string `json:"uname"`
			GiftName string `json:"giftName"`
			Num      int    `json:"num"`
		}
		if json.Unmarshal(head.Data, &d) != nil || d.GiftName == "" {
			return LiveEvent{}, false
		}
		return LiveEvent{
			Kind:     LiveEventGift,
			User:     strings.TrimSpace(d.UName),
			GiftName: strings.TrimSpace(d.GiftName),
			GiftNum:  max(1, d.Num),
		}, true

	case "SUPER_CHAT_MESSAGE":
		var d struct {
			Message  string  `json:"message"`
			Price    float64 `json:"price"`
			UserInfo struct {
				UName string `json:"uname"`
			} `json:"user_info"`
		}
		if json.Unmarshal(head.Data, &d) != nil || strings.TrimSpace(d.Message) == "" {
			return LiveEvent{}, false
		}
		return LiveEvent{
			Kind:     LiveEventSuperChat,
			User:     strings.TrimSpace(d.UserInfo.UName),
			Text:     strings.TrimSpace(d.Message),
			PriceCNY: d.Price,
		}, true

	case "INTERACT_WORD":
		var d struct {
			UName   string `json:"uname"`
			MsgType int    `json:"msg_type"` // 1=enter, 2=follow, 3=share
		}
		if json.Unmarshal(head.Data, &d) != nil || d.UName == "" {
			return LiveEvent{}, false
		}
		if d.MsgType != 2 && d.MsgType != 3 {
			return LiveEvent{}, false // skip noisy enter spam
		}
		txt := "关注了主播"
		if d.MsgType == 3 {
			txt = "分享了直播间"
		}
		return LiveEvent{Kind: LiveEventInteract, User: strings.TrimSpace(d.UName), Text: txt}, true

	case "PREPARING":
		return LiveEvent{Kind: LiveEventStatus, Text: "主播已下播"}, true
	case "LIVE":
		return LiveEvent{Kind: LiveEventStatus, Text: "直播已开始"}, true
	}
	return LiveEvent{}, false
}

// LiveConnect establishes a real-time Bilibili live danmaku WebSocket
// connection (op=7 auth with buvid3+token, 30s op=2 heartbeat, zlib+brotli
// decoding) and invokes onEvent for each received event until closed.
func (c *Client) LiveConnect(ctx context.Context, roomID int64, onEvent func(LiveEvent)) (func(), error) {
	if roomID <= 0 {
		return nil, errors.New("bili: invalid live room id")
	}
	info, err := c.LiveDanmuInfo(ctx, roomID)
	if err != nil {
		return nil, err
	}
	buvid3, _ := c.ensureBuvid(ctx)
	uid := c.CurrentAccount().MID

	wsCtx, cancel := context.WithCancel(context.Background())
	var closeOnce sync.Once
	stop := func() {
		closeOnce.Do(cancel)
	}

	// Dial first reachable WebSocket host.
	var (
		conn    *websocket.Conn
		dialErr error
	)
	dialOpts := &websocket.DialOptions{
		HTTPClient: c.mediaHTTP,
		HTTPHeader: http.Header{
			"User-Agent": {DefaultUA},
			"Origin":     {"https://live.bilibili.com"},
		},
	}
	for _, h := range info.Hosts {
		wsURL := fmt.Sprintf("wss://%s:%d/sub", h.Host, h.WSSPort)
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		conn, _, dialErr = websocket.Dial(dctx, wsURL, dialOpts)
		dcancel()
		if dialErr == nil {
			break
		}
	}
	if dialErr != nil {
		stop()
		return nil, dialErr
	}
	conn.SetReadLimit(liveMaxDecompressBytes)

	authBody, _ := json.Marshal(map[string]any{
		"uid":      uid,
		"roomid":   roomID,
		"protover": 3,
		"buvid":    buvid3,
		"platform": "web",
		"type":     2,
		"key":      info.Token,
	})
	if err := conn.Write(ctx, websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpAuth, authBody)); err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		stop()
		return nil, err
	}

	// Background heartbeat + read loop.
	go func() {
		defer func() {
			_ = conn.Close(websocket.StatusNormalClosure, "")
			stop()
		}()

		hbDone := make(chan struct{})
		defer close(hbDone)
		go func() {
			tk := time.NewTicker(liveHeartbeatInterval)
			defer tk.Stop()
			for {
				select {
				case <-wsCtx.Done():
					return
				case <-hbDone:
					return
				case <-tk.C:
					wctx, wcancel := context.WithTimeout(wsCtx, 8*time.Second)
					err := conn.Write(wctx, websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpHeartbeat, []byte("[object Object]")))
					wcancel()
					if err != nil {
						return
					}
				}
			}
		}()

		for {
			_, data, err := conn.Read(wsCtx)
			if err != nil {
				return
			}
			frames, err := decodeLiveFrames(data)
			if err != nil {
				continue
			}
			for _, f := range frames {
				switch f.op {
				case liveOpHeartbeatReply:
					if len(f.body) >= 4 && onEvent != nil {
						pop := binary.BigEndian.Uint32(f.body[:4])
						onEvent(LiveEvent{Kind: LiveEventPopularity, Popularity: pop})
					}
				case liveOpCommand:
					if ev, ok := parseLiveCommand(f.body); ok && onEvent != nil {
						onEvent(ev)
					}
				}
			}
		}
	}()

	return stop, nil
}
