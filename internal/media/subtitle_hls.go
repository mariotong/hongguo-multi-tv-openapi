package media

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

const subtitleAudioHeader = "X-MyDouyin-Subtitle-Audio"

type subtitleHLS struct {
	root, media string
	live        bool
	vod         []subtitleSegment
	cache       map[string][]byte
	timeline    map[int64]time.Duration
	last        subtitleSegment
	decoded     SubtitlePCM
}

type subtitleResource struct{ url, byteRange string }

type subtitleSegment struct {
	subtitleResource
	init       subtitleResource
	key, iv    string
	seq        int64
	start, dur time.Duration
	gap        bool
}

func (h *subtitleHLS) read(ctx context.Context, at, length time.Duration) (SubtitlePCM, error) {
	out := newSubtitlePCM(at, length)
	for len(out.Samples) < cap(out.Samples) {
		segments, complete, err := h.playlist(ctx, out.End)
		if err != nil {
			return out, err
		}
		for _, seg := range segments {
			if seg.start+seg.dur <= out.End || len(out.Samples) == cap(out.Samples) {
				continue
			}
			if seg.start > out.End {
				out.pad(min(int((seg.start-out.End).Round(pcmTick)/pcmTick), cap(out.Samples)-len(out.Samples)))
				if len(out.Samples) == cap(out.Samples) {
					break
				}
			}
			if seg != h.last && !seg.gap {
				pcm, err := h.decode(ctx, seg)
				if err != nil {
					return out, err
				}
				h.last, h.decoded = seg, pcm
			}
			if !seg.gap {
				out.appendAt(h.decoded.Start, h.decoded.Samples)
			}
			out.pad(min(max(0, int((seg.start+seg.dur-out.End).Round(pcmTick)/pcmTick)), cap(out.Samples)-len(out.Samples)))
		}
		if len(out.Samples) == cap(out.Samples) {
			return out, nil
		}
		if complete {
			return out, io.EOF
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return out, nil
}

func (h *subtitleHLS) playlist(ctx context.Context, at time.Duration) ([]subtitleSegment, bool, error) {
	if h.vod != nil {
		return h.vod, true, nil
	}
	rawURL := h.media
	if rawURL == "" {
		rawURL = h.root
	}
	for range 4 {
		body, err := h.fetch(ctx, subtitleResource{url: rawURL}, maxPlaylistBytes)
		if err != nil {
			return nil, false, err
		}
		text := string(body)
		if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
			return nil, false, errors.New("无法读取 HLS 音频播放列表")
		}
		segments, child, err := parseSubtitlePlaylist(rawURL, text)
		if err != nil {
			return nil, false, err
		}
		if child != "" {
			rawURL = child
			continue
		}
		h.media = rawURL
		complete := strings.Contains(text, "#EXT-X-ENDLIST")
		if h.live && len(segments) > 0 {
			h.alignLive(segments, at)
		} else if complete {
			h.vod = segments
		}
		return segments, complete, nil
	}
	return nil, false, errors.New("HLS 音频播放列表嵌套过深")
}

func (h *subtitleHLS) alignLive(segments []subtitleSegment, at time.Duration) {
	// For the first poll, anchor near the live edge. On subsequent polls use
	// the overlapping sequence number so sliding playlists never reset time.
	first := max(0, len(segments)-3)
	offset := at - segments[first].start
	for _, seg := range segments {
		if previous, ok := h.timeline[seg.seq]; ok {
			offset = previous - seg.start
			first = 0
			break
		}
	}
	clear(h.timeline)
	for i := range segments {
		segments[i].start += offset
		if i < first {
			segments[i].gap = true
		}
		h.timeline[segments[i].seq] = segments[i].start
	}
}

func parseSubtitlePlaylist(rawURL, text string) ([]subtitleSegment, string, error) {
	base, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", err
	}
	resolve := func(ref string) string {
		if ref == "" {
			return ""
		}
		u, err := base.Parse(ref)
		if err != nil {
			return ""
		}
		return u.String()
	}
	var seq, byteEnd int64
	var start, duration time.Duration
	var init subtitleResource
	var segmentRange, previousURL, key, iv, firstVariant, group string
	var gap, variant bool
	audioByGroup := make(map[string]string)
	var segments []subtitleSegment
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		name, value, _ := strings.Cut(line, ":")
		switch name {
		case "#EXT-X-MEDIA-SEQUENCE":
			seq, _ = strconv.ParseInt(value, 10, 64)
		case "#EXT-X-MEDIA":
			attrs := subtitleAttributes(value)
			g := attrs["GROUP-ID"]
			if attrs["TYPE"] == "AUDIO" && attrs["URI"] != "" && (audioByGroup[g] == "" || attrs["DEFAULT"] == "YES") {
				audioByGroup[g] = resolve(attrs["URI"])
			}
		case "#EXT-X-STREAM-INF":
			variant = true
			if firstVariant == "" {
				group = subtitleAttributes(value)["AUDIO"]
			}
		case "#EXTINF":
			n, _, _ := strings.Cut(value, ",")
			seconds, err := strconv.ParseFloat(n, 64)
			if err != nil || math.IsNaN(seconds) || seconds <= 0 || seconds > 180 {
				return nil, "", errors.New("HLS 音频分段时长无效")
			}
			duration = time.Duration(math.Round(seconds * float64(time.Second)))
		case "#EXT-X-MAP":
			attrs := subtitleAttributes(value)
			br, _, err := subtitleByteRange(attrs["BYTERANGE"], 0)
			if err != nil {
				return nil, "", err
			}
			init = subtitleResource{resolve(attrs["URI"]), br}
		case "#EXT-X-BYTERANGE":
			segmentRange = value
		case "#EXT-X-GAP":
			gap = true
		case "#EXT-X-KEY":
			attrs := subtitleAttributes(value)
			switch attrs["METHOD"] {
			case "NONE":
				key, iv = "", ""
			case "AES-128":
				key, iv = resolve(attrs["URI"]), attrs["IV"]
				if key == "" {
					return nil, "", errors.New("HLS AES-128 密钥地址无效")
				}
			default:
				return nil, "", errors.New("AI 字幕暂不支持此 HLS 音轨的加密方式")
			}
		default:
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			uri := resolve(line)
			if variant {
				if firstVariant == "" {
					firstVariant = uri
				}
				variant = false
				continue
			}
			if duration == 0 || uri == "" {
				continue
			}
			if uri != previousURL {
				byteEnd = 0
			}
			br, end, err := subtitleByteRange(segmentRange, byteEnd)
			if err != nil {
				return nil, "", err
			}
			segments = append(segments, subtitleSegment{subtitleResource{uri, br}, init, key, iv, seq, start, duration, gap})
			start, seq = start+duration, seq+1
			previousURL, byteEnd, duration, segmentRange, gap = uri, end, 0, "", false
		}
	}
	if audio := audioByGroup[group]; audio != "" {
		firstVariant = audio
	}
	return segments, firstVariant, nil
}

func subtitleAttributes(value string) map[string]string {
	out := make(map[string]string)
	for value != "" {
		key, rest, ok := strings.Cut(value, "=")
		if !ok {
			break
		}
		var field string
		if strings.HasPrefix(rest, `"`) {
			field, rest, _ = strings.Cut(rest[1:], `"`)
			rest = strings.TrimPrefix(rest, ",")
		} else {
			field, rest, _ = strings.Cut(rest, ",")
		}
		out[strings.TrimSpace(key)] = field
		value = rest
	}
	return out
}

func subtitleByteRange(value string, offset int64) (string, int64, error) {
	if value == "" {
		return "", 0, nil
	}
	n, from, explicit := strings.Cut(value, "@")
	size, sizeErr := strconv.ParseInt(n, 10, 64)
	var offsetErr error
	if explicit {
		offset, offsetErr = strconv.ParseInt(from, 10, 64)
	}
	if sizeErr != nil || offsetErr != nil || size <= 0 || offset < 0 || offset > math.MaxInt64-size {
		return "", 0, errors.New("HLS 音频分段字节范围无效")
	}
	return fmt.Sprintf("bytes=%d-%d", offset, offset+size-1), offset + size, nil
}

func (h *subtitleHLS) fetch(ctx context.Context, resource subtitleResource, limit int64) ([]byte, error) {
	root, _ := url.Parse(h.root)
	u, err := url.Parse(resource.url)
	if err != nil || u.Scheme != root.Scheme || u.Host != root.Host || !strings.HasPrefix(u.Path, root.Path[:strings.LastIndexByte(root.Path, '/')+1]) {
		return nil, errors.New("HLS 音频地址未通过播放器代理")
	}
	ctx, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource.url, nil)
	if err != nil {
		return nil, errors.New("HLS 音频地址无效")
	}
	if resource.byteRange != "" {
		req.Header.Set("Range", resource.byteRange)
	}
	req.Header.Set(subtitleAudioHeader, "1")
	resp, err := subtitleProxyClient.Do(req)
	if err != nil {
		return nil, errors.New("无法读取 HLS 音频，请检查播放网络")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent || resource.byteRange != "" && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("HLS 音频读取失败（HTTP %d）", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("HLS 音频分段过大或下载中断")
	}
	return data, nil
}

func (h *subtitleHLS) cached(ctx context.Context, resource subtitleResource, limit int64) ([]byte, error) {
	key := resource.url + "\x00" + resource.byteRange
	if b := h.cache[key]; b != nil {
		return b, nil
	}
	b, err := h.fetch(ctx, resource, limit)
	if err == nil {
		if len(h.cache) >= 8 {
			clear(h.cache)
		}
		h.cache[key] = b
	}
	return b, err
}

func (h *subtitleHLS) decode(ctx context.Context, seg subtitleSegment) (SubtitlePCM, error) {
	data, err := h.fetch(ctx, seg.subtitleResource, 64<<20)
	if err != nil {
		return SubtitlePCM{}, err
	}
	if seg.key != "" {
		key, err := h.cached(ctx, subtitleResource{url: seg.key}, aes.BlockSize)
		if err != nil {
			return SubtitlePCM{}, err
		}
		if err := decryptSubtitleSegment(data, key, seg.iv, seg.seq); err != nil {
			return SubtitlePCM{}, err
		}
		data = data[:len(data)-int(data[len(data)-1])]
	}
	var ext string
	var audioOffset time.Duration
	if seg.init.url != "" {
		init, err := h.cached(ctx, seg.init, 8<<20)
		if err != nil {
			return SubtitlePCM{}, err
		}
		data, audioOffset, err = subtitleFragmentAudio(init, data)
		if err != nil {
			return SubtitlePCM{}, err
		}
		ext = ".mp4"
	} else if ts := bareTS(data); ts != nil {
		data, audioOffset, err = subtitleTSAudio(ts)
		if err != nil {
			return SubtitlePCM{}, err
		}
		ext = ".mp4"
	} else {
		u, _ := url.Parse(seg.url)
		ext = strings.ToLower(path.Ext(u.Path))
		data = stripSubtitleID3(data)
		if _, _, _, ok := parseADTSHeader(data); ok {
			data, err = subtitleADTSAudio(data)
			if err != nil {
				return SubtitlePCM{}, err
			}
			ext = ".mp4"
		} else if _, _, ok := parseMP3FrameHeader(data); ok && ext != ".mp2" {
			ext = ".mp3"
		} else if ext != ".aac" && ext != ".mp3" && ext != ".mp2" && ext != ".mp4" {
			return SubtitlePCM{}, errSubtitleCodec
		}
	}
	decodeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	type result struct {
		pcm SubtitlePCM
		err error
	}
	done := make(chan result, 1)
	go func() {
		pcm, err := decodeSubtitleSegment(decodeCtx, data, ext, seg, audioOffset)
		done <- result{pcm, err}
	}()
	select {
	case decoded := <-done:
		return decoded.pcm, decoded.err
	case <-decodeCtx.Done():
		if ctx.Err() != nil {
			return SubtitlePCM{}, ctx.Err()
		}
		return SubtitlePCM{}, errors.New("音频解码超时，请尝试切换音轨或画质")
	}
}

func decodeSubtitleSegment(ctx context.Context, data []byte, ext string, seg subtitleSegment, audioOffset time.Duration) (SubtitlePCM, error) {
	file, err := os.CreateTemp("", "mydouyin-subtitle-*"+ext)
	if err != nil {
		return SubtitlePCM{}, errors.New("无法创建音频解码临时文件")
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return SubtitlePCM{}, errors.New("无法写入音频解码临时文件")
	}
	out := newSubtitlePCM(seg.start, seg.dur)
	haveAudio := false
	err = decodeSubtitlePCM(ctx, file.Name(), 0, func(at time.Duration, pcm []int16) bool {
		haveAudio = haveAudio || len(pcm) > 0
		out.appendAt(seg.start+audioOffset+at, pcm)
		return len(out.Samples) < cap(out.Samples)
	})
	if err != nil && !errors.Is(err, io.EOF) {
		return SubtitlePCM{}, err
	}
	if !haveAudio {
		return SubtitlePCM{}, errSubtitleCodec
	}
	return out, nil
}

func decryptSubtitleSegment(data, key []byte, ivHex string, seq int64) error {
	if len(key) != aes.BlockSize || len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return errors.New("HLS 音频分段加密数据无效")
	}
	var iv [aes.BlockSize]byte
	if ivHex != "" {
		text := strings.TrimPrefix(strings.TrimPrefix(ivHex, "0x"), "0X")
		if len(text)%2 != 0 {
			text = "0" + text
		}
		decoded, err := hex.DecodeString(text)
		if err != nil || len(decoded) > len(iv) {
			return errors.New("HLS 音频分段 IV 无效")
		}
		copy(iv[len(iv)-len(decoded):], decoded)
	} else {
		binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	}
	block, _ := aes.NewCipher(key)
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(data, data)
	pad := data[len(data)-1]
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(data[len(data)-int(pad):], bytes.Repeat([]byte{pad}, int(pad))) {
		return errors.New("HLS 音频分段解密失败")
	}
	return nil
}
