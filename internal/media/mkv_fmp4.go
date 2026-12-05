package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Matroska / EBML Element IDs.
const (
	ebmlIDHeader   uint32 = 0x1A45DFA3
	ebmlIDSegment  uint32 = 0x18538067
	ebmlIDSeekHead uint32 = 0x114D9B74
	ebmlIDSeek     uint32 = 0x4DBB
	ebmlIDSeekID   uint32 = 0x53AB
	ebmlIDSeekPos  uint32 = 0x53AC

	ebmlIDInfo           uint32 = 0x1549A966
	ebmlIDTimestampScale uint32 = 0x2AD7B1
	ebmlIDDuration       uint32 = 0x4489

	ebmlIDTracks                uint32 = 0x1654AE6B
	ebmlIDTrackEntry            uint32 = 0xAE
	ebmlIDTrackNumber           uint32 = 0xD7
	ebmlIDTrackType             uint32 = 0x83
	ebmlIDFlagEnabled           uint32 = 0xB9
	ebmlIDFlagDefault           uint32 = 0x88
	ebmlIDDefaultDuration       uint32 = 0x23E383
	ebmlIDCodecID               uint32 = 0x86
	ebmlIDCodecPrivate          uint32 = 0x63A2
	ebmlIDVideo                 uint32 = 0xE0
	ebmlIDPixelWidth            uint32 = 0xB0
	ebmlIDPixelHeight           uint32 = 0xBA
	ebmlIDDisplayWidth          uint32 = 0x54B0
	ebmlIDDisplayHeight         uint32 = 0x54BA
	ebmlIDColour                uint32 = 0x55B0
	ebmlIDMatrixCoefficients    uint32 = 0x55B1
	ebmlIDColourRange           uint32 = 0x55B9
	ebmlIDTransferChar          uint32 = 0x55BA
	ebmlIDColourPrimaries       uint32 = 0x55BB
	ebmlIDMaxCLL                uint32 = 0x55BC
	ebmlIDMaxFALL               uint32 = 0x55BD
	ebmlIDMasteringMetadata     uint32 = 0x55D0
	ebmlIDPrimaryRChromaX       uint32 = 0x55D1 // ..0x55D8: R, G, B, white point x/y
	ebmlIDLuminanceMax          uint32 = 0x55D9
	ebmlIDLuminanceMin          uint32 = 0x55DA
	ebmlIDBlockAdditionMapping  uint32 = 0x41E4
	ebmlIDBlockAddIDType        uint32 = 0x41E7
	ebmlIDBlockAddIDExtraData   uint32 = 0x41ED
	ebmlIDAudio                 uint32 = 0xE1
	ebmlIDSamplingFreq          uint32 = 0xB5
	ebmlIDOutputSamplingFreq    uint32 = 0x78B5
	ebmlIDChannels              uint32 = 0x9F
	ebmlIDContentEncodings      uint32 = 0x6D80
	ebmlIDContentEncoding       uint32 = 0x6240
	ebmlIDContentCompression    uint32 = 0x5034
	ebmlIDContentCompAlgo       uint32 = 0x4254
	ebmlIDContentCompSettings   uint32 = 0x4255

	ebmlIDCues              uint32 = 0x1C53BB6B
	ebmlIDCuePoint          uint32 = 0xBB
	ebmlIDCueTime           uint32 = 0xB3
	ebmlIDCueTrackPositions uint32 = 0xB7
	ebmlIDCueTrack          uint32 = 0xF7
	ebmlIDCueClusterPos     uint32 = 0xF1

	ebmlIDCluster        uint32 = 0x1F43B675
	ebmlIDTimestamp      uint32 = 0xE7
	ebmlIDSimpleBlock    uint32 = 0xA3
	ebmlIDBlockGroup     uint32 = 0xA0
	ebmlIDBlock          uint32 = 0xA1
	ebmlIDBlockDuration  uint32 = 0x9B
	ebmlIDReferenceBlock uint32 = 0xFB

	ebmlIDTags        uint32 = 0x1254C367
	ebmlIDChapters    uint32 = 0x1043A770
	ebmlIDAttachments uint32 = 0x1941A469
)

const (
	mkvTimescale       = 90000
	mkvTargetSegSec    = 6.0
	mkvMaxSegBytes     = 48 << 20 // 48 MiB per remuxed segment safety cap
	mkvMaxElementFetch = 16 << 20 // 16 MiB cap for fetching Cues / Tracks
	mkvCuesInitialRead = 512 << 10
	ac3FrameSamples    = 1536

	// mkvProbeTimeout bounds reading a netdisk MKV's Tracks and Cues.
	mkvProbeTimeout = 20 * time.Second

	// A seek back replays the last few segments from RAM rather than the
	// netdisk: at most mkvSegCacheLen of them, mkvSegCacheBytes in all.
	mkvSegCacheLen   = 3
	mkvSegCacheBytes = 96 << 20
)

// ErrNeedsExternalPlayer is returned for a stream the built-in player cannot
// play right, such as an MKV whose only audio is TrueHD or DTS, or whose video
// is 10-bit H.264: an external player can.
var ErrNeedsExternalPlayer = errors.New("media: needs an external player")

// mkvPlan holds parsed Matroska metadata, prebuilt fMP4 init.mp4, and the
// byte-range segment table needed to stream any MKV as VOD HLS + fMP4.
type mkvPlan struct {
	life    context.Context
	source  string
	headers map[string]string
	client  *http.Client
	head    []byte
	total   int64

	timestampScale uint64
	durationSec    float64
	video          mkvTrack
	audio          *mkvTrack
	initMP4        []byte
	segments       []mkvSegment

	cacheMu sync.Mutex
	cache   []mkvFragment // least recently used first
	pending map[int]*mkvRemux
}

type mkvRemux struct {
	done chan struct{}
	data []byte
	err  error
}

type mkvFragment struct {
	idx  int
	data []byte
}

type mkvTrack struct {
	number          uint64
	trackType       uint64 // 1=video, 2=audio
	codecID         string
	mp4Codec        string // "hvc1", "avc1", "mp4a", "ac-3", "ec-3"
	codecPrivate    []byte
	defaultDuration uint64 // nanoseconds
	flagDefault     bool
	flagEnabled     bool

	// Video fields
	width        uint16
	height       uint16
	colour       *videoColour
	mastering    []byte // mdcv payload (SMPTE ST 2086)
	contentLight []byte // clli payload (MaxCLL, MaxFALL)
	dovi         []byte // DOVIDecoderConfigurationRecord
	doviBox      string // "dvcC" or "dvvC"

	// Audio fields
	sampleRate   uint32
	channels     uint16
	frameSamples uint32
	audioConfig  []byte // dac3/dec3 box read from the first frame

	// Optional ContentCompression header stripping (algo 3)
	stripPrefix []byte
}

type mkvCue struct {
	timeTicks uint64
	timeSec   float64
	absOffset int64
}

type mkvSegment struct {
	start    int64   // inclusive file byte offset
	end      int64   // exclusive file byte offset
	startSec float64
	duration float64
}

type mkvVideoSample struct {
	pts90k int64
	dts90k int64
	isSync bool
	data   []byte
}

type mkvAudioSample struct {
	ptsSample int64
	data      []byte
}

// isMKVHeader reports whether head starts with the EBML magic bytes (0x1A 0x45 0xDF 0xA3).
func isMKVHeader(head []byte) bool {
	return len(head) >= 4 && head[0] == 0x1A && head[1] == 0x45 && head[2] == 0xDF && head[3] == 0xA3
}

// newMKVPlan parses the EBML/Matroska structure from head (fetching Tracks or
// Cues via HTTP Range when they lie beyond head), builds init.mp4, and plans
// Cluster-aligned VOD HLS segments.
func newMKVPlan(ctx, life context.Context, client *http.Client, source string, hdrs map[string]string, head []byte, total int64) (*mkvPlan, error) {
	if !isMKVHeader(head) {
		return nil, errors.New("media: not an EBML/MKV stream")
	}
	if total <= 0 {
		total = int64(len(head))
	}

	// 1. Skip EBML header element and locate Segment.
	pos := 0
	var segDataOff int64 = -1
	var segEnd int64 = total
	for pos < len(head) {
		id, idLen, ok := readEBMLID(head[pos:])
		if !ok {
			return nil, errors.New("media: invalid EBML element ID")
		}
		size, szLen, unknown, ok := readEBMLVINT(head[pos+idLen:])
		if !ok {
			return nil, errors.New("media: invalid EBML element size")
		}
		hdrLen := idLen + szLen
		if id == ebmlIDSegment {
			segDataOff = int64(pos + hdrLen)
			if !unknown && segDataOff+int64(size) < segEnd {
				segEnd = segDataOff + int64(size)
			}
			break
		}
		if unknown {
			return nil, errors.New("media: unknown size before Segment")
		}
		next := pos + hdrLen + int(size)
		if next <= pos || next > len(head) {
			return nil, errors.New("media: EBML header extends beyond probe buffer")
		}
		pos = next
	}
	if segDataOff < 0 {
		return nil, errors.New("media: MKV Segment not found")
	}

	// 2. Scan top-level children of Segment present in head.
	seekPositions := make(map[uint32]int64)
	var extraSeekHeads []int64
	var infoPayload, tracksPayload, cuesPayload []byte
	var cuesAbsOffset int64 = -1
	var firstClusterOff int64 = -1

	scanOff := int(segDataOff)
	for scanOff < len(head) {
		id, idLen, ok := readEBMLID(head[scanOff:])
		if !ok {
			break
		}
		size, szLen, unknown, ok := readEBMLVINT(head[scanOff+idLen:])
		if !ok {
			break
		}
		hdrLen := idLen + szLen
		elemStart := int64(scanOff)
		if id == ebmlIDCluster {
			if firstClusterOff < 0 {
				firstClusterOff = elemStart
			}
			// Stop scanning head once we hit clusters unless we haven't seen Info/Tracks yet.
			if unknown {
				break
			}
		}
		if unknown {
			break
		}
		payStart := scanOff + hdrLen
		payEnd := payStart + int(size)
		if payEnd > len(head) {
			// Element starts in head but extends beyond it; record its position so we can fetch it if needed.
			if _, exists := seekPositions[id]; !exists {
				seekPositions[id] = elemStart
			}
			break
		}
		payload := head[payStart:payEnd]
		switch id {
		case ebmlIDSeekHead:
			parseMKVSeekHead(payload, segDataOff, seekPositions, &extraSeekHeads)
		case ebmlIDInfo:
			if infoPayload == nil {
				infoPayload = payload
			}
		case ebmlIDTracks:
			if tracksPayload == nil {
				tracksPayload = payload
			}
		case ebmlIDCues:
			if cuesPayload == nil {
				cuesPayload = payload
				cuesAbsOffset = elemStart
			}
		}
		scanOff = payEnd
	}

	fetchElem := func(targetID uint32, absOff int64) ([]byte, error) {
		return fetchMKVElement(ctx, client, source, hdrs, head, total, targetID, absOff)
	}

	// 3. Fetch Info / Tracks if they were outside head.
	if infoPayload == nil {
		if off, ok := seekPositions[ebmlIDInfo]; ok {
			b, err := fetchElem(ebmlIDInfo, off)
			if err == nil {
				infoPayload = b
			}
		}
	}
	if tracksPayload == nil {
		if off, ok := seekPositions[ebmlIDTracks]; ok {
			b, err := fetchElem(ebmlIDTracks, off)
			if err != nil {
				return nil, fmt.Errorf("media: fetch MKV Tracks: %w", err)
			}
			tracksPayload = b
		}
	}
	if tracksPayload == nil {
		return nil, errors.New("media: MKV Tracks element not found")
	}

	// Parse Info.
	timestampScale := uint64(1_000_000)
	var durationTicks float64
	if infoPayload != nil {
		ts, dur := parseMKVInfo(infoPayload)
		if ts > 0 {
			timestampScale = ts
		}
		durationTicks = dur
	}
	durationSec := durationTicks * float64(timestampScale) / 1e9

	// Parse Tracks and select primary supported video + audio track.
	tracks := parseMKVTracks(tracksPayload)
	videoTrack, audioTrack, err := selectMKVTracks(tracks)
	if err != nil {
		return nil, err
	}

	// 4. Fetch Cues if not already in head.
	if cuesPayload == nil {
		if off, ok := seekPositions[ebmlIDCues]; ok {
			cuesAbsOffset = off
			b, err := fetchElem(ebmlIDCues, off)
			if err == nil {
				cuesPayload = b
			}
		}
	}
	if cuesPayload == nil && len(extraSeekHeads) > 0 {
		for _, shOff := range extraSeekHeads {
			shPay, err := fetchElem(ebmlIDSeekHead, shOff)
			if err != nil {
				continue
			}
			var ignored []int64
			parseMKVSeekHead(shPay, segDataOff, seekPositions, &ignored)
			if off, ok := seekPositions[ebmlIDCues]; ok {
				cuesAbsOffset = off
				if b, err := fetchElem(ebmlIDCues, off); err == nil {
					cuesPayload = b
					break
				}
			}
		}
	}

	var cues []mkvCue
	if cuesPayload != nil {
		cues = parseMKVCues(cuesPayload, segDataOff, videoTrack.number, timestampScale)
	}
	// Fallback for unindexed MKVs (e.g. small/streamed files without Cues):
	// if the entire file is in head (or small), scan Cluster headers directly.
	if len(cues) == 0 && int64(len(head)) >= total && firstClusterOff >= 0 {
		cues = scanMKVClustersAsCues(head, firstClusterOff, timestampScale)
	}
	if len(cues) == 0 {
		return nil, errors.New("media: MKV has no Cues index")
	}

	// Determine upper bound of media Cluster bytes.
	mediaEnd := segEnd
	if cuesAbsOffset > cues[len(cues)-1].absOffset && cuesAbsOffset < mediaEnd {
		mediaEnd = cuesAbsOffset
	}
	for id, off := range seekPositions {
		if id == ebmlIDCues || id == ebmlIDTags || id == ebmlIDChapters || id == ebmlIDAttachments {
			if off > cues[len(cues)-1].absOffset && off < mediaEnd {
				mediaEnd = off
			}
		}
	}

	segments := buildMKVSegments(cues, mediaEnd, durationSec)
	if len(segments) == 0 {
		return nil, errors.New("media: MKV produced no playable segments")
	}

	// dac3/dec3 describe the stream as its frames do (sub-streams, Atmos,
	// blocks per frame), which only the first frame tells.
	if audioTrack != nil && (audioTrack.mp4Codec == "ac-3" || audioTrack.mp4Codec == "ec-3") {
		s := segments[0]
		if data, err := fetchMKVRange(ctx, client, source, hdrs, head, s.start, min(s.end, s.start+mkvCuesInitialRead)); err == nil {
			configureDolbyAudio(audioTrack, firstMKVFrame(data, audioTrack))
		}
	}

	// 5. Build ISO-BMFF init.mp4.
	initMP4, err := buildMKVInitMP4(videoTrack, audioTrack)
	if err != nil {
		return nil, fmt.Errorf("media: build MKV init.mp4: %w", err)
	}

	return &mkvPlan{
		life:           life,
		source:         source,
		headers:        hdrs,
		client:         client,
		head:           head,
		total:          total,
		timestampScale: timestampScale,
		durationSec:    durationSec,
		video:          videoTrack,
		audio:          audioTrack,
		initMP4:        initMP4,
		segments:       segments,
	}, nil
}

// masterPlaylist is the stream's one variant, declared with its codecs and
// video range so the player sets up HDR or Dolby Vision before it loads a
// segment.
func (p *mkvPlan) masterPlaylist() string {
	var total int64
	var dur, peak float64
	for _, s := range p.segments {
		total += s.end - s.start
		dur += s.duration
		peak = max(peak, float64(s.end-s.start)*8/s.duration)
	}
	avg := 1.0
	if dur > 0 {
		avg = max(avg, float64(total)*8/dur)
	}
	codecs := p.video.codecString()
	if p.audio != nil {
		codecs += "," + p.audio.codecString()
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=%q",
		int64(math.Ceil(max(peak, avg))), int64(math.Ceil(avg)), p.video.width, p.video.height, codecs)
	if s := p.video.supplementalCodecs(); s != "" {
		fmt.Fprintf(&b, ",SUPPLEMENTAL-CODECS=%q", s)
	}
	if vr := p.video.videoRange(); vr != "" {
		fmt.Fprintf(&b, ",VIDEO-RANGE=%s", vr)
	}
	b.WriteString("\nmedia.m3u8\n")
	return b.String()
}

// playlist generates the virtual VOD HLSv7 media playlist referencing
// init.mp4 and each mkv/<idx>.m4s segment.
func (p *mkvPlan) playlist() string {
	maxDur := 1.0
	for _, s := range p.segments {
		if s.duration > maxDur {
			maxDur = s.duration
		}
	}
	targetDur := int(math.Ceil(maxDur))
	if targetDur < 1 {
		targetDur = 1
	}

	var b strings.Builder
	b.Grow(256 + len(p.segments)*96)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i, seg := range p.segments {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", seg.duration)
		fmt.Fprintf(&b, "mkv/%d.m4s\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// serve handles HTTP requests for stream.m3u8 (the master playlist),
// media.m3u8, init.mp4, and mkv/<idx>.m4s.
func (p *mkvPlan) serve(ctx context.Context, w http.ResponseWriter, r *http.Request, leaf string) {
	switch {
	case leaf == "init.mp4":
		serveBytesWithRange(w, r, "video/mp4", p.initMP4)
		return
	case strings.HasPrefix(leaf, "stream"):
		serveBytesWithRange(w, r, "application/vnd.apple.mpegurl", []byte(p.masterPlaylist()))
		return
	case leaf == "media.m3u8":
		serveBytesWithRange(w, r, "application/vnd.apple.mpegurl", []byte(p.playlist()))
		return
	case strings.HasPrefix(leaf, "mkv/") && strings.HasSuffix(leaf, ".m4s"):
		idxStr := strings.TrimSuffix(strings.TrimPrefix(leaf, "mkv/"), ".m4s")
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 || idx >= len(p.segments) {
			http.NotFound(w, r)
			return
		}
		frag, err := p.remuxSegment(ctx, idx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		serveBytesWithRange(w, r, "video/iso.segment", frag)
		return
	default:
		http.NotFound(w, r)
	}
}

// remuxSegment fetches the MKV byte range for segment idx and remuxes its
// Clusters into an ISO-BMFF fMP4 fragment (moof + mdat), or takes it from
// the cache of the last few.
func (p *mkvPlan) remuxSegment(ctx context.Context, idx int) ([]byte, error) {
	p.cacheMu.Lock()
	for i, f := range p.cache {
		if f.idx == idx {
			copy(p.cache[i:], p.cache[i+1:])
			p.cache[len(p.cache)-1] = f
			p.cacheMu.Unlock()
			return f.data, nil
		}
	}
	job := p.pending[idx]
	if job == nil {
		if p.pending == nil {
			p.pending = make(map[int]*mkvRemux)
		}
		job = &mkvRemux{done: make(chan struct{})}
		p.pending[idx] = job
		go p.runRemux(idx, job)
	}
	p.cacheMu.Unlock()

	select {
	case <-job.done:
		return job.data, job.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	}

func (p *mkvPlan) runRemux(idx int, job *mkvRemux) {
	seg := p.segments[idx]
	data, err := fetchMKVRange(p.life, p.client, p.source, p.headers, p.head, seg.start, seg.end)
	if err == nil {
		job.data, err = p.remuxClustersToFMP4(data, uint32(idx+1))
	}
	job.err = err
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	delete(p.pending, idx)
	defer close(job.done)
	if err != nil {
		return
		}
	p.cache = append(p.cache, mkvFragment{idx: idx, data: job.data})
	size := 0
	for _, f := range p.cache {
		size += len(f.data)
	}
	for len(p.cache) > 1 && (len(p.cache) > mkvSegCacheLen || size > mkvSegCacheBytes) {
		size -= len(p.cache[0].data)
		p.cache[0] = mkvFragment{}
		p.cache = p.cache[1:]
	}
}

// ---------------------------------------------------------------------------
// EBML Low-Level Decoders
// ---------------------------------------------------------------------------

// readEBMLID reads a 1..4-byte EBML Element ID (keeping the leading 1-bit).
func readEBMLID(b []byte) (id uint32, n int, ok bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	width := bits.LeadingZeros8(b[0]) + 1
	if width > 4 || len(b) < width {
		return 0, 0, false
	}
	var v uint32
	for i := range width {
		v = (v << 8) | uint32(b[i])
	}
	return v, width, true
}

// readEBMLVINT reads a 1..8-byte EBML variable-length unsigned integer (masking
// off the leading 1-bit). unknown is true when all data bits are 1.
func readEBMLVINT(b []byte) (val uint64, n int, unknown bool, ok bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false, false
	}
	width := bits.LeadingZeros8(b[0]) + 1
	if width > 8 || len(b) < width {
		return 0, 0, false, false
	}
	mask := byte(0xFF >> width)
	v := uint64(b[0] & mask)
	for i := 1; i < width; i++ {
		v = (v << 8) | uint64(b[i])
	}
	allOnes := (uint64(1) << (7 * width)) - 1
	return v, width, v == allOnes, true
}

// readEBMLSignedVINT reads an EBML signed VINT (used for EBML lacing deltas).
func readEBMLSignedVINT(b []byte) (val int64, n int, ok bool) {
	u, width, _, valid := readEBMLVINT(b)
	if !valid {
		return 0, 0, false
	}
	bias := (int64(1) << (7*width - 1)) - 1
	return int64(u) - bias, width, true
}

func ebmlUint(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = (v << 8) | uint64(c)
	}
	return v
}

func ebmlFloat(b []byte) float64 {
	switch len(b) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	default:
		return 0
	}
}

func ebmlString(b []byte) string {
	return strings.TrimRight(string(b), "\x00")
}

// iterEBMLChildren iterates known-size child elements inside a container payload.
func iterEBMLChildren(data []byte, fn func(id uint32, payload []byte)) {
	for pos := 0; pos < len(data); {
		id, idLen, ok := readEBMLID(data[pos:])
		if !ok {
			return
		}
		size, szLen, unknown, ok := readEBMLVINT(data[pos+idLen:])
		if !ok || unknown {
			return
		}
		payStart := pos + idLen + szLen
		payEnd := payStart + int(size)
		if payEnd < payStart || payEnd > len(data) {
			return
		}
		fn(id, data[payStart:payEnd])
		pos = payEnd
	}
}

// ---------------------------------------------------------------------------
// Matroska Metadata Parsers (SeekHead, Info, Tracks, Cues)
// ---------------------------------------------------------------------------

func parseMKVSeekHead(data []byte, segDataOff int64, positions map[uint32]int64, extraSeekHeads *[]int64) {
	iterEBMLChildren(data, func(id uint32, payload []byte) {
		if id != ebmlIDSeek {
			return
		}
		var targetID uint32
		var relPos int64 = -1
		iterEBMLChildren(payload, func(cid uint32, cp []byte) {
			switch cid {
			case ebmlIDSeekID:
				if len(cp) >= 1 && len(cp) <= 4 {
					targetID = uint32(ebmlUint(cp))
				}
			case ebmlIDSeekPos:
				relPos = int64(ebmlUint(cp))
			}
		})
		if targetID == 0 || relPos < 0 {
			return
		}
		absOff := segDataOff + relPos
		if targetID == ebmlIDSeekHead {
			*extraSeekHeads = append(*extraSeekHeads, absOff)
			return
		}
		if _, exists := positions[targetID]; !exists {
			positions[targetID] = absOff
		}
	})
}

func parseMKVInfo(data []byte) (timestampScale uint64, duration float64) {
	timestampScale = 1_000_000
	iterEBMLChildren(data, func(id uint32, payload []byte) {
		switch id {
		case ebmlIDTimestampScale:
			if v := ebmlUint(payload); v > 0 {
				timestampScale = v
			}
		case ebmlIDDuration:
			duration = ebmlFloat(payload)
		}
	})
	return timestampScale, duration
}

func parseMKVTracks(data []byte) []mkvTrack {
	var tracks []mkvTrack
	iterEBMLChildren(data, func(id uint32, payload []byte) {
		if id != ebmlIDTrackEntry {
			return
		}
		tr := mkvTrack{
			flagDefault: true, // Matroska default is 1
			flagEnabled: true, // Matroska default is 1
			sampleRate:  8000, // Matroska default
			channels:    1,    // Matroska default
		}
		var dispW, dispH uint16
		var outSampleRate float64
		iterEBMLChildren(payload, func(cid uint32, cp []byte) {
			switch cid {
			case ebmlIDTrackNumber:
				tr.number = ebmlUint(cp)
			case ebmlIDTrackType:
				tr.trackType = ebmlUint(cp)
			case ebmlIDFlagEnabled:
				tr.flagEnabled = ebmlUint(cp) != 0
			case ebmlIDFlagDefault:
				tr.flagDefault = ebmlUint(cp) != 0
			case ebmlIDDefaultDuration:
				tr.defaultDuration = ebmlUint(cp)
			case ebmlIDCodecID:
				tr.codecID = ebmlString(cp)
			case ebmlIDCodecPrivate:
				tr.codecPrivate = append([]byte(nil), cp...)
			case ebmlIDBlockAdditionMapping:
				var typ uint64
				var extra []byte
				iterEBMLChildren(cp, func(bid uint32, bp []byte) {
					switch bid {
					case ebmlIDBlockAddIDType:
						typ = ebmlUint(bp)
					case ebmlIDBlockAddIDExtraData:
						extra = bp
					}
				})
				if box := string(binary.BigEndian.AppendUint32(nil, uint32(typ))); (box == "dvcC" || box == "dvvC") && len(extra) >= 5 {
					tr.dovi, tr.doviBox = append([]byte(nil), extra...), box
				}
			case ebmlIDVideo:
				iterEBMLChildren(cp, func(vid uint32, vp []byte) {
					switch vid {
					case ebmlIDPixelWidth:
						tr.width = uint16(ebmlUint(vp))
					case ebmlIDPixelHeight:
						tr.height = uint16(ebmlUint(vp))
					case ebmlIDDisplayWidth:
						dispW = uint16(ebmlUint(vp))
					case ebmlIDDisplayHeight:
						dispH = uint16(ebmlUint(vp))
					case ebmlIDColour:
						tr.colour, tr.mastering, tr.contentLight = parseMKVColour(vp)
					}
				})
			case ebmlIDAudio:
				iterEBMLChildren(cp, func(aid uint32, ap []byte) {
					switch aid {
					case ebmlIDSamplingFreq:
						if f := ebmlFloat(ap); f > 0 {
							tr.sampleRate = uint32(math.Round(f))
						}
					case ebmlIDOutputSamplingFreq:
						outSampleRate = ebmlFloat(ap)
					case ebmlIDChannels:
						if c := ebmlUint(ap); c > 0 {
							tr.channels = uint16(c)
						}
					}
				})
			case ebmlIDContentEncodings:
				iterEBMLChildren(cp, func(eid uint32, ep []byte) {
					if eid != ebmlIDContentEncoding {
						return
					}
					iterEBMLChildren(ep, func(ceid uint32, cep []byte) {
						if ceid != ebmlIDContentCompression {
							return
						}
						var algo uint64
						var settings []byte
						iterEBMLChildren(cep, func(ccid uint32, ccp []byte) {
							switch ccid {
							case ebmlIDContentCompAlgo:
								algo = ebmlUint(ccp)
							case ebmlIDContentCompSettings:
								settings = append([]byte(nil), ccp...)
							}
						})
						if algo == 3 && len(settings) > 0 {
							tr.stripPrefix = settings
						}
					})
				})
			}
		})
		if tr.width == 0 && dispW > 0 {
			tr.width = dispW
		}
		if tr.height == 0 && dispH > 0 {
			tr.height = dispH
		}
		_ = outSampleRate
		if tr.number > 0 {
			tracks = append(tracks, tr)
		}
	})
	return tracks
}

// parseMKVColour reads a Colour element: the colr description, unspecified
// (2) where it leaves a field out, and the mdcv and clli payloads it holds.
func parseMKVColour(data []byte) (c *videoColour, mdcv, clli []byte) {
	col := videoColour{primaries: 2, transfer: 2, matrix: 2}
	described := false
	var maxCLL, maxFALL uint64
	var md [10]float64 // R, G, B, white point x/y; luminance max, min
	iterEBMLChildren(data, func(id uint32, p []byte) {
		switch id {
		case ebmlIDColourPrimaries:
			if v := ebmlUint(p); v != 0 { // 0 is reserved
				col.primaries, described = uint16(v), true
			}
		case ebmlIDTransferChar:
			if v := ebmlUint(p); v != 0 {
				col.transfer, described = uint16(v), true
			}
		case ebmlIDMatrixCoefficients: // 0 is identity (RGB)
			col.matrix, described = uint16(ebmlUint(p)), true
		case ebmlIDColourRange:
			col.fullRange = ebmlUint(p) == 2
		case ebmlIDMaxCLL:
			maxCLL = ebmlUint(p)
		case ebmlIDMaxFALL:
			maxFALL = ebmlUint(p)
		case ebmlIDMasteringMetadata:
			iterEBMLChildren(p, func(mid uint32, mp []byte) {
				if mid >= ebmlIDPrimaryRChromaX && mid <= ebmlIDLuminanceMin {
					md[mid-ebmlIDPrimaryRChromaX] = ebmlFloat(mp)
				}
			})
		}
	})
	if described || col.fullRange {
		c = &col
	}
	if md[8] > 0 {
		// mdcv: G, B, R then white point in 0.00002 steps, luminance in
		// 0.0001 cd/m².
		chroma := func(v float64) uint16 { return uint16(min(math.Round(v/0.00002), 50000)) }
		for _, i := range []int{2, 3, 4, 5, 0, 1, 6, 7} {
			mdcv = binary.BigEndian.AppendUint16(mdcv, chroma(md[i]))
		}
		mdcv = binary.BigEndian.AppendUint32(mdcv, uint32(min(math.Round(md[8]*10000), math.MaxUint32)))
		mdcv = binary.BigEndian.AppendUint32(mdcv, uint32(min(math.Round(md[9]*10000), math.MaxUint32)))
	}
	if maxCLL > 0 || maxFALL > 0 {
		clli = binary.BigEndian.AppendUint16(nil, uint16(min(maxCLL, math.MaxUint16)))
		clli = binary.BigEndian.AppendUint16(clli, uint16(min(maxFALL, math.MaxUint16)))
	}
	return c, mdcv, clli
}

// doviProfile reads a DOVIDecoderConfigurationRecord's profile, level and
// base-layer compatibility (0 none, 1 HDR10, 2 SDR, 4 HLG).
func doviProfile(rec []byte) (profile, level, compat byte) {
	return rec[2] >> 1, (rec[2]&1)<<5 | rec[3]>>3, rec[4] >> 4
}

// codecString is the track's RFC 6381 codec, for the HLS CODECS attribute.
func (t *mkvTrack) codecString() string {
	cp := t.codecPrivate
	switch t.mp4Codec {
	case "hvc1":
		return "hvc1." + hevcCodecSuffix(cp)
	case "dvh1":
		profile, level, _ := doviProfile(t.dovi)
		return fmt.Sprintf("dvh1.%02d.%02d", profile, level)
	case "avc1":
		return fmt.Sprintf("avc1.%02x%02x%02x", cp[1], cp[2], cp[3])
	case "mp4a":
		aot := byte(2)
		if len(cp) > 0 && cp[0]>>3 != 0 && cp[0]>>3 != 31 {
			aot = cp[0] >> 3
		}
		return fmt.Sprintf("mp4a.40.%d", aot)
	}
	return t.mp4Codec // ac-3, ec-3
}

// supplementalCodecs names the Dolby Vision layer of a profile 8 stream,
// whose hvc1 base layer plays as HDR10, SDR or HLG without it.
func (t *mkvTrack) supplementalCodecs() string {
	if t.mp4Codec != "hvc1" || t.dovi == nil {
		return ""
	}
	_, level, compat := doviProfile(t.dovi)
	brand := map[byte]string{1: "db1p", 2: "db2g", 4: "db4h"}[compat]
	if brand == "" {
		return ""
	}
	return fmt.Sprintf("dvh1.08.%02d/%s", level, brand)
}

// videoRange is the HLS VIDEO-RANGE of the track, "" for SDR.
func (t *mkvTrack) videoRange() string {
	if t.dovi != nil {
		switch _, _, compat := doviProfile(t.dovi); compat {
		case 0, 1:
			return "PQ"
		case 4:
			return "HLG"
		}
	}
	if t.colour != nil {
		switch t.colour.transfer {
		case 16:
			return "PQ"
		case 18:
			return "HLG"
		}
	}
	return ""
}

func selectMKVTracks(tracks []mkvTrack) (video mkvTrack, audio *mkvTrack, err error) {
	var bestVideo *mkvTrack
	var bestAudio *mkvTrack
	var highBitAVC bool
	var otherAudio []string

	for i := range tracks {
		tr := tracks[i]
		if !tr.flagEnabled {
			continue
		}
		switch tr.trackType {
		case 1: // Video
			switch tr.codecID {
			case "V_MPEGH/ISO/HEVC":
				if len(tr.codecPrivate) < 23 {
					continue
				}
				tr.mp4Codec = "hvc1"
				lowerHEVCLevel(tr.codecPrivate, int(tr.width), int(tr.height))
				if tr.dovi != nil {
					// Profile 5 is Dolby Vision alone; profile 8 has a base
					// layer any HEVC decoder plays. Others (7's enhancement
					// layer) play here as their HDR10 base layer.
					switch profile, _, _ := doviProfile(tr.dovi); profile {
					case 5:
						tr.mp4Codec = "dvh1"
					case 8:
					default:
						tr.dovi, tr.doviBox = nil, ""
					}
				}
			case "V_MPEG4/ISO/AVC":
				if len(tr.codecPrivate) < 7 {
					continue
				}
				// High 10, High 4:2:2 and High 4:4:4: no hardware decodes them.
				if p := tr.codecPrivate[1]; p == 110 || p == 122 || p == 244 {
					highBitAVC = true
					continue
				}
				tr.mp4Codec = "avc1"
			default:
				continue
			}
			if tr.width == 0 || tr.height == 0 {
				continue
			}
			if bestVideo == nil || (tr.flagDefault && !bestVideo.flagDefault) {
				cp := tr
				bestVideo = &cp
			}
		case 2: // Audio
			switch {
			case tr.codecID == "A_AAC" || strings.HasPrefix(tr.codecID, "A_AAC/"):
				tr.mp4Codec = "mp4a"
				tr.frameSamples = aacFrameSamples
			case tr.codecID == "A_AC3":
				tr.mp4Codec = "ac-3"
				tr.frameSamples = ac3FrameSamples
			case tr.codecID == "A_EAC3":
				tr.mp4Codec = "ec-3"
				tr.frameSamples = ac3FrameSamples
			default:
				otherAudio = append(otherAudio, tr.codecID)
				continue
			}
			if tr.sampleRate == 0 {
				tr.sampleRate = 48000
			}
			if tr.channels == 0 {
				tr.channels = 2
			}
			if bestAudio == nil {
				cp := tr
				bestAudio = &cp
			} else if tr.flagDefault && !bestAudio.flagDefault {
				cp := tr
				bestAudio = &cp
			}
		}
	}

	if bestVideo == nil {
		if highBitAVC {
			return video, nil, fmt.Errorf("%w: MKV video is 10-bit (or 4:2:2/4:4:4) H.264", ErrNeedsExternalPlayer)
		}
		return video, nil, errors.New("media: MKV has no supported HEVC or H.264 video track")
	}
	if bestAudio == nil && len(otherAudio) > 0 {
		return video, nil, fmt.Errorf("%w: MKV audio is %s", ErrNeedsExternalPlayer, strings.Join(otherAudio, ", "))
	}
	return *bestVideo, bestAudio, nil
}

func parseMKVCues(data []byte, segDataOff int64, videoTrackNum uint64, timestampScale uint64) []mkvCue {
	var videoCues []mkvCue
	var allCues []mkvCue

	iterEBMLChildren(data, func(id uint32, payload []byte) {
		if id != ebmlIDCuePoint {
			return
		}
		var cueTime uint64
		var matchedPos int64 = -1
		var anyPos int64 = -1
		iterEBMLChildren(payload, func(cid uint32, cp []byte) {
			switch cid {
			case ebmlIDCueTime:
				cueTime = ebmlUint(cp)
			case ebmlIDCueTrackPositions:
				var trk uint64
				var clusterPos int64 = -1
				iterEBMLChildren(cp, func(tid uint32, tp []byte) {
					switch tid {
					case ebmlIDCueTrack:
						trk = ebmlUint(tp)
					case ebmlIDCueClusterPos:
						clusterPos = int64(ebmlUint(tp))
					}
				})
				if clusterPos >= 0 {
					if anyPos < 0 {
						anyPos = clusterPos
					}
					if trk == videoTrackNum && matchedPos < 0 {
						matchedPos = clusterPos
					}
				}
			}
		})
		timeSec := float64(cueTime) * float64(timestampScale) / 1e9
		if matchedPos >= 0 {
			videoCues = append(videoCues, mkvCue{
				timeTicks: cueTime,
				timeSec:   timeSec,
				absOffset: segDataOff + matchedPos,
			})
		}
		if anyPos >= 0 {
			allCues = append(allCues, mkvCue{
				timeTicks: cueTime,
				timeSec:   timeSec,
				absOffset: segDataOff + anyPos,
			})
		}
	})

	cues := videoCues
	if len(cues) == 0 {
		cues = allCues
	}
	if len(cues) == 0 {
		return nil
	}

	// Sort by byte offset and deduplicate cues pointing to the same Cluster.
	sort.Slice(cues, func(i, j int) bool {
		if cues[i].absOffset != cues[j].absOffset {
			return cues[i].absOffset < cues[j].absOffset
		}
		return cues[i].timeTicks < cues[j].timeTicks
	})
	dedup := cues[:0]
	for _, c := range cues {
		if len(dedup) > 0 && dedup[len(dedup)-1].absOffset == c.absOffset {
			continue
		}
		dedup = append(dedup, c)
	}
	return dedup
}

func scanMKVClustersAsCues(data []byte, startOff int64, timestampScale uint64) []mkvCue {
	var cues []mkvCue
	pos := int(startOff)
	for pos < len(data) {
		id, idLen, ok := readEBMLID(data[pos:])
		if !ok {
			break
		}
		size, szLen, unknown, ok := readEBMLVINT(data[pos+idLen:])
		if !ok {
			break
		}
		hdrLen := idLen + szLen
		if id == ebmlIDCluster {
			var clusterTime uint64
			payStart := pos + hdrLen
			payEnd := len(data)
			if !unknown && payStart+int(size) < payEnd {
				payEnd = payStart + int(size)
			}
			// Read the Cluster's Timestamp child (usually the first child).
			scan := payStart
			for scan < payEnd {
				cid, cidLen, ok := readEBMLID(data[scan:])
				if !ok {
					break
				}
				csize, cszLen, cunk, ok := readEBMLVINT(data[scan+cidLen:])
				if !ok || cunk {
					break
				}
				cPayStart := scan + cidLen + cszLen
				cPayEnd := cPayStart + int(csize)
				if cPayEnd > payEnd {
					break
				}
				if cid == ebmlIDTimestamp {
					clusterTime = ebmlUint(data[cPayStart:cPayEnd])
					break
				}
				scan = cPayEnd
			}
			cues = append(cues, mkvCue{
				timeTicks: clusterTime,
				timeSec:   float64(clusterTime) * float64(timestampScale) / 1e9,
				absOffset: int64(pos),
			})
		}
		if unknown {
			break
		}
		next := pos + hdrLen + int(size)
		if next <= pos || next > len(data) {
			break
		}
		pos = next
	}
	return cues
}

func buildMKVSegments(cues []mkvCue, mediaEnd int64, totalDurSec float64) []mkvSegment {
	if len(cues) == 0 {
		return nil
	}
	var segs []mkvSegment
	for i := 0; i < len(cues); {
		startCue := cues[i]
		j := i + 1
		for j < len(cues) {
			elapsed := cues[j].timeSec - startCue.timeSec
			spanBytes := cues[j].absOffset - startCue.absOffset
			if elapsed >= mkvTargetSegSec || spanBytes >= mkvMaxSegBytes {
				break
			}
			j++
		}
		var endOff int64
		var dur float64
		if j < len(cues) {
			endOff = cues[j].absOffset
			dur = cues[j].timeSec - startCue.timeSec
		} else {
			endOff = mediaEnd
			if totalDurSec > startCue.timeSec {
				dur = totalDurSec - startCue.timeSec
			} else if len(segs) > 0 {
				dur = segs[len(segs)-1].duration
			} else {
				dur = 2.0
			}
		}
		if dur < 0.05 {
			dur = 0.05
		}
		if endOff > startCue.absOffset {
			segs = append(segs, mkvSegment{
				start:    startCue.absOffset,
				end:      endOff,
				startSec: startCue.timeSec,
				duration: dur,
			})
		}
		i = j
	}
	return segs
}

// ---------------------------------------------------------------------------
// HTTP Range Fetch Helpers
// ---------------------------------------------------------------------------

func fetchMKVRange(ctx context.Context, client *http.Client, source string, hdrs map[string]string, head []byte, start, end int64) ([]byte, error) {
	if start < 0 || end <= start {
		return nil, errors.New("media: invalid MKV byte range")
	}
	if end <= int64(len(head)) {
		return head[start:end], nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	resp, err := fetch(client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("media: upstream HTTP %d", resp.StatusCode)
	}
	want := end - start
	if resp.StatusCode == http.StatusOK && start > 0 {
		if _, err := io.CopyN(io.Discard, resp.Body, start); err != nil {
			return nil, err
		}
	}
	if want > mkvMaxSegBytes {
		return io.ReadAll(io.LimitReader(resp.Body, want))
	}
	buf := make([]byte, want)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func fetchMKVElement(ctx context.Context, client *http.Client, source string, hdrs map[string]string, head []byte, total int64, targetID uint32, absOff int64) ([]byte, error) {
	if absOff < 0 || absOff >= total {
		return nil, errors.New("media: MKV element offset out of range")
	}
	initialEnd := absOff + mkvCuesInitialRead
	if initialEnd > total {
		initialEnd = total
	}
	buf, err := fetchMKVRange(ctx, client, source, hdrs, head, absOff, initialEnd)
	if err != nil {
		return nil, err
	}
	id, idLen, ok := readEBMLID(buf)
	if !ok || id != targetID {
		return nil, fmt.Errorf("media: unexpected EBML ID 0x%X at offset %d (want 0x%X)", id, absOff, targetID)
	}
	size, szLen, unknown, ok := readEBMLVINT(buf[idLen:])
	if !ok || unknown {
		return nil, errors.New("media: invalid MKV element size")
	}
	if size > mkvMaxElementFetch {
		return nil, errors.New("media: MKV metadata element too large")
	}
	hdrLen := idLen + szLen
	fullLen := int64(hdrLen) + int64(size)
	if int64(len(buf)) >= fullLen {
		return buf[hdrLen:fullLen], nil
	}
	remStart := absOff + int64(len(buf))
	remEnd := absOff + fullLen
	if remEnd > total {
		remEnd = total
	}
	more, err := fetchMKVRange(ctx, client, source, hdrs, head, remStart, remEnd)
	if err != nil {
		return nil, err
	}
	full := make([]byte, 0, len(buf)+len(more))
	full = append(full, buf...)
	full = append(full, more...)
	if len(full) < hdrLen {
		return nil, io.ErrUnexpectedEOF
	}
	return full[hdrLen:], nil
}

// ---------------------------------------------------------------------------
// Cluster / Block / Lacing Demuxer & fMP4 Fragment Remuxer
// ---------------------------------------------------------------------------

func isMKVTopLevelID(id uint32) bool {
	switch id {
	case ebmlIDCluster, ebmlIDCues, ebmlIDTags, ebmlIDSeekHead, ebmlIDInfo, ebmlIDTracks, ebmlIDChapters, ebmlIDAttachments:
		return true
	default:
		return false
	}
}

// walkMKVBlocks calls fn with each Block of the Clusters in data, in order,
// with its Cluster's timestamp, whether it is a SimpleBlock and, for a
// BlockGroup's, whether it references no other. data may end mid-Cluster.
func walkMKVBlocks(data []byte, fn func(blk []byte, clusterTime uint64, isSimple, groupKey bool)) {
	pos := 0
	for pos < len(data) {
		id, idLen, ok := readEBMLID(data[pos:])
		if !ok {
			break
		}
		size, szLen, unknown, ok := readEBMLVINT(data[pos+idLen:])
		if !ok {
			break
		}
		hdrLen := idLen + szLen
		payStart := pos + hdrLen
		if id != ebmlIDCluster {
			if id == ebmlIDCues || id == ebmlIDTags || id == ebmlIDChapters || id == ebmlIDAttachments {
				break
			}
			if unknown {
				break
			}
			next := payStart + int(size)
			if next <= pos || next > len(data) {
				break
			}
			pos = next
			continue
		}

		// Parse Cluster children.
		clusterEnd := len(data)
		if !unknown && payStart+int(size) < clusterEnd {
			clusterEnd = payStart + int(size)
		}
		var clusterTime uint64
		cpos := payStart
		for cpos < clusterEnd {
			cid, cidLen, ok := readEBMLID(data[cpos:])
			if !ok {
				break
			}
			if unknown && isMKVTopLevelID(cid) {
				clusterEnd = cpos
				break
			}
			csize, cszLen, cunk, ok := readEBMLVINT(data[cpos+cidLen:])
			if !ok || cunk {
				break
			}
			cPayStart := cpos + cidLen + cszLen
			cPayEnd := cPayStart + int(csize)
			if cPayEnd < cPayStart || cPayEnd > clusterEnd {
				break
			}
			cp := data[cPayStart:cPayEnd]
			switch cid {
			case ebmlIDTimestamp:
				clusterTime = ebmlUint(cp)
			case ebmlIDSimpleBlock:
				fn(cp, clusterTime, true, false)
			case ebmlIDBlockGroup:
				var blk []byte
				hasRef := false
				iterEBMLChildren(cp, func(bgID uint32, bgP []byte) {
					switch bgID {
					case ebmlIDBlock:
						blk = bgP
					case ebmlIDReferenceBlock:
						hasRef = true
					}
				})
				if len(blk) > 0 {
					fn(blk, clusterTime, false, !hasRef)
				}
			}
			cpos = cPayEnd
		}
		pos = clusterEnd
	}
}

// firstMKVFrame is the first frame of track in the Clusters of data, or nil.
func firstMKVFrame(data []byte, track *mkvTrack) []byte {
	var frame []byte
	walkMKVBlocks(data, func(blk []byte, _ uint64, _, _ bool) {
		num, n, _, ok := readEBMLVINT(blk)
		if frame != nil || !ok || num != track.number || len(blk) < n+3 {
			return
		}
		if fs := splitMKVLacedFrames(blk[n+3:], (blk[n+2]>>1)&0x03); len(fs) > 0 {
			frame = prependStripPrefix(track.stripPrefix, fs[0])
		}
	})
	return frame
}

func (p *mkvPlan) remuxClustersToFMP4(data []byte, seqNum uint32) ([]byte, error) {
	var videoSamps []mkvVideoSample
	var audioSamps []mkvAudioSample
	walkMKVBlocks(data, func(blk []byte, clusterTime uint64, isSimple, groupKey bool) {
		p.parseMKVBlock(blk, clusterTime, isSimple, groupKey, &videoSamps, &audioSamps)
	})

	if len(videoSamps) == 0 {
		return nil, errors.New("media: MKV segment has no video samples")
	}

	// Compute monotonic DTS for video samples from sorted PTS order (exact for
	// closed-GOP B-frame streams where Matroska stores frames in decode order).
	sortedPTS := make([]int64, len(videoSamps))
	for i, s := range videoSamps {
		sortedPTS[i] = s.pts90k
	}
	sort.Slice(sortedPTS, func(i, j int) bool { return sortedPTS[i] < sortedPTS[j] })
	for i := range videoSamps {
		dts := sortedPTS[i]
		if i > 0 && dts <= videoSamps[i-1].dts90k {
			dts = videoSamps[i-1].dts90k + 1
		}
		videoSamps[i].dts90k = dts
	}

	// Compute per-sample video durations in 90 kHz ticks.
	var defaultDur uint32 = 3000 // 30fps fallback
	if p.video.defaultDuration > 0 {
		if d := uint32(math.Round(float64(p.video.defaultDuration) * mkvTimescale / 1e9)); d > 0 {
			defaultDur = d
		}
	}
	vDurs := make([]uint32, len(videoSamps))
	lastValidDur := defaultDur
	for i := 0; i < len(videoSamps)-1; i++ {
		d := videoSamps[i+1].dts90k - videoSamps[i].dts90k
		if d > 0 && d < mkvTimescale*10 {
			vDurs[i] = uint32(d)
			lastValidDur = uint32(d)
		} else {
			vDurs[i] = lastValidDur
		}
	}
	// The last sample lasts one frame. The next segment's first DTS is its
	// lowest PTS, which for an open GOP is a leading B-frame's, before the
	// keyframe its cue names: running up to the cue overlapped the two.
	vDurs[len(vDurs)-1] = lastValidDur

	var vPayloadLen, aPayloadLen int
	for _, s := range videoSamps {
		vPayloadLen += len(s.data)
	}
	useAudio := p.audio != nil && p.audio.sampleRate > 0 && len(audioSamps) > 0
	if useAudio {
		for _, s := range audioSamps {
			aPayloadLen += len(s.data)
		}
	}

	var vBaseDTS uint64
	if videoSamps[0].dts90k > 0 {
		vBaseDTS = uint64(videoSamps[0].dts90k)
	}
	var aBaseDTS uint64
	if useAudio && audioSamps[0].ptsSample > 0 {
		aBaseDTS = uint64(audioSamps[0].ptsSample)
	}

	buildMoof := func(vDataOffset, aDataOffset int32) []byte {
		var moofBody bytes.Buffer
		moofBody.Write(buildMP4FullBox("mfhd", 0, 0, uint32Bytes(seqNum)))

		// Video traf (track 1).
		var vTraf bytes.Buffer
		vTraf.Write(buildMP4FullBox("tfhd", 0, 0x020000, uint32Bytes(1)))
		vTraf.Write(buildMP4FullBox("tfdt", 1, 0, uint64Bytes(vBaseDTS)))

		var vTrun bytes.Buffer
		_ = binary.Write(&vTrun, binary.BigEndian, uint32(len(videoSamps)))
		_ = binary.Write(&vTrun, binary.BigEndian, vDataOffset)
		for i, s := range videoSamps {
			flags := uint32(0x01010000) // non-sync
			if s.isSync {
				flags = 0x02000000 // sync sample
			}
			cto := int32(s.pts90k - s.dts90k)
			_ = binary.Write(&vTrun, binary.BigEndian, vDurs[i])
			_ = binary.Write(&vTrun, binary.BigEndian, uint32(len(s.data)))
			_ = binary.Write(&vTrun, binary.BigEndian, flags)
			_ = binary.Write(&vTrun, binary.BigEndian, cto)
		}
		vTraf.Write(buildMP4FullBox("trun", 1, 0x000F01, vTrun.Bytes()))
		moofBody.Write(buildMP4Box("traf", vTraf.Bytes()))

		// Audio traf (track 2).
		if useAudio {
			var aTraf bytes.Buffer
			var aTfhd [8]byte
			binary.BigEndian.PutUint32(aTfhd[0:4], 2)
			binary.BigEndian.PutUint32(aTfhd[4:8], 0x02000000)
			aTraf.Write(buildMP4FullBox("tfhd", 0, 0x020020, aTfhd[:]))
			aTraf.Write(buildMP4FullBox("tfdt", 1, 0, uint64Bytes(aBaseDTS)))

			frameDur := p.audio.frameSamples
			if frameDur == 0 {
				frameDur = aacFrameSamples
			}
			var aTrun bytes.Buffer
			_ = binary.Write(&aTrun, binary.BigEndian, uint32(len(audioSamps)))
			_ = binary.Write(&aTrun, binary.BigEndian, aDataOffset)
			for _, s := range audioSamps {
				_ = binary.Write(&aTrun, binary.BigEndian, frameDur)
				_ = binary.Write(&aTrun, binary.BigEndian, uint32(len(s.data)))
			}
			aTraf.Write(buildMP4FullBox("trun", 0, 0x000301, aTrun.Bytes()))
			moofBody.Write(buildMP4Box("traf", aTraf.Bytes()))
		}

		return buildMP4Box("moof", moofBody.Bytes())
	}

	probeMoof := buildMoof(0, 0)
	moofSize := int32(len(probeMoof))
	vOffset := moofSize + 8
	aOffset := moofSize + 8 + int32(vPayloadLen)
	moof := buildMoof(vOffset, aOffset)

	totalMdat := 8 + vPayloadLen + aPayloadLen
	out := make([]byte, 0, len(moof)+totalMdat)
	out = append(out, moof...)
	var mdatHdr [8]byte
	binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(totalMdat))
	copy(mdatHdr[4:8], "mdat")
	out = append(out, mdatHdr[:]...)
	for _, s := range videoSamps {
		out = append(out, s.data...)
	}
	if useAudio {
		for _, s := range audioSamps {
			out = append(out, s.data...)
		}
	}
	return out, nil
}

func (p *mkvPlan) parseMKVBlock(blk []byte, clusterTime uint64, isSimple, blockGroupKey bool, videoSamps *[]mkvVideoSample, audioSamps *[]mkvAudioSample) {
	trackNum, tnLen, _, ok := readEBMLVINT(blk)
	if !ok || len(blk) < tnLen+3 {
		return
	}
	isVideo := trackNum == p.video.number
	isAudio := p.audio != nil && trackNum == p.audio.number
	if !isVideo && !isAudio {
		return
	}

	relTime := int16(binary.BigEndian.Uint16(blk[tnLen : tnLen+2]))
	flags := blk[tnLen+2]
	isKey := blockGroupKey
	if isSimple {
		isKey = (flags & 0x80) != 0
	}
	lacing := (flags >> 1) & 0x03
	frames := splitMKVLacedFrames(blk[tnLen+3:], lacing)
	if len(frames) == 0 {
		return
	}

	ptsNS := (int64(clusterTime) + int64(relTime)) * int64(p.timestampScale)

	if isVideo {
		frameStepNS := int64(p.video.defaultDuration)
		for i, f := range frames {
			if len(f) == 0 {
				continue
			}
			f = prependStripPrefix(p.video.stripPrefix, f)
			fPTSNS := ptsNS + int64(i)*frameStepNS
			pts90k := int64(math.Round(float64(fPTSNS) * mkvTimescale / 1e9))
			*videoSamps = append(*videoSamps, mkvVideoSample{
				pts90k: pts90k,
				isSync: isKey && i == 0,
				data:   f,
			})
		}
		return
	}

	// Audio frames
	baseSample := int64(math.Round(float64(ptsNS) * float64(p.audio.sampleRate) / 1e9))
	step := int64(p.audio.frameSamples)
	if step == 0 {
		step = aacFrameSamples
	}
	for i, f := range frames {
		if len(f) == 0 {
			continue
		}
		f = prependStripPrefix(p.audio.stripPrefix, f)
		*audioSamps = append(*audioSamps, mkvAudioSample{
			ptsSample: baseSample + int64(i)*step,
			data:      f,
		})
	}
}

func prependStripPrefix(prefix, frame []byte) []byte {
	if len(prefix) == 0 {
		return frame
	}
	out := make([]byte, len(prefix)+len(frame))
	copy(out, prefix)
	copy(out[len(prefix):], frame)
	return out
}

// splitMKVLacedFrames extracts individual frames from a Matroska Block payload
// according to lacing mode: 0=none, 1=Xiph, 2=fixed-size, 3=EBML.
func splitMKVLacedFrames(payload []byte, lacing byte) [][]byte {
	if len(payload) == 0 {
		return nil
	}
	if lacing == 0 {
		return [][]byte{payload}
	}
	numFrames := int(payload[0]) + 1
	pos := 1
	if numFrames <= 1 {
		if pos < len(payload) {
			return [][]byte{payload[pos:]}
		}
		return nil
	}

	sizes := make([]int, numFrames)
	switch lacing {
	case 1: // Xiph lacing
		for i := 0; i < numFrames-1; i++ {
			var sz int
			for {
				if pos >= len(payload) {
					return nil
				}
				b := int(payload[pos])
				pos++
				sz += b
				if b != 0xFF {
					break
				}
			}
			sizes[i] = sz
		}
		rem := len(payload) - pos
		var sum int
		for i := 0; i < numFrames-1; i++ {
			sum += sizes[i]
		}
		if sum > rem {
			return nil
		}
		sizes[numFrames-1] = rem - sum

	case 2: // Fixed-size lacing
		rem := len(payload) - pos
		if rem <= 0 || rem%numFrames != 0 {
			return nil
		}
		each := rem / numFrames
		for i := range sizes {
			sizes[i] = each
		}

	case 3: // EBML lacing
		first, n, _, ok := readEBMLVINT(payload[pos:])
		if !ok {
			return nil
		}
		pos += n
		cur := int64(first)
		sizes[0] = int(cur)
		for i := 1; i < numFrames-1; i++ {
			delta, dn, ok := readEBMLSignedVINT(payload[pos:])
			if !ok {
				return nil
			}
			pos += dn
			cur += delta
			if cur < 0 {
				return nil
			}
			sizes[i] = int(cur)
		}
		rem := len(payload) - pos
		var sum int
		for i := 0; i < numFrames-1; i++ {
			sum += sizes[i]
		}
		if sum > rem {
			return nil
		}
		sizes[numFrames-1] = rem - sum

	default:
		return nil
	}

	frames := make([][]byte, 0, numFrames)
	for _, sz := range sizes {
		if sz < 0 || pos+sz > len(payload) {
			return nil
		}
		frames = append(frames, payload[pos:pos+sz])
		pos += sz
	}
	return frames
}

// ---------------------------------------------------------------------------
// ISO-BMFF init.mp4 Builder for MKV (HEVC/AVC + AAC/AC-3/E-AC-3)
// ---------------------------------------------------------------------------

func buildMKVInitMP4(video mkvTrack, audio *mkvTrack) ([]byte, error) {
	var ftypBody bytes.Buffer
	ftypBody.WriteString("isom")
	_ = binary.Write(&ftypBody, binary.BigEndian, uint32(1))
	ftypBody.WriteString("isomiso5iso6mp41cmfc")
	ftyp := buildMP4Box("ftyp", ftypBody.Bytes())

	nextTrackID := uint32(2)
	if audio != nil {
		nextTrackID = 3
	}
	mvhd := buildMVHD(mkvTimescale, nextTrackID)

	videoTrak, err := buildMKVVideoTrak(1, mkvTimescale, video)
	if err != nil {
		return nil, err
	}

	var mvexBody bytes.Buffer
	mvexBody.Write(buildTREX(1, 0, 0, 0))

	var moovBody bytes.Buffer
	moovBody.Write(mvhd)
	moovBody.Write(videoTrak)

	if audio != nil {
		audioTrak := buildMKVAudioTrak(2, *audio)
		moovBody.Write(audioTrak)
		frameDur := audio.frameSamples
		if frameDur == 0 {
			frameDur = aacFrameSamples
		}
		mvexBody.Write(buildTREX(2, frameDur, 0, 0x02000000))
	}

	moovBody.Write(buildMP4Box("mvex", mvexBody.Bytes()))
	moov := buildMP4Box("moov", moovBody.Bytes())

	out := make([]byte, 0, len(ftyp)+len(moov))
	out = append(out, ftyp...)
	out = append(out, moov...)
	return out, nil
}

func buildMKVVideoTrak(trackID, timescale uint32, v mkvTrack) ([]byte, error) {
	var config []byte
	switch v.mp4Codec {
	case "hvc1", "dvh1":
		config = buildMP4Box("hvcC", v.codecPrivate)
	case "avc1":
		config = buildMP4Box("avcC", v.codecPrivate)
	default:
		return nil, fmt.Errorf("media: unsupported video codec %s", v.mp4Codec)
	}
	boxes := [][]byte{config, v.colour.colrBox()}
	if v.mastering != nil {
		boxes = append(boxes, buildMP4Box("mdcv", v.mastering))
	}
	if v.contentLight != nil {
		boxes = append(boxes, buildMP4Box("clli", v.contentLight))
	}
	if v.dovi != nil {
		boxes = append(boxes, buildMP4Box(v.doviBox, v.dovi))
	}
	return buildVideoTrak(trackID, timescale, v.mp4Codec, v.width, v.height, boxes...), nil
}

func buildMKVAudioTrak(trackID uint32, a mkvTrack) []byte {
	var entry bytes.Buffer
	entry.Write(make([]byte, 6))                         // reserved
	_ = binary.Write(&entry, binary.BigEndian, uint16(1)) // data_reference_index
	entry.Write(make([]byte, 8))                         // reserved
	_ = binary.Write(&entry, binary.BigEndian, a.channels)
	_ = binary.Write(&entry, binary.BigEndian, uint16(16)) // samplesize
	entry.Write(make([]byte, 4))                           // pre_defined + reserved
	_ = binary.Write(&entry, binary.BigEndian, a.sampleRate<<16)

	switch {
	case a.audioConfig != nil:
		entry.Write(a.audioConfig)
	case a.mp4Codec == "mp4a":
		asc := a.codecPrivate
		if len(asc) < 2 {
			asc = synthesizeAACASC(a.sampleRate, a.channels)
		}
		entry.Write(buildESDSBytes(asc))
	case a.mp4Codec == "ac-3":
		entry.Write(buildDAC3(a.sampleRate, a.channels))
	case a.mp4Codec == "ec-3":
		entry.Write(buildDEC3(a.sampleRate, a.channels))
	}

	var minf bytes.Buffer
	minf.Write(buildMP4FullBox("smhd", 0, 0, make([]byte, 4)))
	minf.Write(buildDINF())
	minf.Write(buildEmptySampleTables(buildMP4Box(a.mp4Codec, entry.Bytes())))

	var mdia bytes.Buffer
	mdia.Write(buildMDHD(a.sampleRate))
	mdia.Write(buildHDLR("soun", "SoundHandler"))
	mdia.Write(buildMP4Box("minf", minf.Bytes()))

	var trak bytes.Buffer
	trak.Write(buildTKHD(trackID, 0x0100, 0, 0))
	trak.Write(buildMP4Box("mdia", mdia.Bytes()))
	return buildMP4Box("trak", trak.Bytes())
}

func synthesizeAACASC(sampleRate uint32, channels uint16) []byte {
	freqIdx := byte(3) // 48000 Hz default
	for i, sr := range aacSampleRates {
		if sr == sampleRate {
			freqIdx = byte(i)
			break
		}
	}
	chanCfg := byte(channels)
	if channels == 8 {
		chanCfg = 7
	}
	if chanCfg == 0 || chanCfg > 7 {
		chanCfg = 2
	}
	const aot = byte(2) // AAC-LC
	return []byte{
		(aot << 3) | ((freqIdx >> 1) & 0x07),
		((freqIdx & 0x01) << 7) | ((chanCfg & 0x0F) << 3),
	}
}

func buildESDSBytes(asc []byte) []byte {
	slCfg := []byte{0x06, 0x01, 0x02}
	decSpec := make([]byte, 2+len(asc))
	decSpec[0] = 0x05
	decSpec[1] = byte(len(asc))
	copy(decSpec[2:], asc)

	var decCfg bytes.Buffer
	decCfg.WriteByte(0x04)
	decCfg.WriteByte(byte(13 + len(decSpec)))
	decCfg.WriteByte(0x40) // MPEG-4 Audio
	decCfg.WriteByte(0x15) // AudioStream
	decCfg.Write([]byte{0, 0, 0})
	_ = binary.Write(&decCfg, binary.BigEndian, uint32(128000))
	_ = binary.Write(&decCfg, binary.BigEndian, uint32(128000))
	decCfg.Write(decSpec)

	var es bytes.Buffer
	es.WriteByte(0x03)
	es.WriteByte(byte(3 + decCfg.Len() + len(slCfg)))
	_ = binary.Write(&es, binary.BigEndian, uint16(2))
	es.WriteByte(0x00)
	es.Write(decCfg.Bytes())
	es.Write(slCfg)
	return buildMP4FullBox("esds", 0, 0, es.Bytes())
}

func ac3FSCod(sampleRate uint32) byte {
	switch sampleRate {
	case 44100:
		return 1
	case 32000:
		return 2
	default:
		return 0 // 48000 Hz
	}
}

func ac3ACModAndLFE(channels uint16) (acmod byte, lfeon byte) {
	switch {
	case channels <= 1:
		return 1, 0 // 1/0 (mono)
	case channels == 2:
		return 2, 0 // 2/0 (stereo)
	case channels >= 6:
		return 7, 1 // 3/2 + LFE (5.1)
	default:
		return 7, 0
	}
}

// buildDAC3 builds a minimal ETSI TS 102 366 AC3SpecificBox (3 bytes).
func buildDAC3(sampleRate uint32, channels uint16) []byte {
	fscod := ac3FSCod(sampleRate)
	const bsid = byte(8)
	const bsmod = byte(0)
	acmod, lfeon := ac3ACModAndLFE(channels)
	const bitRateCode = byte(15) // 448 kbps
	val := (uint32(fscod) << 22) |
		(uint32(bsid) << 17) |
		(uint32(bsmod) << 14) |
		(uint32(acmod) << 11) |
		(uint32(lfeon) << 10) |
		(uint32(bitRateCode) << 5)
	return buildMP4Box("dac3", []byte{byte(val >> 16), byte(val >> 8), byte(val)})
}

// buildDEC3 builds a minimal ETSI TS 102 366 EC3SpecificBox (5 bytes).
func buildDEC3(sampleRate uint32, channels uint16) []byte {
	fscod := ac3FSCod(sampleRate)
	const bsid = byte(16)
	const bsmod = byte(0)
	acmod, lfeon := ac3ACModAndLFE(channels)
	const dataRate = uint16(640) // kbps
	hdr := (dataRate << 3) | 0   // num_ind_sub = 0 (meaning 1 independent substream)
	sub := (uint32(fscod) << 22) |
		(uint32(bsid) << 17) |
		(uint32(bsmod) << 12) |
		(uint32(acmod) << 9) |
		(uint32(lfeon) << 8)
	return buildMP4Box("dec3", []byte{
		byte(hdr >> 8), byte(hdr),
		byte(sub >> 16), byte(sub >> 8), byte(sub),
	})
}

// ---------------------------------------------------------------------------
// AC-3 / E-AC-3 syncframes (ETSI TS 102 366 4.4.2, E.1.2)
// ---------------------------------------------------------------------------

var ac3SampleRates = [3]uint32{48000, 44100, 32000}

// ac3Syncframe is what a syncframe's header tells of its (sub)stream.
type ac3Syncframe struct {
	eac3        bool
	strmtyp     uint8 // E-AC-3: 0 independent, 1 dependent, 2 converted from AC-3
	substreamID uint8
	size        int // E-AC-3 only
	fscod       uint8
	sampleRate  uint32
	blocks      int // of 256 samples
	acmod       uint8
	lfeon       uint8
	bsid        uint8
	bsmod       uint8
	frmsizecod  uint8 // AC-3 only
	chanmap     uint16
	hasChanmap  bool
	joc         bool // flag_ec3_extension_type_a: Dolby Atmos
	complexity  uint8
}

func parseAC3Syncframe(f []byte) (h ac3Syncframe, ok bool) {
	if len(f) < 8 || f[0] != 0x0B || f[1] != 0x77 {
		return h, false
	}
	if f[5]>>3 > 10 {
		return parseEAC3Syncframe(f)
	}
	h.fscod, h.frmsizecod = f[4]>>6, f[4]&0x3F
	h.bsid, h.bsmod = f[5]>>3, f[5]&0x07
	if h.fscod == 3 {
		return h, false
	}
	h.sampleRate, h.blocks = ac3SampleRates[h.fscod], 6
	b := &bitFields{br: bitReader{data: f[6:]}}
	h.acmod = uint8(b.u(3))
	if h.acmod&1 != 0 && h.acmod != 1 {
		b.skip(2) // cmixlev
	}
	if h.acmod&4 != 0 {
		b.skip(2) // surmixlev
	}
	if h.acmod == 2 {
		b.skip(2) // dsurmod
	}
	h.lfeon = uint8(b.u(1))
	return h, b.err == nil
}

func parseEAC3Syncframe(f []byte) (h ac3Syncframe, ok bool) {
	h.eac3 = true
	b := &bitFields{br: bitReader{data: f[2:]}}
	h.strmtyp = uint8(b.u(2))
	h.substreamID = uint8(b.u(3))
	h.size = (int(b.u(11)) + 1) * 2
	h.fscod = uint8(b.u(2))
	numblkscod := uint64(3)
	if h.fscod == 3 {
		fscod2 := b.u(2)
		if fscod2 == 3 {
			return h, false
		}
		h.sampleRate = ac3SampleRates[fscod2] / 2
	} else {
		numblkscod = b.u(2)
		h.sampleRate = ac3SampleRates[h.fscod]
	}
	h.blocks = [4]int{1, 2, 3, 6}[numblkscod]
	h.acmod = uint8(b.u(3))
	h.lfeon = uint8(b.u(1))
	h.bsid = uint8(b.u(5))
	programs := 1
	if h.acmod == 0 { // 1+1: two mono programs
		programs = 2
	}
	for range programs {
		b.skip(5) // dialnorm
		if b.u(1) == 1 {
			b.skip(8) // compr
		}
	}
	if h.strmtyp == 1 && b.u(1) == 1 {
		h.chanmap, h.hasChanmap = uint16(b.u(16)), true
	}
	if b.u(1) == 1 { // mixmdate
		if h.acmod > 2 {
			b.skip(2) // dmixmod
		}
		if h.acmod&1 != 0 && h.acmod > 2 {
			b.skip(6) // ltrtcmixlev, lorocmixlev
		}
		if h.acmod&4 != 0 {
			b.skip(6) // ltrtsurmixlev, lorosurmixlev
		}
		if h.lfeon == 1 && b.u(1) == 1 {
			b.skip(5) // lfemixlevcod
		}
		if h.strmtyp == 0 {
			for range programs {
				if b.u(1) == 1 {
					b.skip(6) // pgmscl
				}
			}
			if b.u(1) == 1 {
				b.skip(6) // extpgmscl
			}
			switch b.u(2) { // mixdef
			case 1:
				b.skip(5)
			case 2:
				b.skip(12)
			case 3:
				b.skip(8 * (int(b.u(5)) + 2))
			}
			if h.acmod < 2 {
				for range programs {
					if b.u(1) == 1 {
						b.skip(14) // panmean, paninfo
					}
				}
			}
			if b.u(1) == 1 { // frmmixcfginfoe
				if numblkscod == 0 {
					b.skip(5)
				} else {
					for range h.blocks {
						if b.u(1) == 1 {
							b.skip(5)
						}
					}
				}
			}
		}
	}
	if b.u(1) == 1 { // infomdate
		h.bsmod = uint8(b.u(3))
		b.skip(2) // copyrightb, origbs
		if h.acmod == 2 {
			b.skip(4) // dsurmod, dheadphonmod
		}
		if h.acmod >= 6 {
			b.skip(2) // dsurexmod
		}
		for range programs {
			if b.u(1) == 1 {
				b.skip(8) // mixlevel, roomtyp, adconvtyp
			}
		}
		if h.fscod < 3 {
			b.skip(1) // sourcefscod
		}
	}
	if h.strmtyp == 0 && numblkscod != 3 {
		b.skip(1) // convsync
	}
	if h.strmtyp == 2 && (numblkscod == 3 || b.u(1) == 1) {
		b.skip(6) // frmsizecod
	}
	if b.u(1) == 1 { // addbsie
		addbsil := b.u(6)
		b.skip(7)
		if h.joc = b.u(1) == 1; h.joc && addbsil >= 1 {
			h.complexity = uint8(b.u(8))
		}
	}
	return h, b.err == nil && h.size <= len(f)
}

// configureDolbyAudio sets a's dac3 or dec3, sample rate and samples per
// frame from its first frame: an independent substream, then the dependent
// ones that add channels (7.1), maybe more syncframes. A frame that does not
// parse leaves a as it is, with the boxes its channel count implies.
func configureDolbyAudio(a *mkvTrack, frame []byte) {
	first, ok := parseAC3Syncframe(frame)
	if !ok || first.strmtyp == 1 {
		return
	}
	if !first.eac3 {
		var w bitWriter
		w.put(uint64(first.fscod), 2)
		w.put(uint64(first.bsid), 5)
		w.put(uint64(first.bsmod), 3)
		w.put(uint64(first.acmod), 3)
		w.put(uint64(first.lfeon), 1)
		w.put(uint64(first.frmsizecod>>1), 5) // bit_rate_code
		w.put(0, 5)
		a.mp4Codec, a.audioConfig = "ac-3", buildMP4Box("dac3", w.buf)
		a.sampleRate, a.frameSamples = first.sampleRate, ac3FrameSamples
		return
	}

	var numDep, chanLoc uint64
	samples, size, independent := 0, 0, 0
	for size < len(frame) {
		h, ok := parseAC3Syncframe(frame[size:])
		if !ok || !h.eac3 {
			break
		}
		size += h.size
		switch {
		case h.strmtyp != 1 && h.substreamID == 0:
			independent++
			samples += h.blocks * 256
		case h.strmtyp == 1 && independent == 1:
			// chan_loc as FFmpeg writes it.
			numDep++
			if h.hasChanmap {
				chanLoc |= uint64(h.chanmap>>5) & 0x1F
			} else {
				chanLoc |= uint64(h.acmod)
			}
		}
	}
	dataRate := uint64(size) * 8 * uint64(first.sampleRate) / uint64(samples) / 1000

	var w bitWriter
	w.put(dataRate, 13)
	w.put(0, 3) // num_ind_sub - 1
	w.put(uint64(first.fscod), 2)
	w.put(uint64(first.bsid), 5)
	w.put(0, 2) // reserved, asvc
	w.put(uint64(first.bsmod), 3)
	w.put(uint64(first.acmod), 3)
	w.put(uint64(first.lfeon), 1)
	w.put(0, 3)
	w.put(numDep, 4)
	if numDep > 0 {
		w.put(chanLoc, 9)
	} else {
		w.put(0, 1)
	}
	if first.joc {
		w.put(0, 7)
		w.put(1, 1) // flag_ec3_extension_type_a
		w.put(uint64(first.complexity), 8)
	}
	a.mp4Codec, a.audioConfig = "ec-3", buildMP4Box("dec3", w.buf)
	a.sampleRate, a.frameSamples = first.sampleRate, uint32(samples)
}

// bitWriter appends fields MSB first.
type bitWriter struct {
	buf []byte
	n   int
}

func (w *bitWriter) put(v uint64, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>i&1 == 1 {
			w.buf[len(w.buf)-1] |= 0x80 >> (w.n % 8)
		}
		w.n++
	}
}
