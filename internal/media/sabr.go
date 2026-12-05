package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sabrMaxResponseBytes = 32 << 20
	sabrSegCacheLimit    = 48       // max cached segments per track
	sabrSegCacheBytes    = 32 << 20 // max cached segment bytes per track (32 MiB)
	sabrAudioSampleLimit = 12
	sabrMaxRequestHops   = 10 // total control/retry hops per SABR request (matches googlevideo)
	sabrMaxRedirectChain = 5  // max redirects before forcing fallback/reload
	sabrMaxReloadsCall   = 2
	sabrMaxReloadsPlan   = 6
	sabrMaxPoRefreshes   = 2
	sabrMaxNetRetries    = 2
	sabrMaxFetchSteps    = 6

	// sabrLiveEdgeMs is the playerTimeMs that asks for the live head
	// (JavaScript's Number.MAX_SAFE_INTEGER, as YouTube's player sends it).
	sabrLiveEdgeMs = 1<<53 - 1
	// sabrLiveWindow is how many of the newest segments a live playlist lists.
	sabrLiveWindow = 8
	sabrLiveGrace  = 60 * time.Second
)

// ErrSABRLiveUnsupported: the MPEG-TS bridge (Windows) cuts a VOD on its sidx
// timeline, which a broadcast does not have.
var ErrSABRLiveUnsupported = errors.New("media: SABR live streams need the fMP4 bridge")

// SABRTrack describes one elementary YouTube SABR stream (video or audio).
type SABRTrack struct {
	Itag          int
	LastModified  uint64
	Xtags         string
	MimeType      string
	Codecs        string // e.g. "avc1.4D401F", "av01.0.08M.08", "mp4a.40.2"
	Width         int
	Height        int
	FPS           int
	Bitrate       int
	AudioChannels int
	AudioTrackID  string
	IsHDR         bool
	IsDRC         bool
}

// SABRReloadResult supplies refreshed streaming parameters when YouTube asks
// for a player reload (e.g. expired URL or 6-hour session rollover).
type SABRReloadResult struct {
	StreamingURL    string
	UstreamerConfig []byte
	PoToken         []byte
}

// SABRSource configures a YouTube SABR VOD stream bridged over the local
// loopback proxy as HLS (zero FFmpeg: HLS v7 fMP4 on macOS; on-the-fly
// sidx-aligned MPEG-TS HLS on Windows).
type SABRSource struct {
	VideoID         string
	StreamingURL    string
	UstreamerConfig []byte
	PoToken         []byte
	ClientNameID    int
	ClientVersion   string
	Video           SABRTrack
	Audio           *SABRTrack
	Duration        time.Duration
	ForceMPEGTS     bool
	// ForceMuxedFMP4 serves the tracks muxed into one fMP4 stream, as
	// Windows plays AV1 (and DownloadSABR writes every video).
	ForceMuxedFMP4 bool
	// Live streams start at the broadcast head and keep following it: the
	// playlists list the newest segments fetched instead of a fixed timeline.
	Live bool

	OnReload  func(ctx context.Context, reloadToken string) (SABRReloadResult, error)
	OnMintPo  func(ctx context.Context) ([]byte, error)
	OnSolveN  func(ctx context.Context, origN string) (string, error)
	OnBackoff func(wait time.Duration)
}

type sabrTrackState struct {
	track      SABRTrack
	live       bool
	initData   []byte
	sidx       *SIDX
	meta       *InitTrackMeta
	cumDurSec  []float64 // len = numSegs + 1
	numSegs    int
	videoRange string
	channels   int

	mu                   sync.Mutex
	segOrder             []int
	segCache             map[int][]byte    // 1-based SABR segment_num -> raw moof+mdat bytes
	segBytes             int               // total byte size of entries currently in segCache
	segTime              map[int][2]int64  // segment_num -> {startMs, durMs} from its media header (live)
	livePublishedThrough int               // highest segment number published in a live playlist
	liveUntil            map[int]time.Time // announced live segments protected until expiry or fetched

	sampleOrder []int
	sampleCache map[int][]fMP4Sample // 1-based segment_num -> parsed audio samples (TS mode)
}

func newSABRTrackState(t SABRTrack) *sabrTrackState {
	return &sabrTrackState{
		track:       t,
		segCache:    make(map[int][]byte),
		segTime:     make(map[int][2]int64),
		liveUntil:   make(map[int]time.Time),
		sampleCache: make(map[int][]fMP4Sample),
	}
}

func (ts *sabrTrackState) getSeg(segNum int) ([]byte, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	b, ok := ts.segCache[segNum]
	return b, ok
}

func (ts *sabrTrackState) putSeg(segNum int, data []byte) {
	ts.putSegAt(segNum, data, 0, 0)
}

// putSegAt caches a segment with its place on the media timeline, which a
// live stream has no sidx to give.
func (ts *sabrTrackState) putSegAt(segNum int, data []byte, startMs, durMs int64) {
	if segNum <= 0 || len(data) == 0 {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if startMs > 0 || durMs > 0 {
		ts.segTime[segNum] = [2]int64{startMs, durMs}
	}
	if old, exists := ts.segCache[segNum]; exists {
		ts.segBytes += len(data) - len(old)
		ts.segCache[segNum] = data
		if idx := slices.Index(ts.segOrder, segNum); idx >= 0 {
			ts.segOrder = append(slices.Delete(ts.segOrder, idx, idx+1), segNum)
		}
	} else {
		ts.segOrder = append(ts.segOrder, segNum)
		ts.segCache[segNum] = data
		ts.segBytes += len(data)
	}
	if ts.live && (len(ts.segOrder) > sabrSegCacheLimit || ts.segBytes > sabrSegCacheBytes) {
		slices.Sort(ts.segOrder)
	}
	now := time.Now()
	for len(ts.segOrder) > sabrSegCacheLimit || ts.segBytes > sabrSegCacheBytes {
		evictIdx := 0
		// Prefer entries behind the published edge whose grace has ended.
		// Segments ahead of that edge need room for the next playlist.
		for i, n := range ts.segOrder {
			if n > ts.livePublishedThrough {
				break
			}
			if !now.Before(ts.liveUntil[n]) {
				evictIdx = i
				break
			}
		}
		evict := ts.segOrder[evictIdx]
		ts.segOrder = slices.Delete(ts.segOrder, evictIdx, evictIdx+1)
		if old, ok := ts.segCache[evict]; ok {
			ts.segBytes -= len(old)
			delete(ts.segCache, evict)
		}
		delete(ts.segTime, evict)
		delete(ts.liveUntil, evict)
	}
}

// liveRun returns the newest run of consecutive cached segments with known
// times, oldest first, at most limit long.
func (ts *sabrTrackState) liveRunLocked(limit int) []int {
	newest := 0
	for n := range ts.segCache {
		if _, ok := ts.segTime[n]; ok && n > newest {
			newest = n
		}
	}
	if newest == 0 {
		return nil
	}
	run := []int{newest}
	for n := newest - 1; len(run) < limit; n-- {
		_, cached := ts.segCache[n]
		_, timed := ts.segTime[n]
		if !cached || !timed {
			break
		}
		run = append(run, n)
	}
	slices.Reverse(run)
	return run
}

func (ts *sabrTrackState) liveRun(limit int) []int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.liveRunLocked(limit)
}

// liveDurLocked is a live segment's length. Live media headers leave it out,
// so it is the gap to the next segment's start, or for the newest one the
// gap from the one before. Caller holds ts.mu.
func (ts *sabrTrackState) liveDurLocked(segNum int) int64 {
	t := ts.segTime[segNum]
	if t[1] > 0 {
		return t[1]
	}
	if next, ok := ts.segTime[segNum+1]; ok && next[0] > t[0] {
		return next[0] - t[0]
	}
	if prev, ok := ts.segTime[segNum-1]; ok && t[0] > prev[0] {
		return t[0] - prev[0]
	}
	return 5000
}

// liveBuffered reports the newest run as the range a live request has
// buffered, so the server sends what follows it.
func (ts *sabrTrackState) liveBuffered() *sabrBufferedRange {
	run := ts.liveRun(sabrSegCacheLimit)
	if len(run) == 0 {
		return nil
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	first, last := run[0], run[len(run)-1]
	startMs := ts.segTime[first][0]
	return &sabrBufferedRange{
		track:    ts.track,
		startSeg: first,
		endSeg:   last,
		startMs:  startMs,
		durMs:    max(1, ts.segTime[last][0]+ts.liveDurLocked(last)-startMs),
	}
}

// splitLiveSegment cuts a live segment, which carries its own ftyp+moov,
// into that init part and the moof+mdat the playlist serves.
func splitLiveSegment(data []byte) (init, media []byte) {
	boxes, err := parseBoxes(data, 0)
	if err != nil {
		return nil, data
	}
	var initEnd uint64
	for _, b := range boxes {
		switch string(b.typ[:]) {
		case "ftyp", "moov":
			initEnd = b.end()
		case "moof":
			if initEnd == 0 {
				return nil, data
			}
			return data[:initEnd], data[b.offset:]
		}
	}
	return nil, data
}

func (ts *sabrTrackState) startMs(segNum int) int64 {
	if segNum <= 1 || len(ts.cumDurSec) < segNum {
		return 0
	}
	return int64(math.Round(ts.cumDurSec[segNum-1] * 1000))
}

func (ts *sabrTrackState) durMs(segNum int) int64 {
	if segNum < 1 || segNum >= len(ts.cumDurSec) {
		return 5000
	}
	return max(1, int64(math.Round((ts.cumDurSec[segNum]-ts.cumDurSec[segNum-1])*1000)))
}

// contiguousRangeBefore returns a buffered range ending at segNum-1 if cached,
// allowing sequential SABR requests to advance smoothly without duplicates.
func (ts *sabrTrackState) contiguousRangeBefore(segNum int) *sabrBufferedRange {
	if segNum <= 1 {
		return nil
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if _, ok := ts.segCache[segNum-1]; !ok {
		return nil
	}
	start := segNum - 1
	for start > 1 {
		if _, ok := ts.segCache[start-1]; !ok {
			break
		}
		start--
	}
	end := segNum - 1
	startMs := ts.startMs(start)
	endMs := ts.startMs(end) + ts.durMs(end)
	return &sabrBufferedRange{
		track:    ts.track,
		startSeg: start,
		endSeg:   end,
		startMs:  startMs,
		durMs:    max(1, endMs-startMs),
	}
}

type sabrPlan struct {
	life    context.Context
	client  *http.Client
	headers map[string]string
	useTS   bool
	muxed   bool   // both tracks in one fMP4 stream: init.mp4 and seg_N.m4s
	initMP4 []byte // the muxed stream's init
	src     SABRSource

	video *sabrTrackState
	audio *sabrTrackState

	masterM3U8 string
	videoM3U8  string
	audioM3U8  string

	// fetchMu serializes upstream SABR POST requests so concurrent video/audio
	// segment requests from AVPlayer / Media Foundation share one SABR batch.
	fetchMu          sync.Mutex
	sabrURL          string
	lastSolvedN      string
	ustreamerCfg     []byte
	poToken          []byte
	playbackCookie   []byte
	sabrContexts     map[int][]byte
	activeCtxTypes   map[int]bool
	reqNum           int
	startedAt        time.Time
	bandwidthBps     int64
	reloadCount      int
	nextBackoffUntil time.Time
	liveHeadSeq      int // newest segment the broadcast reported (live)
	// adSkips are the server-stitched ad slots announced so far, each sent back
	// as declined so the server goes on with the video: ads are never played.
	adSkips map[string]sabrAdBreak

	// progMu guards the tracks' initData, initMetas and progress, which is
	// closed and replaced each time a segment lands or a request ends: a
	// request runs on while the player starts on its first segments.
	progMu    sync.Mutex
	progress  chan struct{}
	initMetas map[int]sabrFormatInitMeta
}

// changed returns what the next segment to land, or request to end, closes.
func (p *sabrPlan) changed() <-chan struct{} {
	p.progMu.Lock()
	defer p.progMu.Unlock()
	return p.progress
}

func (p *sabrPlan) notifyLocked() {
	close(p.progress)
	p.progress = make(chan struct{})
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += n
	return n, err
}

// unlockFetch ends a request turn and wakes those waiting on it.
func (p *sabrPlan) unlockFetch() {
	p.fetchMu.Unlock()
	p.progMu.Lock()
	p.notifyLocked()
	p.progMu.Unlock()
}

func (p *sabrPlan) initsIn() bool {
	p.progMu.Lock()
	defer p.progMu.Unlock()
	return len(p.video.initData) > 0 && (p.audio == nil || len(p.audio.initData) > 0)
}

func (p *sabrPlan) addInitMetasLocked(metas []sabrFormatInitMeta) {
	for _, m := range metas {
		p.initMetas[m.itag] = m
	}
}

// storeSegment puts a segment the server sent into its track's cache and
// wakes those waiting for it. Caller holds p.fetchMu.
func (p *sabrPlan) storeSegment(seg sabrSegment, res *sabrParsedResponse) {
	var target *sabrTrackState
	switch {
	case seg.header.itag == p.video.track.Itag:
		target = p.video
	case p.audio != nil && seg.header.itag == p.audio.track.Itag:
		target = p.audio
	}
	if target == nil {
		return
	}
	p.progMu.Lock()
	defer p.progMu.Unlock()
	p.addInitMetasLocked(res.initMetas)
	if seg.header.isInit {
		if len(target.initData) == 0 {
			target.initData = seg.data
		}
	} else if seg.header.segNum > 0 {
		data := seg.data
		if p.src.Live {
			var init []byte
			init, data = splitLiveSegment(data)
			if len(target.initData) == 0 && len(init) > 0 {
				target.initData = init
			}
		}
		target.putSegAt(seg.header.segNum, data, seg.header.startMs, seg.header.durMs)
	}
	p.notifyLocked()
}

// newSABRPlan returns once the player can start, while ctx lasts; life is how
// long the opening request may run on behind it.
func newSABRPlan(ctx, life context.Context, client *http.Client, src *SABRSource, headers map[string]string) (*sabrPlan, error) {
	if src == nil {
		return nil, errors.New("media: nil SABR source")
	}
	if strings.TrimSpace(src.StreamingURL) == "" {
		return nil, errors.New("media: empty SABR streaming URL")
	}
	if len(src.UstreamerConfig) == 0 {
		return nil, errors.New("media: empty SABR ustreamer config")
	}
	if src.Video.Itag <= 0 {
		return nil, errors.New("media: invalid SABR video itag")
	}
	u, err := url.Parse(src.StreamingURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("media: invalid SABR streaming URL")
	}

	// Windows plays H.264 and HEVC through MPEG-TS, AV1 (which TS cannot
	// carry) through one fMP4 stream of both tracks, as the DASH bridge
	// serves Media Foundation.
	av1 := strings.HasPrefix(strings.ToLower(src.Video.Codecs), "av01")
	useTS := src.ForceMPEGTS || (runtime.GOOS == "windows" && !av1 && !src.ForceMuxedFMP4)
	muxed := !useTS && (src.ForceMuxedFMP4 || runtime.GOOS == "windows")
	if src.Live && (useTS || muxed) {
		return nil, ErrSABRLiveUnsupported
	}
	vState := newSABRTrackState(src.Video)
	vState.live = src.Live
	var aState *sabrTrackState
	if src.Audio != nil && src.Audio.Itag > 0 {
		aState = newSABRTrackState(*src.Audio)
		aState.live = src.Live
	}

	p := &sabrPlan{
		life:           life,
		client:         client,
		headers:        headers,
		useTS:          useTS,
		muxed:          muxed,
		src:            *src,
		video:          vState,
		audio:          aState,
		sabrURL:        src.StreamingURL,
		lastSolvedN:    u.Query().Get("n"),
		ustreamerCfg:   append([]byte(nil), src.UstreamerConfig...),
		poToken:        append([]byte(nil), src.PoToken...),
		sabrContexts:   make(map[int][]byte),
		activeCtxTypes: make(map[int]bool),
		adSkips:        make(map[string]sabrAdBreak),
		startedAt:      time.Now(),
		bandwidthBps:   8_000_000,
		progress:       make(chan struct{}),
		initMetas:      make(map[int]sabrFormatInitMeta),
	}

	// Bootstrap request at t=0 (a broadcast: at its head): fetches video+audio init segments
	// (containing ftyp+moov+sidx) plus the opening media segments in a single round-trip
	// (following any initial redirect). A video's plan is ready once both init
	// segments are in; the media after them is served as it arrives.
	startMs := int64(0)
	if src.Live {
		startMs = sabrLiveEdgeMs
	}
	bootstrapped := make(chan error, 1)
	p.fetchMu.Lock()
	go func() {
		err := p.bootstrapLocked(life, startMs)
		p.unlockFetch()
		bootstrapped <- err
	}()
	for waiting := true; waiting; {
		changed := p.changed()
		if !src.Live && p.initsIn() {
			break
		}
		select {
		case err := <-bootstrapped:
			if err != nil {
				return nil, err
			}
			waiting = false
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.progMu.Lock()
	initMetas := maps.Clone(p.initMetas)
	p.progMu.Unlock()
	if src.Live {
		p.video.videoRange = extractInitVideoRange(p.video.initData)
		if p.audio != nil {
			p.audio.channels = extractInitAudioChannels(p.audio.initData)
		}
		if len(p.video.liveRun(1)) == 0 {
			return nil, errors.New("media: SABR live bootstrap returned no media segment")
		}
		p.masterM3U8 = buildSABRFMP4MasterPlaylist(p.video, p.audio)
		return p, nil
	}

	if err := p.finalizeTrackInit(p.video, initMetas[p.video.track.Itag], useTS || muxed); err != nil {
		return nil, fmt.Errorf("media: init SABR video track: %w", err)
	}
	if p.audio != nil {
		if err := p.finalizeTrackInit(p.audio, initMetas[p.audio.track.Itag], useTS || muxed); err != nil {
			return nil, fmt.Errorf("media: init SABR audio track: %w", err)
		}
	}

	if useTS {
		if p.video.meta == nil || (p.video.meta.Codec != "avc" && p.video.meta.Codec != "hevc") {
			return nil, fmt.Errorf("media: MPEG-TS SABR bridge requires H.264/HEVC video (got %q)", p.video.track.Codecs)
		}
		p.masterM3U8 = buildSABRTSPlaylist(p.video)
	} else if muxed {
		if p.audio != nil && (p.audio.meta == nil || p.audio.meta.Codec != "aac") {
			return nil, fmt.Errorf("media: muxed fMP4 SABR bridge requires AAC audio (got %q)", p.audio.track.Codecs)
		}
		init, err := p.muxedInit(0)
		if err != nil {
			return nil, err
		}
		p.initMP4 = init
		p.masterM3U8 = buildSABRMuxedPlaylist(p.video)
	} else {
		p.masterM3U8 = buildSABRFMP4MasterPlaylist(p.video, p.audio)
		p.videoM3U8 = buildSABRFMP4MediaPlaylist(p.video, "video_init.mp4", "video_seg_")
		if p.audio != nil {
			p.audioM3U8 = buildSABRFMP4MediaPlaylist(p.audio, "audio_init.mp4", "audio_seg_")
		}
	}
	return p, nil
}

func (p *sabrPlan) bootstrapLocked(ctx context.Context, playerTimeMs int64) error {
	for range 6 {
		res, err := p.executeSABRRequestLocked(ctx, playerTimeMs, nil)
		if err != nil {
			return err
		}
		p.progMu.Lock()
		p.addInitMetasLocked(res.initMetas)
		p.progMu.Unlock()
		if p.initsIn() {
			return nil
		}
	}
	if len(p.video.initData) == 0 {
		return errors.New("media: SABR bootstrap did not return video init segment")
	}
	return errors.New("media: SABR bootstrap did not return audio init segment")
}

func (p *sabrPlan) finalizeTrackInit(ts *sabrTrackState, initMeta sabrFormatInitMeta, parseInit bool) error {
	if len(ts.initData) == 0 {
		return errors.New("empty init segment")
	}
	if sidx, err := ParseSIDX(ts.initData, 0); err == nil && len(sidx.Refs) > 0 {
		ts.sidx = sidx
		ts.numSegs = len(sidx.Refs)
		ts.cumDurSec = make([]float64, ts.numSegs+1)
		scale := float64(sidx.Timescale)
		var acc uint64
		for i, r := range sidx.Refs {
			acc += uint64(r.Duration)
			ts.cumDurSec[i+1] = float64(acc) / scale
		}
	} else {
		// Fallback schedule when a stream's init segment omits sidx.
		n := initMeta.endSegNum
		totalSec := initMeta.durationSec()
		if totalSec <= 0 && p.src.Duration > 0 {
			totalSec = p.src.Duration.Seconds()
		}
		if n <= 0 && totalSec > 0 {
			n = max(1, int(math.Ceil(totalSec/5.0)))
		}
		if n <= 0 {
			return errors.New("missing sidx and segment count")
		}
		if totalSec <= 0 {
			totalSec = float64(n) * 5.0
		}
		ts.numSegs = n
		ts.cumDurSec = make([]float64, n+1)
		step := totalSec / float64(n)
		for i := 1; i <= n; i++ {
			ts.cumDurSec[i] = float64(i) * step
		}
	}

	if parseInit {
		meta, err := ParseInitTrack(ts.initData)
		if err != nil {
			return err
		}
		ts.meta = meta
	} else {
		ts.videoRange = extractInitVideoRange(ts.initData)
		ts.channels = extractInitAudioChannels(ts.initData)
	}
	return nil
}

// followLive keeps a live plan's caches at the broadcast head until ctx (the
// route's) ends: each request reports the newest run as buffered, so the
// server answers with the segments after it.
func (p *sabrPlan) followLive(ctx context.Context) {
	for ctx.Err() == nil {
		p.fetchMu.Lock()
		before := p.video.liveRun(1)
		var ranges []sabrBufferedRange
		playerMs := int64(sabrLiveEdgeMs)
		if br := p.video.liveBuffered(); br != nil {
			ranges = append(ranges, *br)
			playerMs = br.startMs + br.durMs
		}
		if p.audio != nil {
			if br := p.audio.liveBuffered(); br != nil {
				ranges = append(ranges, *br)
			}
		}
		_, err := p.executeSABRRequestLocked(ctx, playerMs, ranges)
		after := p.video.liveRun(1)
		atHead := len(after) == 0 || after[0] >= p.liveHeadSeq
		p.unlockFetch()

		wait := 200 * time.Millisecond // behind the head: catch up
		switch {
		case err != nil:
			wait = 2 * time.Second
		case atHead || (len(before) > 0 && len(after) > 0 && after[0] == before[0]):
			wait = time.Second // at the head: the next segment is still being made
		}
		if sabrSleep(ctx, wait) != nil {
			return
		}
	}
}

// buildSABRLivePlaylist lists a live track's newest segments, with no end:
// the player reloads it and finds the segments followLive added since.
func buildSABRLivePlaylist(ts *sabrTrackState, initURI, segPrefix string) string {
	ts.mu.Lock()
	run := ts.liveRunLocked(sabrLiveWindow)
	expires := time.Now().Add(sabrLiveGrace)
	for _, n := range run {
		ts.liveUntil[n] = expires
	}
	if len(run) > 0 {
		ts.livePublishedThrough = max(ts.livePublishedThrough, run[len(run)-1])
	}
	durs := make([]int64, len(run))
	for i, n := range run {
		durs[i] = ts.liveDurLocked(n)
	}
	ts.mu.Unlock()
	maxMs := int64(1000)
	for _, d := range durs {
		maxMs = max(maxMs, d)
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", (maxMs+999)/1000)
	if len(run) > 0 {
		fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", run[0])
	}
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", initURI)
	for i, n := range run {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%s%d.m4s\n", float64(durs[i])/1000, segPrefix, n)
	}
	return b.String()
}

// liveSegment waits for followLive to bring segNum in, as a player asking
// for the newest listed segment can be a moment ahead of it.
func (p *sabrPlan) liveSegment(ctx context.Context, ts *sabrTrackState, segNum int) ([]byte, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if data, ok := ts.getSeg(segNum); ok {
			return data, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("media: SABR live segment %d (itag=%d) unavailable", segNum, ts.track.Itag)
		}
		if err := sabrSleep(ctx, 200*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func sabrSleep(ctx context.Context, d time.Duration) error {
	return sabrWait(ctx, min(d, 5*time.Second))
}

func sabrWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sabrURLHostKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Host + u.Path
}

// sabrNextFallbackURL mirrors YouTube/googlevideo's mn+fvip edge host fallback
// when an upstream googlevideo node fails or bounces redirects.
func sabrNextFallbackURL(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	q := u.Query()
	fvip := q.Get("fvip")
	mnRaw := q.Get("mn")
	if fvip == "" || mnRaw == "" {
		return "", false
	}
	mn := strings.Split(mnRaw, ",")
	fbCount, _ := strconv.Atoi(q.Get("fallback_count"))
	nextIdx := fbCount + 1
	if nextIdx < 0 || nextIdx >= len(mn) || strings.TrimSpace(mn[nextIdx]) == "" {
		return "", false
	}
	host := u.Hostname()
	dot := strings.IndexByte(host, '.')
	if dot <= 0 {
		return "", false
	}
	prefix := "r"
	if strings.HasPrefix(host, "rr") {
		prefix = "rr"
	}
	nextHost := prefix + fvip + "---" + strings.TrimSpace(mn[nextIdx]) + host[dot:]
	if port := u.Port(); port != "" {
		u.Host = nextHost + ":" + port
	} else {
		u.Host = nextHost
	}
	q.Set("fallback_count", strconv.Itoa(nextIdx))
	u.RawQuery = q.Encode()
	return u.String(), true
}

func (p *sabrPlan) applyRedirectLocked(ctx context.Context, redirectURL string) {
	if redirectURL == "" {
		return
	}
	u, err := url.Parse(redirectURL)
	if err != nil {
		p.sabrURL = redirectURL
		return
	}
	if origN := u.Query().Get("n"); origN != "" && origN != p.lastSolvedN && p.src.OnSolveN != nil {
		if solvedN, serr := p.src.OnSolveN(ctx, origN); serr == nil && solvedN != "" && solvedN != origN {
			q := u.Query()
			q.Set("n", solvedN)
			u.RawQuery = q.Encode()
			p.lastSolvedN = solvedN
			p.sabrURL = u.String()
			return
		}
	}
	p.sabrURL = redirectURL
}

// executeSABRRequestLocked sends one SABR POST (automatically following redirects,
// context updates, backoff, reload requests, host fallbacks, and poToken refresh)
// and stores any returned init/media segments into track caches. Caller must hold p.fetchMu.
func (p *sabrPlan) executeSABRRequestLocked(ctx context.Context, playerTimeMs int64, bufRanges []sabrBufferedRange) (*sabrParsedResponse, error) {
	if !p.nextBackoffUntil.IsZero() {
		wait := time.Until(p.nextBackoffUntil)
		p.nextBackoffUntil = time.Time{}
		if err := sabrSleep(ctx, wait); err != nil {
			return nil, err
		}
	}

	var (
		reloads     int
		poRefreshes int
		redirects   int
		netRetries  int
		ctxRetries  int
		trace       []string
	)
	seenRedirects := map[string]int{}

	tryReload := func(token string) (bool, error) {
		if p.src.OnReload == nil || reloads >= sabrMaxReloadsCall || p.reloadCount >= sabrMaxReloadsPlan {
			return false, nil
		}
		reloads++
		p.reloadCount++
		reloaded, rerr := p.src.OnReload(ctx, token)
		if rerr != nil {
			return false, fmt.Errorf("media: SABR reload failed: %w", rerr)
		}
		if reloaded.StreamingURL == "" {
			return false, nil
		}
		p.applyReloadLocked(reloaded)
		clear(seenRedirects)
		redirects = 0
		return true, nil
	}

	for hop := 0; hop < sabrMaxRequestHops; hop++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var audioPtr *SABRTrack
		if p.audio != nil {
			t := p.audio.track
			audioPtr = &t
		}
		reqBody := encodeSABRRequest(sabrRequestParams{
			playerTimeMs:       playerTimeMs,
			elapsedWallMs:      time.Since(p.startedAt).Milliseconds(),
			bandwidthBps:       p.bandwidthBps,
			enabledTrackTypes:  sabrTrackVideoAndAudio,
			video:              p.video.track,
			audio:              audioPtr,
			videoInitialized:   len(p.video.initData) > 0,
			audioInitialized:   p.audio != nil && len(p.audio.initData) > 0,
			bufferedRanges:     bufRanges,
			ustreamerConfig:    p.ustreamerCfg,
			clientNameID:       p.src.ClientNameID,
			clientVersion:      p.src.ClientVersion,
			poToken:            p.poToken,
			playbackCookie:     p.playbackCookie,
			adSkips:            slices.Collect(maps.Values(p.adSkips)),
			sabrContexts:       p.sabrContexts,
			activeContextTypes: p.activeCtxTypes,
		})

		u, err := url.Parse(p.sabrURL)
		if err != nil {
			return nil, fmt.Errorf("media: bad SABR URL: %w", err)
		}
		q := u.Query()
		q.Set("rn", strconv.Itoa(p.reqNum))
		p.reqNum++
		u.RawQuery = q.Encode()

		t0 := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		for k, v := range p.headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Accept", "application/vnd.yt-ump")
		req.Header.Set("Accept-Encoding", "identity")

		resp, err := fetch(p.client, req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			trace = append(trace, "neterr")
			if netRetries < sabrMaxNetRetries {
				netRetries++
				if fb, ok := sabrNextFallbackURL(p.sabrURL); ok {
					p.sabrURL = fb
					trace = append(trace, "fallback")
				}
				if serr := sabrSleep(ctx, time.Duration(300<<uint(netRetries-1))*time.Millisecond); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
		}
		if resp.StatusCode == http.StatusForbidden {
			trace = append(trace, "http403")
			if ok, reloadErr := tryReload(""); reloadErr == nil && ok {
				continue
			}
			return nil, fmt.Errorf("media: SABR upstream HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			trace = append(trace, fmt.Sprintf("http%d", resp.StatusCode))
			if netRetries < sabrMaxNetRetries {
				netRetries++
				if fb, ok := sabrNextFallbackURL(p.sabrURL); ok {
					p.sabrURL = fb
				}
				if serr := sabrSleep(ctx, time.Duration(400<<uint(netRetries-1))*time.Millisecond); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, fmt.Errorf("media: SABR upstream HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("media: SABR upstream HTTP %d", resp.StatusCode)
		}
		body := &countingReader{r: io.LimitReader(resp.Body, sabrMaxResponseBytes)}
		parsed, rerr := decodeSABRStream(body, p.src.VideoID, p.storeSegment)
		resp.Body.Close()
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			trace = append(trace, "readerr")
			if netRetries < sabrMaxNetRetries {
				netRetries++
				if fb, ok := sabrNextFallbackURL(p.sabrURL); ok {
					p.sabrURL = fb
				}
				if serr := sabrSleep(ctx, time.Duration(300<<uint(netRetries-1))*time.Millisecond); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, rerr
		}
		if dt := time.Since(t0).Seconds(); dt > 0.01 && body.n > 65536 {
			bps := int64(float64(body.n*8) / dt)
			if bps > 500_000 {
				p.bandwidthBps = (p.bandwidthBps + bps) / 2
			}
		}

		if parsed.liveHeadSeq > 0 {
			p.liveHeadSeq = parsed.liveHeadSeq
		}
		newAd := false
		for _, ad := range parsed.adBreaks {
			if ad.stop {
				delete(p.adSkips, ad.id)
			} else if _, known := p.adSkips[ad.id]; !known {
				p.adSkips[ad.id] = ad
				newAd = true
			}
		}

		// Apply all control state updates from UMP response before branching.
		if len(parsed.playbackCookie) > 0 {
			p.playbackCookie = parsed.playbackCookie
		}
		for _, cu := range parsed.contextUpdates {
			if cu.writePolicy != sabrWriteKeepExisting {
				p.sabrContexts[cu.typ] = cu.value
			} else if _, exists := p.sabrContexts[cu.typ]; !exists {
				p.sabrContexts[cu.typ] = cu.value
			}
			if cu.sendByDefault {
				p.activeCtxTypes[cu.typ] = true
			}
		}
		for _, t := range parsed.contextPolicy.start {
			p.activeCtxTypes[t] = true
		}
		for _, t := range parsed.contextPolicy.stop {
			delete(p.activeCtxTypes, t)
		}
		for _, t := range parsed.contextPolicy.discard {
			delete(p.sabrContexts, t)
			delete(p.activeCtxTypes, t)
		}

		if len(parsed.segments) > 0 {
			p.reloadCount = 0 // the plan's reload cap counts reloads that bring no media back
			if parsed.redirectURL != "" {
				p.applyRedirectLocked(ctx, parsed.redirectURL)
			}
			if parsed.backoffMs > 0 {
				p.nextBackoffUntil = time.Now().Add(min(time.Duration(parsed.backoffMs)*time.Millisecond, 5*time.Second))
			}
			return parsed, nil
		}

		// Zero target segments in this response: process control directives in priority order.
		if newAd {
			// The server is holding the video back for an ad: decline it at once
			// rather than wait out the backoff it asks for.
			trace = append(trace, "skip-ad")
			p.nextBackoffUntil = time.Time{}
			continue
		}
		if parsed.sabrError != "" {
			trace = append(trace, "err:"+parsed.sabrError)
			if reloads == 0 {
				if ok, reloadErr := tryReload(""); reloadErr == nil && ok {
					continue
				}
			}
			return nil, fmt.Errorf("media: SABR error (%s)", parsed.sabrError)
		}
		if parsed.reloadToken != "" {
			trace = append(trace, "reload")
			ok, reloadErr := tryReload(parsed.reloadToken)
			if reloadErr != nil {
				return nil, reloadErr
			}
			if ok {
				continue
			}
		}
		if parsed.protectionState == sabrProtectionRejected {
			trace = append(trace, "sps3")
			if parsed.redirectURL != "" {
				p.applyRedirectLocked(ctx, parsed.redirectURL)
			}
			maxPo := sabrMaxPoRefreshes
			if parsed.protectionMaxRetry > 0 && parsed.protectionMaxRetry < maxPo {
				maxPo = parsed.protectionMaxRetry
			}
			if p.src.OnMintPo != nil && poRefreshes < maxPo {
				poRefreshes++
				if tok, merr := p.src.OnMintPo(ctx); merr == nil && len(tok) > 0 {
					p.poToken = tok
					if parsed.backoffMs > 0 {
						if serr := sabrSleep(ctx, time.Duration(parsed.backoffMs)*time.Millisecond); serr != nil {
							return nil, serr
						}
					}
					continue
				}
			}
			if ok, reloadErr := tryReload(""); reloadErr == nil && ok {
				continue
			}
			return nil, errors.New("media: YouTube SABR stream protection rejected (status=3)")
		}
		if parsed.redirectURL != "" {
			hostKey := sabrURLHostKey(parsed.redirectURL)
			seenRedirects[hostKey]++
			redirects++
			trace = append(trace, "redir")
			if seenRedirects[hostKey] >= 2 || redirects > sabrMaxRedirectChain {
				trace = append(trace, "redir-loop")
				if ok, reloadErr := tryReload(""); reloadErr == nil && ok {
					continue
				}
				if fb, ok := sabrNextFallbackURL(p.sabrURL); ok {
					p.sabrURL = fb
					trace = append(trace, "fallback")
					if parsed.backoffMs > 0 {
						if serr := sabrSleep(ctx, time.Duration(parsed.backoffMs)*time.Millisecond); serr != nil {
							return nil, serr
						}
					}
					continue
				}
			}
			p.applyRedirectLocked(ctx, parsed.redirectURL)
			if parsed.backoffMs > 0 {
				trace = append(trace, fmt.Sprintf("backoff:%dms", parsed.backoffMs))
				if serr := sabrSleep(ctx, time.Duration(parsed.backoffMs)*time.Millisecond); serr != nil {
					return nil, serr
				}
			}
			continue
		}
		if parsed.backoffMs > 0 && p.src.Live {
			// At a broadcast's head the server says when the next segment will be
			// ready: followLive waits that out instead of spending hops on it.
			p.nextBackoffUntil = time.Now().Add(min(time.Duration(parsed.backoffMs)*time.Millisecond, 5*time.Second))
			return parsed, nil
		}
		if parsed.backoffMs > 0 {
			// Before a video starts YouTube holds it back as long as the ad it
			// would have shown (4 to 24 s, measured 2026-11-30): waited out
			// whole, that is one hop, not one every five seconds, which a long
			// ad would run out of.
			wait := time.Duration(parsed.backoffMs) * time.Millisecond
			trace = append(trace, fmt.Sprintf("backoff:%dms", parsed.backoffMs))
			if p.src.OnBackoff != nil && wait >= 2*time.Second {
				p.src.OnBackoff(wait)
			}
			if serr := sabrWait(ctx, wait); serr != nil {
				return nil, serr
			}
			continue
		}
		if len(parsed.contextUpdates) > 0 || len(parsed.contextPolicy.start) > 0 ||
			len(parsed.contextPolicy.stop) > 0 || len(parsed.contextPolicy.discard) > 0 ||
			len(parsed.playbackCookie) > 0 || parsed.skippedOtherVideo > 0 || parsed.sendInitialReq {
			trace = append(trace, "ctx")
			ctxRetries++
			if ctxRetries >= 2 {
				if serr := sabrSleep(ctx, 250*time.Millisecond); serr != nil {
					return nil, serr
				}
			}
			continue
		}
		if reloads == 0 && !p.src.Live { // an empty answer at a broadcast's head is no fault
			trace = append(trace, "empty-reload")
			if ok, reloadErr := tryReload(""); reloadErr == nil && ok {
				continue
			}
		}
		return parsed, nil
	}
	return nil, fmt.Errorf("media: SABR exceeded redirect/retry limit (%s)", strings.Join(trace, " -> "))
}

func (p *sabrPlan) applyReloadLocked(r SABRReloadResult) {
	if r.StreamingURL != "" {
		p.sabrURL = r.StreamingURL
		if u, err := url.Parse(r.StreamingURL); err == nil {
			p.lastSolvedN = u.Query().Get("n")
		}
	}
	if len(r.UstreamerConfig) > 0 {
		p.ustreamerCfg = append([]byte(nil), r.UstreamerConfig...)
	}
	if len(r.PoToken) > 0 {
		p.poToken = append([]byte(nil), r.PoToken...)
	}
	clear(p.sabrContexts)
	clear(p.activeCtxTypes)
	clear(p.adSkips) // a reloaded session announces its ad slots afresh
	p.playbackCookie = nil
	p.nextBackoffUntil = time.Time{}
}

// getSegment ensures 1-based segNum is available for ts, fetching a SABR batch
// if missing. Concurrent callers serialize on fetchMu and re-check the cache
// as segments land, so simultaneous video+audio requests share one upstream
// SABR response.
func (p *sabrPlan) getSegment(ctx context.Context, ts *sabrTrackState, segNum int) ([]byte, error) {
	if segNum < 1 || segNum > ts.numSegs {
		return nil, fmt.Errorf("media: SABR segment %d out of range [1..%d]", segNum, ts.numSegs)
	}
	var result <-chan error
	for {
		changed := p.changed()
		if data, ok := ts.getSeg(segNum); ok {
			return data, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := p.life.Err(); err != nil {
			return nil, err
		}
		if result == nil && p.fetchMu.TryLock() {
			if data, ok := ts.getSeg(segNum); ok {
				p.unlockFetch()
				return data, nil
			}
			done := make(chan error, 1)
			result = done
			// A player may cancel either track; both share the upstream batch.
			go func() {
				err := p.fetchSegmentLocked(p.life, ts, segNum)
				p.unlockFetch()
				done <- err
			}()
		}
		select {
		case <-changed:
		case err := <-result:
			if data, ok := ts.getSeg(segNum); ok {
				return data, nil
			}
			if err == nil {
				err = fmt.Errorf("media: SABR segment %d (itag=%d) no longer buffered", segNum, ts.track.Itag)
			}
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.life.Done():
			return nil, p.life.Err()
		}
	}
}

func (p *sabrPlan) fetchSegmentLocked(ctx context.Context, ts *sabrTrackState, segNum int) error {
	targetMs := ts.startMs(segNum)
	var ranges []sabrBufferedRange
	if br := ts.contiguousRangeBefore(segNum); br != nil {
		ranges = append(ranges, *br)
		// Also include the sibling track's contiguous range if aligned nearby.
		sibling := p.audio
		if ts == p.audio {
			sibling = p.video
		}
		if sibling != nil {
			sibSeg := sibling.segIndexAtMs(targetMs)
			if sbr := sibling.contiguousRangeBefore(sibSeg); sbr != nil {
				ranges = append(ranges, *sbr)
			}
		}
	}

	for step := range sabrMaxFetchSteps {
		res, err := p.executeSABRRequestLocked(ctx, targetMs, ranges)
		if err != nil {
			return err
		}
		if _, ok := ts.getSeg(segNum); ok {
			return nil
		}
		// If the server sent earlier segments leading up to segNum, report them
		// as buffered and advance one batch further.
		var maxGot int
		var minGot int
		for _, seg := range res.segments {
			if seg.header.itag == ts.track.Itag && !seg.header.isInit && seg.header.segNum > 0 {
				if minGot == 0 || seg.header.segNum < minGot {
					minGot = seg.header.segNum
				}
				if seg.header.segNum > maxGot {
					maxGot = seg.header.segNum
				}
			}
		}
		if maxGot > 0 && maxGot < segNum {
			sMs := ts.startMs(minGot)
			eMs := ts.startMs(maxGot) + ts.durMs(maxGot)
			ranges = []sabrBufferedRange{{
				track:    ts.track,
				startSeg: minGot,
				endSeg:   maxGot,
				startMs:  sMs,
				durMs:    max(1, eMs-sMs),
			}}
			targetMs = eMs
			continue
		}
		// If the server overshot segNum (started after segNum), nudge playerTimeMs slightly earlier.
		if step == 0 && targetMs > 0 {
			ranges = nil
			targetMs = max(0, targetMs-2000)
			continue
		}
		break
	}
	return fmt.Errorf("media: SABR segment %d (itag=%d) unavailable", segNum, ts.track.Itag)
}

func (ts *sabrTrackState) segIndexAtMs(ms int64) int {
	sec := float64(ms) / 1000.0
	for i := 1; i <= ts.numSegs; i++ {
		if ts.cumDurSec[i] > sec {
			return i
		}
	}
	return ts.numSegs
}

func (p *sabrPlan) serve(ctx context.Context, w http.ResponseWriter, r *http.Request, leaf string) {
	switch {
	case leaf == "stream.m3u8":
		serveM3U8(w, r, p.masterM3U8)
	case p.src.Live && leaf == "video.m3u8":
		serveM3U8(w, r, buildSABRLivePlaylist(p.video, "video_init.mp4", "video_seg_"))
	case p.src.Live && leaf == "audio.m3u8" && p.audio != nil:
		serveM3U8(w, r, buildSABRLivePlaylist(p.audio, "audio_init.mp4", "audio_seg_"))
	case p.audio != nil && r.Header.Get(subtitleAudioHeader) != "" && leaf == "audio.m3u8":
		serveM3U8(w, r, buildSABRFMP4MediaPlaylist(p.audio, "audio_init.mp4", "audio_seg_"))
	case p.audio != nil && r.Header.Get(subtitleAudioHeader) != "" && leaf == "audio_init.mp4":
		serveBytes(w, r, "audio/mp4", p.audio.initData)
	case p.audio != nil && r.Header.Get(subtitleAudioHeader) != "" && strings.HasPrefix(leaf, "audio_seg_") && strings.HasSuffix(leaf, ".m4s"):
		p.serveM4SSegment(ctx, w, r, p.audio, strings.TrimSuffix(strings.TrimPrefix(leaf, "audio_seg_"), ".m4s"), "audio/mp4")
	case p.muxed && leaf == "init.mp4":
		serveBytes(w, r, "video/mp4", p.initMP4)
	case p.muxed && strings.HasPrefix(leaf, "seg_") && strings.HasSuffix(leaf, ".m4s"):
		idx, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(leaf, "seg_"), ".m4s"))
		if err != nil || idx < 0 || idx >= p.video.numSegs {
			http.NotFound(w, r)
			return
		}
		data, err := p.muxedSegment(ctx, idx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		serveBytes(w, r, "video/iso.segment", data)
	case p.muxed:
		http.NotFound(w, r)
	case !p.useTS && leaf == "video.m3u8":
		serveM3U8(w, r, p.videoM3U8)
	case !p.useTS && leaf == "audio.m3u8" && p.audio != nil:
		serveM3U8(w, r, p.audioM3U8)
	case !p.useTS && leaf == "video_init.mp4":
		serveBytes(w, r, "video/mp4", p.video.initData)
	case !p.useTS && leaf == "audio_init.mp4" && p.audio != nil:
		serveBytes(w, r, "audio/mp4", p.audio.initData)
	case !p.useTS && strings.HasPrefix(leaf, "video_seg_") && strings.HasSuffix(leaf, ".m4s"):
		p.serveM4SSegment(ctx, w, r, p.video, strings.TrimSuffix(strings.TrimPrefix(leaf, "video_seg_"), ".m4s"), "video/iso.segment")
	case !p.useTS && p.audio != nil && strings.HasPrefix(leaf, "audio_seg_") && strings.HasSuffix(leaf, ".m4s"):
		p.serveM4SSegment(ctx, w, r, p.audio, strings.TrimSuffix(strings.TrimPrefix(leaf, "audio_seg_"), ".m4s"), "audio/mp4")
	case p.useTS && strings.HasPrefix(leaf, "seg_") && strings.HasSuffix(leaf, ".ts"):
		idxStr := strings.TrimSuffix(strings.TrimPrefix(leaf, "seg_"), ".ts")
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 || idx >= p.video.numSegs {
			http.NotFound(w, r)
			return
		}
		p.serveTSSegment(ctx, w, r, idx)
	default:
		http.NotFound(w, r)
	}
}

func (p *sabrPlan) serveM4SSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, ts *sabrTrackState, numStr, ct string) {
	segNum, err := strconv.Atoi(numStr)
	if err != nil || segNum < 1 || (!p.src.Live && segNum > ts.numSegs) {
		http.NotFound(w, r)
		return
	}
	get := p.getSegment
	if p.src.Live {
		get = p.liveSegment
	}
	data, err := get(ctx, ts, segNum)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !p.src.Live || r.Method != http.MethodGet || r.Header.Get(subtitleAudioHeader) != "" {
		serveBytes(w, r, ct, data)
		return
	}

	protectedThrough := time.Now().Add(sabrLiveGrace)
	response := &sabrLiveSegmentResponse{ResponseWriter: w}
	serveBytes(response, r, ct, data)
	if response.status == http.StatusOK && response.written == len(data) {
		ts.mu.Lock()
		// A playlist published during the download renews its grace period.
		if !ts.liveUntil[segNum].After(protectedThrough) {
			delete(ts.liveUntil, segNum)
		}
		ts.mu.Unlock()
	}
}

type sabrLiveSegmentResponse struct {
	http.ResponseWriter
	status  int
	written int
}

func (w *sabrLiveSegmentResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *sabrLiveSegmentResponse) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if err == nil {
		w.written += n
	}
	return n, err
}

func serveBytes(w http.ResponseWriter, r *http.Request, ct string, data []byte) {
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func (p *sabrPlan) serveTSSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, segIdx int) {
	vStartSec := p.video.cumDurSec[segIdx]
	vEndSec := p.video.cumDurSec[segIdx+1]
	isLast := segIdx == p.video.numSegs-1

	rawVideo, err := p.getSegment(ctx, p.video, segIdx+1)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	vSamples, err := ParseMoofSegment(rawVideo, p.video.meta)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	var aSamples []fMP4Sample
	if p.audio != nil && p.audio.meta != nil {
		aSamples, err = p.loadAudioSamplesForWindow(ctx, vStartSec, vEndSec, segIdx == 0, isLast)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}

	var aMeta *InitTrackMeta
	if p.audio != nil {
		aMeta = p.audio.meta
	}
	tsBytes, err := muxDASHSegmentToTS(p.video.meta, vSamples, aMeta, aSamples)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, fmt.Sprintf("seg_%d.ts", segIdx), time.Time{}, bytes.NewReader(tsBytes))
}

func (p *sabrPlan) loadAudioSamplesForWindow(ctx context.Context, winStart, winEnd float64, isFirst, isLast bool) ([]fMP4Sample, error) {
	a := p.audio
	searchStart := max(0.0, winStart-0.5)
	searchEnd := winEnd + 0.5
	if isLast {
		searchEnd = math.MaxFloat64
	}

	var segNums []int
	for i := 1; i <= a.numSegs; i++ {
		rStart := a.cumDurSec[i-1]
		rEnd := a.cumDurSec[i]
		if rEnd >= searchStart && rStart <= searchEnd {
			segNums = append(segNums, i)
		}
	}
	if len(segNums) == 0 {
		return nil, nil
	}

	var filtered []fMP4Sample
	for _, sn := range segNums {
		samples, err := p.getAudioSamples(ctx, sn)
		if err != nil {
			return nil, err
		}
		for _, s := range samples {
			t := trackTimeSeconds(s.PTS, a.meta)
			if !isFirst && t < winStart {
				continue
			}
			if !isLast && t >= winEnd {
				continue
			}
			filtered = append(filtered, s)
		}
	}
	return filtered, nil
}

func (p *sabrPlan) getAudioSamples(ctx context.Context, segNum int) ([]fMP4Sample, error) {
	a := p.audio
	a.mu.Lock()
	if cached, ok := a.sampleCache[segNum]; ok {
		a.mu.Unlock()
		return cached, nil
	}
	a.mu.Unlock()

	raw, err := p.getSegment(ctx, a, segNum)
	if err != nil {
		return nil, err
	}
	samples, err := ParseMoofSegment(raw, a.meta)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	if _, exists := a.sampleCache[segNum]; !exists {
		if len(a.sampleOrder) >= sabrAudioSampleLimit {
			evict := a.sampleOrder[0]
			a.sampleOrder = a.sampleOrder[1:]
			delete(a.sampleCache, evict)
		}
		a.sampleOrder = append(a.sampleOrder, segNum)
		a.sampleCache[segNum] = samples
	}
	a.mu.Unlock()
	return samples, nil
}

func buildSABRFMP4MasterPlaylist(v, a *sabrTrackState) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	bw := v.track.Bitrate
	if bw <= 0 {
		bw = 2_000_000
	}
	var codecs []string
	if c := strings.TrimSpace(v.track.Codecs); c != "" {
		codecs = append(codecs, c)
	}
	if a != nil {
		if a.track.Bitrate > 0 {
			bw += a.track.Bitrate
		}
		if c := strings.TrimSpace(a.track.Codecs); c != "" {
			codecs = append(codecs, c)
		}
		ch := a.channels
		if ch <= 0 {
			ch = max(2, a.track.AudioChannels)
		}
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"Audio\",DEFAULT=YES,AUTOSELECT=YES,CHANNELS=\"%d\",URI=\"audio.m3u8\"\n", ch)
	}

	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d", bw, bw)
	if v.track.Width > 0 && v.track.Height > 0 {
		fmt.Fprintf(&b, ",RESOLUTION=%dx%d", v.track.Width, v.track.Height)
	}
	if v.track.FPS > 0 {
		fmt.Fprintf(&b, ",FRAME-RATE=%d.000", v.track.FPS)
	}
	if len(codecs) > 0 {
		fmt.Fprintf(&b, `,CODECS="%s"`, strings.Join(codecs, ","))
	}
	if v.videoRange != "" {
		fmt.Fprintf(&b, ",VIDEO-RANGE=%s", v.videoRange)
	}
	if a != nil {
		b.WriteString(`,AUDIO="audio"`)
	}
	b.WriteString("\nvideo.m3u8\n")
	return b.String()
}

func buildSABRFMP4MediaPlaylist(ts *sabrTrackState, initURI, segPrefix string) string {
	maxSec := 1.0
	for i := 1; i <= ts.numSegs; i++ {
		if d := ts.cumDurSec[i] - ts.cumDurSec[i-1]; d > maxSec {
			maxSec = d
		}
	}
	targetDur := max(1, int(math.Ceil(maxSec)))

	var b strings.Builder
	b.Grow(256 + ts.numSegs*40)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", initURI)
	for i := 1; i <= ts.numSegs; i++ {
		dur := max(0.001, ts.cumDurSec[i]-ts.cumDurSec[i-1])
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n", dur)
		fmt.Fprintf(&b, "%s%d.m4s\n", segPrefix, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// muxedInit is the init of the muxed fMP4 stream, saying dur when given.
func (p *sabrPlan) muxedInit(dur time.Duration) ([]byte, error) {
	var aInit []byte
	var aMeta *InitTrackMeta
	if p.audio != nil {
		aInit, aMeta = p.audio.initData, p.audio.meta
	}
	return buildDASHMuxedInit(p.video.initData, p.video.meta, aInit, aMeta, p.video.track.Width, p.video.track.Height, dur)
}

// muxedSegment is the video's segment i (0-based) as one fMP4 fragment, the
// audio of its time muxed in, as serveTSSegment cuts it for MPEG-TS.
func (p *sabrPlan) muxedSegment(ctx context.Context, i int) ([]byte, error) {
	cum, n := p.video.cumDurSec, p.video.numSegs
	raw, err := p.getSegment(ctx, p.video, i+1)
	if err != nil {
		return nil, err
	}
	vSamples, err := ParseMoofSegment(raw, p.video.meta)
	if err != nil {
		return nil, err
	}
	var aMeta *InitTrackMeta
	var aSamples []fMP4Sample
	if p.audio != nil {
		aMeta = p.audio.meta
		if aSamples, err = p.loadAudioSamplesForWindow(ctx, cum[i], cum[i+1], i == 0, i == n-1); err != nil {
			return nil, err
		}
	}
	return muxDASHSegmentToFMP4(uint32(i+1), p.video.meta, vSamples, aMeta, aSamples)
}

func buildSABRMuxedPlaylist(v *sabrTrackState) string {
	maxSec := 1.0
	for i := 1; i <= v.numSegs; i++ {
		maxSec = max(maxSec, v.cumDurSec[i]-v.cumDurSec[i-1])
	}
	var b strings.Builder
	b.Grow(256 + v.numSegs*36)
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", max(1, int(math.Ceil(maxSec))))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i := 0; i < v.numSegs; i++ {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n", max(0.001, v.cumDurSec[i+1]-v.cumDurSec[i]))
		fmt.Fprintf(&b, "seg_%d.m4s\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func buildSABRTSPlaylist(v *sabrTrackState) string {
	maxSec := 1.0
	for i := 1; i <= v.numSegs; i++ {
		if d := v.cumDurSec[i] - v.cumDurSec[i-1]; d > maxSec {
			maxSec = d
		}
	}
	targetDur := max(1, int(math.Ceil(maxSec)))

	var b strings.Builder
	b.Grow(192 + v.numSegs*32)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i := 0; i < v.numSegs; i++ {
		dur := max(0.001, v.cumDurSec[i+1]-v.cumDurSec[i])
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n", dur)
		fmt.Fprintf(&b, "seg_%d.ts\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}
