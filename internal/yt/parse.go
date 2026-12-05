package yt

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// extractJSONObject extracts the first balanced JSON object starting after marker.
func extractJSONObject(src, marker string) []byte {
	idx := strings.Index(src, marker)
	if idx < 0 {
		return nil
	}
	s := src[idx+len(marker):]
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return nil
	}
	s = s[start:]
	depth, inStr, esc := 0, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return []byte(s[:i+1])
			}
		}
	}
	return nil
}

// extractYTCfg extracts the largest ytcfg.set({...}) JSON object from page HTML.
func extractYTCfg(htmlStr string) (map[string]any, string) {
	var best map[string]any
	var bestRaw string
	offset := 0
	for {
		idx := strings.Index(htmlStr[offset:], "ytcfg.set(")
		if idx < 0 {
			break
		}
		start := offset + idx
		raw := extractJSONObject(htmlStr[start:], "ytcfg.set(")
		if len(raw) > len(bestRaw) {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["INNERTUBE_CLIENT_VERSION"] != nil {
				best = m
				bestRaw = string(raw)
			}
		}
		offset = start + len("ytcfg.set(")
	}
	return best, bestRaw
}

var (
	reYTAtN          = regexp.MustCompile(`window\.ytAtN\(\s*(\{[\s\S]*?\})\s*\)`)
	reHexEscape      = regexp.MustCompile(`\\x([0-9A-Fa-f]{2})`)
	reBotGuardURL    = regexp.MustCompile(`//www\.google\.com/js/th/[^"'\\]+\.js`)
	reChapterLine    = regexp.MustCompile(`(?m)^\s*((?:\d{1,2}:)?\d{1,2}:\d{2})\s*[-–—|]?\s*(.+?)\s*$`)
	reLooseKey       = regexp.MustCompile(`([{,]\s*)([A-Za-z0-9_$]+)\s*:`)
	reTrailingComma  = regexp.MustCompile(`,\s*([\]}])`)
	reSingleQuoteStr = regexp.MustCompile(`'((?:[^'\\]|\\[\s\S])*)'`)
	reCodecParam     = regexp.MustCompile(`codecs="([^"]+)"`)
	rePlayerJSURL    = regexp.MustCompile(`"jsUrl":"([^"]+)"`)
	rePlayerSTS      = regexp.MustCompile(`signatureTimestamp[:=]\s*(\d+)`)
)

// ExtractSTS reads YouTube's signatureTimestamp from player base.js,
// returning 0 when absent.
func ExtractSTS(baseJS string) int {
	m := rePlayerSTS.FindStringSubmatch(baseJS)
	if len(m) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// extractBotGuardChallenge parses the embedded window.ytAtN(...) BotGuard
// challenge from a YouTube HTML page.
func extractBotGuardChallenge(htmlStr string) *BotGuardChallenge {
	m := reYTAtN.FindStringSubmatch(htmlStr)
	if len(m) < 2 {
		return nil
	}
	loose := m[1]
	// Convert single-quoted JS strings to JSON double-quoted strings.
	normalized := reSingleQuoteStr.ReplaceAllStringFunc(loose, func(tok string) string {
		inner := tok[1 : len(tok)-1]
		inner = strings.ReplaceAll(inner, `\'`, `'`)
		inner = reHexEscape.ReplaceAllStringFunc(inner, func(hx string) string {
			v, err := strconv.ParseUint(hx[2:], 16, 8)
			if err != nil {
				return hx
			}
			return string(byte(v))
		})
		b, _ := json.Marshal(inner)
		return string(b)
	})
	normalized = reTrailingComma.ReplaceAllString(normalized, "$1")
	normalized = reLooseKey.ReplaceAllString(normalized, `$1"$2":`)

	var top map[string]any
	if err := json.Unmarshal([]byte(normalized), &top); err != nil {
		return nil
	}
	var bg map[string]any
	if rStr, ok := top["R"].(string); ok {
		var rObj map[string]any
		if json.Unmarshal([]byte(rStr), &rObj) == nil {
			bg, _ = rObj["bgChallenge"].(map[string]any)
		}
	} else if rObj, ok := top["R"].(map[string]any); ok {
		bg, _ = rObj["bgChallenge"].(map[string]any)
	}
	if bg == nil {
		return nil
	}
	ch := &BotGuardChallenge{
		Program:    asString(bg["program"]),
		GlobalName: asString(bg["globalName"]),
	}
	if uObj, ok := bg["interpreterUrl"].(map[string]any); ok {
		u := asString(uObj["privateDoNotAccessOrElseTrustedResourceUrlWrappedValue"])
		if strings.HasPrefix(u, "//") {
			u = "https:" + u
		}
		ch.InterpreterURL = u
	}
	if sObj, ok := bg["interpreterJavascript"].(map[string]any); ok {
		ch.InterpreterJS = asString(sObj["privateDoNotAccessOrElseSafeScriptWrappedValue"])
	}
	if ch.InterpreterURL == "" && ch.InterpreterJS == "" {
		if u := reBotGuardURL.FindString(htmlStr); u != "" {
			ch.InterpreterURL = "https:" + u
		}
	}
	if ch.Program == "" || ch.GlobalName == "" {
		return nil
	}
	return ch
}

// --- Defensive JSON traversal helpers ---

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	}
	return ""
}

func asInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	}
	return 0
}

func asUint64(v any) uint64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return uint64(x)
		}
	case string:
		n, _ := strconv.ParseUint(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}

func getPath(root any, keys ...string) any {
	cur := root
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

// textOf extracts plain text from YouTube's simpleText / runs / content shapes.
func textOf(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	m := asMap(v)
	if m == nil {
		return ""
	}
	if s, ok := m["simpleText"].(string); ok {
		return strings.TrimSpace(s)
	}
	if s, ok := m["content"].(string); ok {
		return strings.TrimSpace(s)
	}
	if runs := asSlice(m["runs"]); len(runs) > 0 {
		var b strings.Builder
		for _, r := range runs {
			if rm := asMap(r); rm != nil {
				b.WriteString(asString(rm["text"]))
			}
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

func bestThumbnail(v any) string {
	m := asMap(v)
	if m == nil {
		return ""
	}
	var list []any
	if ts := asSlice(m["thumbnails"]); len(ts) > 0 {
		list = ts
	} else if srcs := asSlice(m["sources"]); len(srcs) > 0 {
		list = srcs
	} else if img := asMap(m["image"]); img != nil {
		return bestThumbnail(img)
	}
	best := ""
	bestW := -1
	for _, item := range list {
		im := asMap(item)
		if im == nil {
			continue
		}
		u := strings.TrimSpace(asString(im["url"]))
		if u == "" {
			continue
		}
		w := asInt(im["width"])
		// Prefer medium-high thumbnails (~480-720w) without grabbing gigantic banners.
		if best == "" || (w > bestW && w <= 960) || (bestW > 960 && w < bestW) {
			best = u
			bestW = w
		}
	}
	if strings.HasPrefix(best, "//") {
		best = "https:" + best
	}
	return best
}

func parseDurationText(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return total
}

func formatDurationSec(sec int) string {
	if sec <= 0 {
		return ""
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func normalizeThumb(videoID, u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "//") {
		u = "https:" + u
	}
	if u != "" {
		return u
	}
	if videoID != "" {
		return "https://i.ytimg.com/vi/" + videoID + "/hqdefault.jpg"
	}
	return ""
}

// parseLegacyVideoRenderer parses videoRenderer, compactVideoRenderer,
// gridVideoRenderer, and playlistVideoRenderer objects.
func parseLegacyVideoRenderer(m map[string]any) (Video, bool) {
	id := asString(m["videoId"])
	if !videoIDRe.MatchString(id) {
		return Video{}, false
	}
	title := textOf(m["title"])
	if title == "" {
		title = textOf(m["headline"])
	}
	if title == "" {
		return Video{}, false
	}
	v := Video{
		ID:           id,
		Title:        title,
		Cover:        normalizeThumb(id, bestThumbnail(m["thumbnail"])),
		DurationText: textOf(m["lengthText"]),
		ViewText:     textOf(m["shortViewCountText"]),
		PublishText:  textOf(m["publishedTimeText"]),
	}
	if v.ViewText == "" {
		v.ViewText = textOf(m["viewCountText"])
	}
	if v.DurationText == "" {
		// Check thumbnailOverlays for time status badge.
		for _, ov := range asSlice(m["thumbnailOverlays"]) {
			if tr := asMap(getPath(ov, "thumbnailOverlayTimeStatusRenderer")); tr != nil {
				if style := asString(tr["style"]); style == "LIVE" {
					v.IsLive = true
				}
				if t := textOf(tr["text"]); t != "" {
					v.DurationText = t
				}
			}
		}
	}
	v.DurationSec = parseDurationText(v.DurationText)

	// Author & ChannelID
	for _, field := range []string{"ownerText", "longBylineText", "shortBylineText"} {
		if f := asMap(m[field]); f != nil {
			if v.Author == "" {
				v.Author = textOf(f)
			}
			if v.ChannelID == "" {
				for _, run := range asSlice(f["runs"]) {
					if bid := asString(getPath(run, "navigationEndpoint", "browseEndpoint", "browseId")); strings.HasPrefix(bid, "UC") {
						v.ChannelID = bid
						break
					}
				}
			}
		}
	}
	if av := bestThumbnail(getPath(m, "channelThumbnailSupportedRenderers", "channelThumbnailWithLinkRenderer", "thumbnail")); av != "" {
		v.AuthorAvatar = av
	} else if av := bestThumbnail(getPath(m, "channelThumbnail")); av != "" {
		v.AuthorAvatar = av
	}

	// Detect live badges.
	for _, b := range asSlice(m["badges"]) {
		style := asString(getPath(b, "metadataBadgeRenderer", "style"))
		lbl := strings.ToUpper(asString(getPath(b, "metadataBadgeRenderer", "label")))
		if strings.Contains(style, "LIVE") || lbl == "LIVE" || lbl == "直播" {
			v.IsLive = true
		}
	}
	if strings.EqualFold(v.DurationText, "LIVE") || v.DurationText == "直播" {
		v.IsLive = true
	}
	return v, true
}

// parseLockupViewModel parses YouTube's 2025-2026 lockupViewModel nodes used
// across topic channels, home feeds, and related sidebars.
func parseLockupViewModel(m map[string]any) (Video, bool) {
	if ct := asString(m["contentType"]); ct != "" && !strings.Contains(ct, "VIDEO") && !strings.Contains(ct, "PODCAST") {
		return Video{}, false
	}
	id := asString(m["contentId"])
	if !videoIDRe.MatchString(id) {
		id = asString(getPath(m, "rendererContext", "commandContext", "onTap", "innertubeCommand", "watchEndpoint", "videoId"))
	}
	if !videoIDRe.MatchString(id) {
		return Video{}, false
	}
	md := asMap(getPath(m, "metadata", "lockupMetadataViewModel"))
	title := textOf(getPath(md, "title"))
	if title == "" {
		return Video{}, false
	}
	v := Video{
		ID:    id,
		Title: title,
		Cover: normalizeThumb(id, bestThumbnail(getPath(m, "contentImage", "thumbnailViewModel", "image"))),
	}
	// Duration / Live overlay inside thumbnailViewModel.overlays
	for _, ov := range asSlice(getPath(m, "contentImage", "thumbnailViewModel", "overlays")) {
		for _, badge := range asSlice(getPath(ov, "thumbnailBottomOverlayViewModel", "badges")) {
			tb := asMap(getPath(badge, "thumbnailBadgeViewModel"))
			if tb == nil {
				continue
			}
			txt := asString(tb["text"])
			style := asString(tb["badgeStyle"])
			if strings.Contains(style, "LIVE") || strings.EqualFold(txt, "LIVE") || txt == "直播" {
				v.IsLive = true
			}
			if txt != "" && v.DurationText == "" {
				v.DurationText = txt
			}
		}
	}
	v.DurationSec = parseDurationText(v.DurationText)

	// Author avatar & channel link
	if av := bestThumbnail(getPath(md, "image", "decoratedAvatarViewModel", "avatar", "avatarViewModel", "image")); av != "" {
		v.AuthorAvatar = av
	}
	if bid := asString(getPath(md, "image", "decoratedAvatarViewModel", "rendererContext", "commandContext", "onTap", "innertubeCommand", "browseEndpoint", "browseId")); strings.HasPrefix(bid, "UC") {
		v.ChannelID = bid
	}

	// Metadata rows: row 0 = channel name, row 1 = views + publish time
	rows := asSlice(getPath(md, "metadata", "contentMetadataViewModel", "metadataRows"))
	for i, r := range rows {
		parts := asSlice(getPath(r, "metadataParts"))
		for j, p := range parts {
			txt := textOf(getPath(p, "text"))
			if txt == "" {
				continue
			}
			if i == 0 && j == 0 && v.Author == "" {
				v.Author = txt
			} else if v.ViewText == "" {
				v.ViewText = txt
			} else if v.PublishText == "" {
				v.PublishText = txt
			}
		}
	}
	return v, true
}

// parseShortsLockup parses the shortsLockupViewModel cards of Shorts shelves
// in search results and feeds. Their cover is the 9:16 frame.
func parseShortsLockup(m map[string]any) (Video, bool) {
	id := asString(getPath(m, "onTap", "innertubeCommand", "reelWatchEndpoint", "videoId"))
	if !videoIDRe.MatchString(id) {
		id = strings.TrimPrefix(asString(m["entityId"]), "shorts-shelf-item-")
	}
	if !videoIDRe.MatchString(id) {
		return Video{}, false
	}
	title := asString(getPath(m, "overlayMetadata", "primaryText", "content"))
	if title == "" {
		return Video{}, false
	}
	return Video{
		ID:       id,
		Title:    title,
		ViewText: asString(getPath(m, "overlayMetadata", "secondaryText", "content")),
		Cover:    normalizeThumb(id, bestThumbnail(getPath(m, "thumbnailViewModel", "thumbnailViewModel", "image"))),
		IsShort:  true,
	}, true
}

// parseTileRenderer parses YouTube TVHTML5 tileRenderer video items returned
// by authenticated OAuth2 TVHTML5 browse feeds (Home, Subscriptions, History, WL, Liked).
func parseTileRenderer(m map[string]any) (Video, bool) {
	if ct := asString(m["contentType"]); ct != "" && !strings.Contains(ct, "VIDEO") {
		return Video{}, false
	}
	id := asString(getPath(m, "onSelectCommand", "watchEndpoint", "videoId"))
	if !videoIDRe.MatchString(id) {
		id = asString(m["contentId"])
	}
	if !videoIDRe.MatchString(id) {
		return Video{}, false
	}
	md := asMap(getPath(m, "metadata", "tileMetadataRenderer"))
	title := textOf(getPath(md, "title"))
	if title == "" {
		return Video{}, false
	}
	hdr := asMap(getPath(m, "header", "tileHeaderRenderer"))
	v := Video{
		ID:    id,
		Title: title,
		Cover: normalizeThumb(id, bestThumbnail(getPath(hdr, "thumbnail"))),
	}
	for _, ov := range asSlice(getPath(hdr, "thumbnailOverlays")) {
		ts := asMap(ov)
		if ts == nil {
			continue
		}
		if r := asMap(ts["thumbnailOverlayTimeStatusRenderer"]); r != nil {
			txt := textOf(r["text"])
			style := asString(r["style"])
			if strings.Contains(style, "LIVE") || strings.EqualFold(txt, "LIVE") || txt == "直播" {
				v.IsLive = true
			}
			if txt != "" && v.DurationText == "" {
				v.DurationText = txt
			}
		}
	}
	v.DurationSec = parseDurationText(v.DurationText)

	// Parse metadata lines (line 0 = author/channel, subsequent lines = views/date)
	for i, line := range asSlice(getPath(md, "lines")) {
		items := asSlice(getPath(line, "lineRenderer", "items"))
		for j, item := range items {
			txtNode := getPath(item, "lineItemRenderer", "text")
			txt := textOf(txtNode)
			if txt == "" || txt == "•" { // the TV client's separator between views and date
				continue
			}
			if v.ChannelID == "" {
				if runs := asSlice(getPath(txtNode, "runs")); len(runs) > 0 {
					if bid := asString(getPath(runs[0], "navigationEndpoint", "browseEndpoint", "browseId")); strings.HasPrefix(bid, "UC") {
						v.ChannelID = bid
					}
				}
			}
			if i == 0 && j == 0 && v.Author == "" {
				v.Author = txt
			} else if v.ViewText == "" {
				v.ViewText = txt
			} else if v.PublishText == "" {
				v.PublishText = txt
			}
		}
	}
	return v, true
}

// collectVideosAndContinuation recursively walks an InnerTube JSON response to
// collect deduplicated videos and the next feed continuation token. A TV
// shelf's row has a continuation of its own, paging that row sideways; it is
// not the feed's.
func collectVideosAndContinuation(root any) ([]Video, string) {
	var videos []Video
	seen := map[string]bool{}
	var cont string

	var walk func(node any, inRow bool)
	walk = func(node any, inRow bool) {
		switch x := node.(type) {
		case map[string]any:
			for _, key := range []string{"videoRenderer", "compactVideoRenderer", "gridVideoRenderer", "playlistVideoRenderer"} {
				if vm := asMap(x[key]); vm != nil {
					if v, ok := parseLegacyVideoRenderer(vm); ok && !seen[v.ID] {
						seen[v.ID] = true
						videos = append(videos, v)
					}
				}
			}
			if lm := asMap(x["lockupViewModel"]); lm != nil {
				if v, ok := parseLockupViewModel(lm); ok && !seen[v.ID] {
					seen[v.ID] = true
					videos = append(videos, v)
				}
			}
			if sm := asMap(x["shortsLockupViewModel"]); sm != nil {
				if v, ok := parseShortsLockup(sm); ok && !seen[v.ID] {
					seen[v.ID] = true
					videos = append(videos, v)
				}
			}
			if tm := asMap(x["tileRenderer"]); tm != nil {
				if v, ok := parseTileRenderer(tm); ok && !seen[v.ID] {
					seen[v.ID] = true
					videos = append(videos, v)
				}
			}
			if cont == "" && !inRow {
				if tok := asString(getPath(x, "continuationItemRenderer", "continuationEndpoint", "continuationCommand", "token")); tok != "" {
					cont = tok
				} else if tok := asString(getPath(x, "nextContinuationData", "continuation")); tok != "" {
					cont = tok
				}
			}
			for k, val := range x {
				// Skip comment sections so feed traversal never steals comment tokens.
				if k == "comments" || k == "liveChat" || k == "frameworkUpdates" {
					continue
				}
				walk(val, inRow || k == "horizontalListRenderer")
			}
		case []any:
			for _, item := range x {
				walk(item, inRow)
			}
		}
	}
	walk(root, false)
	return videos, cont
}

// parseFormats parses streamingData.adaptiveFormats (and legacy formats) from
// ytInitialPlayerResponse.
func parseFormats(streamingData map[string]any) []Format {
	var out []Format
	addList := func(raw []any) {
		for _, item := range raw {
			m := asMap(item)
			if m == nil {
				continue
			}
			mime := asString(m["mimeType"])
			var codecs string
			if cm := reCodecParam.FindStringSubmatch(mime); len(cm) > 1 {
				codecs = cm[1]
			}
			isVideo := strings.HasPrefix(strings.ToLower(mime), "video/")
			isAudio := strings.HasPrefix(strings.ToLower(mime), "audio/")
			if !isVideo && !isAudio {
				continue
			}
			tc := asString(getPath(m, "colorInfo", "transferCharacteristics"))
			isHDR := strings.Contains(tc, "SMPTEST2084") || strings.Contains(tc, "ARIB_STD_B67")
			xtags := asString(m["xtags"])
			isDRC := m["isDrc"] == true || strings.Contains(xtags, "drc")
			f := Format{
				Itag:          asInt(m["itag"]),
				LastModified:  asUint64(m["lastModified"]),
				Xtags:         xtags,
				MimeType:      mime,
				Codecs:        codecs,
				Width:         asInt(m["width"]),
				Height:        asInt(m["height"]),
				FPS:           asInt(m["fps"]),
				Bitrate:       asInt(m["bitrate"]),
				QualityLabel:  asString(m["qualityLabel"]),
				AudioChannels: asInt(m["audioChannels"]),
				AudioTrackID:  asString(getPath(m, "audioTrack", "id")),
				IsHDR:         isHDR,
				IsDRC:         isDRC,
				IsVideo:       isVideo,
				IsAudio:       isAudio,
				URL:           asString(m["url"]),
			}
			if f.Itag > 0 {
				out = append(out, f)
			}
		}
	}
	addList(asSlice(streamingData["adaptiveFormats"]))
	return out
}

func parseCaptions(playerResp map[string]any) []SubtitleTrack {
	raw := asSlice(getPath(playerResp, "captions", "playerCaptionsTracklistRenderer", "captionTracks"))
	var out []SubtitleTrack
	for _, item := range raw {
		m := asMap(item)
		if m == nil {
			continue
		}
		base := asString(m["baseUrl"])
		lang := asString(m["languageCode"])
		if base == "" || lang == "" {
			continue
		}
		name := textOf(m["name"])
		if name == "" {
			name = lang
		}
		out = append(out, SubtitleTrack{
			Lang:    lang,
			Name:    name,
			BaseURL: base,
			Auto:    asString(m["kind"]) == "asr",
		})
	}
	return out
}

func parseChapters(initData map[string]any, desc string) []Chapter {
	var out []Chapter
	seen := map[int]bool{}
	var walk func(node any)
	walk = func(node any) {
		switch x := node.(type) {
		case map[string]any:
			if ch := asMap(x["chapterRenderer"]); ch != nil {
				title := textOf(ch["title"])
				startSec := asInt(ch["timeRangeStartMillis"]) / 1000
				if title != "" && !seen[startSec] {
					seen[startSec] = true
					out = append(out, Chapter{Title: title, StartSec: startSec})
				}
			}
			if mm := asMap(x["macroMarkersListItemRenderer"]); mm != nil {
				title := textOf(mm["title"])
				ts := textOf(mm["timeDescription"])
				startSec := parseDurationText(ts)
				if title != "" && ts != "" && !seen[startSec] {
					seen[startSec] = true
					out = append(out, Chapter{Title: title, StartSec: startSec})
				}
			}
			for _, v := range x {
				walk(v)
			}
		case []any:
			for _, it := range x {
				walk(it)
			}
		}
	}
	walk(initData)
	if len(out) >= 2 {
		return out
	}

	// Fallback: parse "00:00 Intro" timestamps in description when >= 3 lines match.
	var parsed []Chapter
	seenDesc := map[int]bool{}
	for _, m := range reChapterLine.FindAllStringSubmatch(desc, 60) {
		sec := parseDurationText(m[1])
		title := strings.TrimSpace(m[2])
		if title != "" && !seenDesc[sec] {
			seenDesc[sec] = true
			parsed = append(parsed, Chapter{Title: title, StartSec: sec})
		}
	}
	if len(parsed) >= 3 {
		return parsed
	}
	return nil
}

// parseWatchInitialData extracts rich detail, related videos, and the initial
// comments continuation token from ytInitialData on /watch.
func parseWatchInitialData(initData map[string]any, detail *VideoDetail) {
	var findDetail func(node any)
	findDetail = func(node any) {
		switch x := node.(type) {
		case map[string]any:
			if vp := asMap(x["videoPrimaryInfoRenderer"]); vp != nil {
				if t := textOf(vp["title"]); t != "" && detail.Title == "" {
					detail.Title = t
				}
				if v := textOf(getPath(vp, "viewCount", "videoViewCountRenderer", "shortViewCount")); v != "" {
					detail.ViewText = v
				} else if v := textOf(getPath(vp, "viewCount", "videoViewCountRenderer", "viewCount")); v != "" {
					detail.ViewText = v
				}
				if d := textOf(vp["relativeDateText"]); d != "" {
					detail.PublishText = d
				} else if d := textOf(vp["dateText"]); d != "" {
					detail.PublishText = d
				}
				// Extract like count/state from segmentedLikeDislikeButtonViewModel or toggleButtonRenderer.
				findLikes(vp, detail)
			}
			if vs := asMap(x["videoSecondaryInfoRenderer"]); vs != nil {
				if own := asMap(getPath(vs, "owner", "videoOwnerRenderer")); own != nil {
					if a := textOf(own["title"]); a != "" {
						detail.Author = a
					}
					if av := bestThumbnail(own["thumbnail"]); av != "" {
						detail.AuthorAvatar = av
					}
					if sc := textOf(own["subscriberCountText"]); sc != "" {
						detail.SubCountText = sc
					}
					if bid := asString(getPath(own, "navigationEndpoint", "browseEndpoint", "browseId")); strings.HasPrefix(bid, "UC") {
						detail.ChannelID = bid
					}
				}
				if sub := asMap(getPath(vs, "subscribeButton", "subscribeButtonRenderer")); sub != nil {
					detail.Subscribed = sub["subscribed"] == true
				}
				if desc := textOf(vs["attributedDescription"]); desc != "" {
					detail.FullDescription = desc
				} else if desc := textOf(vs["description"]); desc != "" {
					detail.FullDescription = desc
				}
			}
			// Comments section continuation token.
			if detail.CommentsToken == "" {
				if is := asMap(x["itemSectionRenderer"]); is != nil {
					secID := asString(is["sectionIdentifier"])
					targetID := asString(is["targetId"])
					if secID == "comment-item-section" || targetID == "comments-section" {
						for _, item := range asSlice(is["contents"]) {
							if tok := asString(getPath(item, "continuationItemRenderer", "continuationEndpoint", "continuationCommand", "token")); tok != "" {
								detail.CommentsToken = tok
								break
							}
						}
					}
				}
			}
			for _, v := range x {
				findDetail(v)
			}
		case []any:
			for _, it := range x {
				findDetail(it)
			}
		}
	}
	findDetail(initData)

	// Related videos from twoColumnWatchNextResults.secondaryResults.
	secRes := getPath(initData, "contents", "twoColumnWatchNextResults", "secondaryResults")
	if secRes != nil {
		detail.Related, _ = collectVideosAndContinuation(secRes)
	}
}

func findLikes(node any, detail *VideoDetail) {
	switch x := node.(type) {
	case map[string]any:
		if lb := asMap(x["likeButtonViewModel"]); lb != nil {
			if t := asString(getPath(lb, "toggleButtonViewModel", "toggleButtonViewModel", "defaultButtonViewModel", "buttonViewModel", "title")); t != "" && detail.LikesText == "" {
				detail.LikesText = t
			}
			if getPath(lb, "toggleButtonViewModel", "toggleButtonViewModel", "isTogglingDisabled") == false {
				if asString(getPath(lb, "likeStatusEntity", "likeStatus")) == "LIKE" {
					detail.Liked = true
				}
			}
		}
		for _, v := range x {
			findLikes(v, detail)
		}
	case []any:
		for _, it := range x {
			findLikes(it, detail)
		}
	}
}

// parseCommentsResponse decodes both YouTube's modern Entity Store comments
// (commentViewModel + commentEntityPayload) and legacy commentRenderer trees.
func parseCommentsResponse(root map[string]any) CommentPage {
	// Index modern commentEntityPayload objects by entityKey.
	entities := map[string]map[string]any{}
	for _, mut := range asSlice(getPath(root, "frameworkUpdates", "entityBatchUpdate", "mutations")) {
		m := asMap(mut)
		if m == nil {
			continue
		}
		key := asString(m["entityKey"])
		if payload := asMap(getPath(m, "payload", "commentEntityPayload")); payload != nil && key != "" {
			entities[key] = payload
		}
	}

	var page CommentPage
	seen := map[string]bool{}

	var walk func(node any)
	walk = func(node any) {
		switch x := node.(type) {
		case map[string]any:
			if hdr := asMap(x["commentsHeaderRenderer"]); hdr != nil && page.TotalText == "" {
				page.TotalText = textOf(hdr["countText"])
			}
			if ct := asMap(x["commentThreadRenderer"]); ct != nil {
				var c Comment
				var ok bool
				if vm := asMap(getPath(ct, "commentViewModel", "commentViewModel")); vm != nil {
					c, ok = parseEntityComment(vm, entities)
				} else if cr := asMap(getPath(ct, "comment", "commentRenderer")); cr != nil {
					c, ok = parseLegacyComment(cr)
				}
				if ok {
					// Attach reply continuation if present.
					if rep := asMap(getPath(ct, "replies", "commentRepliesRenderer")); rep != nil {
						for _, contItem := range asSlice(rep["contents"]) {
							if tok := asString(getPath(contItem, "continuationItemRenderer", "continuationEndpoint", "continuationCommand", "token")); tok != "" {
								c.ReplyToken = tok
								break
							}
						}
						if c.ReplyCount == 0 {
							if lbl := textOf(getPath(rep, "viewReplies", "buttonRenderer", "text")); lbl != "" {
								c.ReplyCount = extractFirstInt(lbl)
							}
						}
					}
					if !seen[c.ID] {
						seen[c.ID] = true
						page.Items = append(page.Items, c)
					}
				}
				return
			}
			// Standalone replies (not wrapped in commentThreadRenderer).
			if vm := asMap(x["commentViewModel"]); vm != nil {
				if inner := asMap(vm["commentViewModel"]); inner != nil {
					vm = inner
				}
				if c, ok := parseEntityComment(vm, entities); ok && !seen[c.ID] {
					seen[c.ID] = true
					page.Items = append(page.Items, c)
				}
				return
			}
			if cr := asMap(x["commentRenderer"]); cr != nil {
				if c, ok := parseLegacyComment(cr); ok && !seen[c.ID] {
					seen[c.ID] = true
					page.Items = append(page.Items, c)
				}
				return
			}
			if tok := asString(getPath(x, "continuationItemRenderer", "continuationEndpoint", "continuationCommand", "token")); tok != "" && page.Continuation == "" {
				page.Continuation = tok
			}
			for _, v := range x {
				walk(v)
			}
		case []any:
			for _, it := range x {
				walk(it)
			}
		}
	}
	walk(root)
	page.HasMore = page.Continuation != ""
	return page
}

func parseEntityComment(vm map[string]any, entities map[string]map[string]any) (Comment, bool) {
	key := asString(vm["commentKey"])
	ent := entities[key]
	if ent == nil {
		return Comment{}, false
	}
	props := asMap(ent["properties"])
	author := asMap(ent["author"])
	toolbar := asMap(ent["toolbar"])
	text := asString(getPath(props, "content", "content"))
	if text == "" {
		return Comment{}, false
	}
	id := asString(props["commentId"])
	if id == "" {
		id = key
	}
	c := Comment{
		ID:         id,
		Author:     asString(author["displayName"]),
		ChannelID:  asString(author["channelId"]),
		Avatar:     normalizeThumb("", asString(author["avatarThumbnailUrl"])),
		Text:       text,
		TimeText:   asString(props["publishedTime"]),
		Likes:      asString(toolbar["likeCountNotliked"]),
		ReplyCount: extractFirstInt(asString(toolbar["replyCount"])),
		Pinned:     vm["pinnedText"] != nil,
		Hearted:    asString(toolbar["heartActiveTooltip"]) != "",
	}
	if c.Likes == "" {
		c.Likes = asString(toolbar["likeCountLiked"])
	}
	return c, true
}

func parseLegacyComment(cr map[string]any) (Comment, bool) {
	text := textOf(cr["contentText"])
	if text == "" {
		return Comment{}, false
	}
	id := asString(cr["commentId"])
	if id == "" {
		id = text[:min(24, len(text))]
	}
	return Comment{
		ID:         id,
		Author:     textOf(cr["authorText"]),
		ChannelID:  asString(getPath(cr, "authorEndpoint", "browseEndpoint", "browseId")),
		Avatar:     bestThumbnail(cr["authorThumbnail"]),
		Text:       text,
		TimeText:   textOf(cr["publishedTimeText"]),
		Likes:      textOf(cr["voteCount"]),
		ReplyCount: asInt(cr["replyCount"]),
		Pinned:     cr["pinnedCommentBadge"] != nil,
	}, true
}

var reDigits = regexp.MustCompile(`\d+`)

func extractFirstInt(s string) int {
	m := reDigits.FindString(s)
	if m == "" {
		return 0
	}
	n, _ := strconv.Atoi(m)
	return n
}

// parseJSON3Subtitles decodes YouTube's timedtext &fmt=json3 payload.
func parseJSON3Subtitles(raw []byte) []SubtitleCue {
	var doc struct {
		Events []struct {
			TStartMs int64 `json:"tStartMs"`
			DDurMs   int64 `json:"dDurationMs"`
			Segs     []struct {
				UTF8 string `json:"utf8"`
			} `json:"segs"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	var out []SubtitleCue
	for _, ev := range doc.Events {
		if len(ev.Segs) == 0 {
			continue
		}
		var b strings.Builder
		for _, seg := range ev.Segs {
			b.WriteString(seg.UTF8)
		}
		txt := strings.TrimSpace(html.UnescapeString(b.String()))
		if txt == "" || txt == "\n" {
			continue
		}
		durMs := ev.DDurMs
		if durMs <= 0 {
			durMs = 2500
		}
		out = append(out, SubtitleCue{
			Start: time.Duration(ev.TStartMs) * time.Millisecond,
			End:   time.Duration(ev.TStartMs+durMs) * time.Millisecond,
			Text:  txt,
		})
	}
	return out
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}
