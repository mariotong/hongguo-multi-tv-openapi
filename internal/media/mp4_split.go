package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mp4SplitVideo   = "video-only.mp4"
	mp4SplitAudio   = "audio-source.mp4"
	mp4SplitBlock   = 2 << 20
	mp4SplitKeep    = 8 // blocks held, 16 MiB, so a file of any size splits (#78)
	mp4SplitMaxHead = 2 << 20
)

// mp4Split holds one copy of the compressed bytes for both Media Foundation
// readers. Either reader can ask for the whole tail or seek to any block.
// Only touched blocks are fetched; the least recently read go past
// mp4SplitKeep, and a reader that comes back to one fetches it again.
type mp4Split struct {
	route     *proxyRoute
	videoHead []byte
	playCtx   context.Context
	stopSplit context.CancelFunc
	active    atomic.Bool
	failed    atomic.Bool
	mu        sync.Mutex
	blocks    map[int64]*mp4Block
	recent    []int64 // the indexes in blocks, least recently read first
}

type mp4Block struct {
	mu        sync.Mutex
	data      []byte
	available int           // published prefix, immutable once a reader can see it
	changed   chan struct{} // nil when the fetch has finished
}

func (b *mp4Block) bytesAt(ctx context.Context, offset int) []byte {
	for {
		b.mu.Lock()
		n, changed := b.available, b.changed
		b.mu.Unlock()
		if offset < n {
			return b.data[offset:n:n]
		}
		if changed == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

// fill publishes samples to both native readers as the CDN sends them.
// A short preflight response can be continued at exactly the last byte read.
func (b *mp4Block) fill(body io.Reader, offset int) (int, error) {
	for offset < len(b.data) {
		n, err := io.ReadFull(body, b.data[offset:min(offset+(32<<10), len(b.data))])
		offset += n
		b.mu.Lock()
		b.available = offset
		close(b.changed)
		b.changed = make(chan struct{})
		b.mu.Unlock()
		if err != nil {
			return offset, err
		}
	}
	return offset, nil
}

func newMP4Split(r *proxyRoute) *mp4Split {
	if r.headTotal < int64(len(r.headData)) || !r.headRanges {
		return nil
	}
	patch, ok := mp4AudioTrackPatch(r.headData, uint64(r.headTotal))
	if !ok {
		return nil
	}
	videoHead := bytes.Clone(r.headData)
	copy(videoHead[patch.offset:], patch.data)
	ctx, cancel := context.WithCancel(r.ctx)
	return &mp4Split{route: r, videoHead: videoHead, playCtx: ctx, stopSplit: cancel, blocks: map[int64]*mp4Block{}}
}

// Only fast-start, non-fragmented files with one video and one AAC track
// are split. The original head and the offsets of all MP4 samples stay valid.
func mp4AudioTrackPatch(head []byte, total uint64) (bytePatch, bool) {
	moov, _ := mp4ProgressiveMoov(head, total, nil)
	children, err := parseBoxes(moov.payload(head, 0), moov.payloadOffset())
	if err != nil {
		return bytePatch{}, false
	}
	var sound mp4Box
	video := false
	for _, track := range children {
		if track.typ == fourCC("mvex") {
			return bytePatch{}, false
		}
		if track.typ != fourCC("trak") {
			continue
		}
		mdia := mp4Child(head, track, fourCC("mdia"))
		hdlr := mp4Child(head, mdia, fourCC("hdlr")).payload(head, 0)
		if len(hdlr) < 12 {
			return bytePatch{}, false
		}
		minf := mp4Child(head, mdia, fourCC("minf"))
		stbl := mp4Child(head, minf, fourCC("stbl"))
		stsd := mp4Child(head, stbl, fourCC("stsd")).payload(head, 0)
		if len(stsd) < 16 || binary.BigEndian.Uint32(stsd[4:8]) != 1 {
			return bytePatch{}, false
		}
		switch string(hdlr[8:12]) {
		case "vide":
			if video || !mp4ClearVideoEntry(string(stsd[12:16])) {
				return bytePatch{}, false
			}
			video = true
		case "soun":
			if sound.size != 0 || !mp4AACEntry(stsd) || !mp4SimpleAudioEdit(head, track) {
				return bytePatch{}, false
			}
			sound = track
		default:
			return bytePatch{}, false
		}
	}
	if !video || sound.size == 0 {
		return bytePatch{}, false
	}
	return bytePatch{offset: sound.offset + 4, data: []byte("free")}, true
}

// mp4ProgressiveMoov finds a moov before mdat. During preflight rest starts
// just after head, allowing a larger index to be read on the same response.
func mp4ProgressiveMoov(head []byte, total uint64, rest io.Reader) (mp4Box, []byte) {
	ensure := func(end uint64) bool {
		if end <= uint64(len(head)) {
			return true
		}
		if rest == nil || end > min(total, mp4SplitMaxHead) {
			return false
		}
		start := len(head)
		head = append(head, make([]byte, int(end)-start)...)
		n, err := io.ReadFull(rest, head[start:])
		head = head[:start+n]
		return err == nil
	}
	var moov mp4Box
	for at := uint64(0); ensure(at + 8); {
		box, err := parseBoxHeader(head[at:], at, total)
		if err == io.ErrUnexpectedEOF && ensure(min(at+32, total)) {
			box, err = parseBoxHeader(head[at:], at, total)
		}
		if err != nil || at == 0 && box.typ != fourCC("ftyp") || box.typ == fourCC("moof") {
			break
		}
		switch box.typ {
		case fourCC("mdat"):
			return moov, head
		case fourCC("moov"):
			if moov.size != 0 {
				return mp4Box{}, head
			}
			moov = box
		}
		if moov.size == 0 && box.end() > uint64(len(head)) {
			break
		}
		at = box.end()
	}
	return mp4Box{}, head
}

func mp4Child(head []byte, parent mp4Box, typ [4]byte) mp4Box {
	children, err := parseBoxes(parent.payload(head, 0), parent.payloadOffset())
	if err == nil {
		for _, child := range children {
			if child.typ == typ {
				return child
			}
		}
	}
	return mp4Box{}
}

func mp4ClearVideoEntry(codec string) bool {
	switch codec {
	case "avc1", "avc3", "hvc1", "hev1", "av01":
		return true
	}
	return false
}

func mp4AACEntry(stsd []byte) bool {
	if string(stsd[12:16]) != "mp4a" {
		return false
	}
	var meta InitTrackMeta
	if parseInitStsd(stsd, &meta) != nil {
		return false
	}
	switch meta.AudioObjectType {
	case 2, 5, 29: // AAC-LC, HE-AAC and HE-AAC v2
		return true
	}
	return false
}

// A single media edit can trim AAC priming. Other edit lists need a
// decoder that follows timestamps across leading silence or timeline gaps.
func mp4SimpleAudioEdit(head []byte, track mp4Box) bool {
	edts := mp4Child(head, track, fourCC("edts"))
	if edts.size == 0 {
		return true
	}
	elst := mp4Child(head, edts, fourCC("elst")).payload(head, 0)
	if len(elst) < 8 || binary.BigEndian.Uint32(elst[4:8]) != 1 {
		return false
	}
	switch elst[0] {
	case 0:
		return len(elst) == 20 && int32(binary.BigEndian.Uint32(elst[12:16])) >= 0 && binary.BigEndian.Uint32(elst[16:]) == 1<<16
	case 1:
		return len(elst) == 28 && int64(binary.BigEndian.Uint64(elst[16:24])) >= 0 && binary.BigEndian.Uint32(elst[24:]) == 1<<16
	}
	return false
}

func (s *mp4Split) serve(w http.ResponseWriter, r *http.Request, leaf string) bool {
	if !s.active.Load() || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	head := s.route.headData
	switch leaf {
	case mp4SplitVideo:
		head = s.videoHead
	case mp4SplitAudio:
	case "stream.mp4":
		if s.failed.Load() {
			return false // restore the unmodified proxy's recovery path
		}
	default:
		return false
	}
	ctx := r.Context()
	if leaf != "stream.mp4" {
		if s.failed.Load() || s.playCtx.Err() != nil {
			http.Error(w, "MP4 split unavailable", http.StatusBadGateway)
			return true
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.playCtx, cancel)
		defer stop()
	}
	total := s.route.headTotal
	start, end, partial, ok := parseSingleByteRange(r.Header.Get("Range"), total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return true
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.WriteHeader(http.StatusPartialContent)
	}
	if r.Method == http.MethodHead {
		return true
	}
	headLen := int64(len(head))
	if start < headLen {
		to := min(end+1, headLen)
		if _, err := w.Write(head[start:to]); err != nil {
			return true
		}
		start = to
		if f, ok := w.(http.Flusher); ok && start <= end {
			f.Flush()
		}
	}
	for start <= end && ctx.Err() == nil {
		index := (start - headLen) / mp4SplitBlock
		from := headLen + index*mp4SplitBlock
		block := s.block(index, from, min(from+mp4SplitBlock, total)-1)
		if block == nil {
			break
		}
		data := block.bytesAt(ctx, int(start-from))
		if len(data) == 0 {
			break
		}
		to := min(end+1, start+int64(len(data)))
		if _, err := w.Write(data[:to-start]); err != nil {
			break
		}
		start = to
	}
	return true
}

func (s *mp4Split) block(index, from, end int64) *mp4Block {
	s.mu.Lock()
	block := s.blocks[index]
	if block == nil && !s.failed.Load() {
		block = &mp4Block{data: make([]byte, end-from+1), changed: make(chan struct{})}
		s.blocks[index] = block
		go s.fetchBlock(block, from, end)
	}
	if block != nil {
		s.recent = append(slices.DeleteFunc(s.recent, func(i int64) bool { return i == index }), index)
		if len(s.recent) > mp4SplitKeep {
			delete(s.blocks, s.recent[0])
			s.recent = s.recent[1:]
		}
	}
	s.mu.Unlock()
	return block
}

func (s *mp4Split) fetchBlock(block *mp4Block, from, end int64) {
	defer func() {
		block.mu.Lock()
		close(block.changed)
		block.changed = nil
		block.mu.Unlock()
	}()
	offset := 0
	if from == int64(len(s.route.headData)) {
		if rest := s.route.takeHeadRest(); rest != nil {
			timer := time.AfterFunc(15*time.Second, func() { rest.Close() })
			offset, _ = block.fill(rest, 0)
			timer.Stop()
			rest.Close()
			if offset == len(block.data) {
				return
			}
		}
	}
	ctx, cancel := context.WithTimeout(s.route.ctx, 15*time.Second)
	defer cancel()
	body, err := s.route.openMP4Range(ctx, from+int64(offset), end)
	if err == nil {
		_, err = block.fill(body, offset)
		body.Close()
	}
	if err != nil {
		s.failed.Store(true)
		VideoDiagf("split MP4 range: %v", err)
	}
}

func (r *proxyRoute) openMP4Range(ctx context.Context, from, end int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.source, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, end))
	if r.headETag != "" && !strings.HasPrefix(r.headETag, "W/") {
		req.Header.Set("If-Range", r.headETag)
	}
	resp, err := fetch(r.client, req)
	if err != nil {
		return nil, err
	}
	want := fmt.Sprintf("bytes %d-%d/%d", from, end, r.headTotal)
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != want || resp.Header.Get("Content-Encoding") != "" {
		resp.Body.Close()
		return nil, fmt.Errorf("media: expected %s, got HTTP %d %q", want, resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	return resp.Body, nil
}
