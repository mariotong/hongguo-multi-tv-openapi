package tvbox

import (
	"archive/zip"
	"bytes"
	"html"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	cueTimeRe   = regexp.MustCompile(`((?:\d+:)?\d{1,2}:\d{2}(?:[,.]\d{1,3})?)\s*-->\s*((?:\d+:)?\d{1,2}:\d{2}(?:[,.]\d{1,3})?)`)
	assOverride = regexp.MustCompile(`\{[^}]*\}`)
	subTagRe    = regexp.MustCompile(`<[^>]*>`)
)

// ParseSubtitle parses SRT, WebVTT or ASS/SSA text into cues sorted by start.
// The format is detected from content, with nameOrURL's extension as a hint.
// A ZIP archive (as online subtitle sites serve) is unpacked first.
func ParseSubtitle(data []byte, nameOrURL string) []SubtitleCue {
	if inner, name, ok := unzipSubtitle(data); ok {
		data, nameOrURL = decodeCharset(inner, "text/plain"), name
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	ext := strings.ToLower(pathExt(nameOrURL))
	var cues []SubtitleCue
	if strings.Contains(text, "[Events]") || strings.Contains(text, "[Script Info]") ||
		((ext == ".ass" || ext == ".ssa") && strings.Contains(text, "Dialogue:")) {
		cues = parseASS(text)
	} else {
		cues = parseTimedBlocks(text)
	}
	sort.SliceStable(cues, func(i, j int) bool { return cues[i].Start < cues[j].Start })
	return cues
}

// unzipSubtitle returns the subtitle file inside a ZIP archive: the first
// one, unless a later one is more Chinese (简体 over 中文 over 繁體) by name.
func unzipSubtitle(data []byte) ([]byte, string, bool) {
	if !bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return nil, "", false
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, "", false
	}
	var pick *zip.File
	pickRank := 0
	for _, f := range zr.File {
		name := f.Name
		if f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") || !subtitleExts[strings.ToLower(pathExt(name))] {
			continue
		}
		rank := min(subLangRank("", pathBase(name)), 3) // English and others keep archive order
		if pick == nil || rank < pickRank {
			pick, pickRank = f, rank
		}
	}
	if pick == nil || pick.UncompressedSize64 > maxSubtitleBytes {
		return nil, "", false
	}
	rc, err := pick.Open()
	if err != nil {
		return nil, "", false
	}
	defer rc.Close()
	out, err := io.ReadAll(io.LimitReader(rc, maxSubtitleBytes))
	if err != nil {
		return nil, "", false
	}
	return out, pick.Name, true
}

// ActiveSubtitle joins the text of every cue showing at the given time.
func ActiveSubtitle(cues []SubtitleCue, at time.Duration) string {
	return activeSubtitle(cues, at)
}

// SubtitleIndex skips expired cues while retaining earlier cues that overlap.
// The source cues must be sorted by start time as returned by ParseSubtitle.
type SubtitleIndex struct {
	cues []SubtitleCue
	ends []time.Duration
}

func IndexSubtitles(cues []SubtitleCue) SubtitleIndex {
	ends := make([]time.Duration, len(cues))
	var latest time.Duration
	for i, cue := range cues {
		latest = max(latest, cue.End)
		ends[i] = latest
	}
	return SubtitleIndex{cues: cues, ends: ends}
}

func (s SubtitleIndex) Active(at time.Duration) string {
	i := sort.Search(len(s.ends), func(i int) bool { return s.ends[i] > at })
	return activeSubtitle(s.cues[i:], at)
}

func activeSubtitle(cues []SubtitleCue, at time.Duration) string {
	var lines []string
	for _, c := range cues {
		if c.Start > at {
			break
		}
		if at < c.End {
			lines = append(lines, c.Text)
		}
	}
	return strings.Join(lines, "\n")
}

// parseTimedBlocks handles SRT and WebVTT: a "start --> end" line followed by
// text lines up to a blank line.
func parseTimedBlocks(text string) []SubtitleCue {
	var cues []SubtitleCue
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		m := cueTimeRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		start, ok1 := parseClock(m[1])
		end, ok2 := parseClock(m[2])
		var body []string
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
			i++
			body = append(body, lines[i])
		}
		if !ok1 || !ok2 {
			continue
		}
		if t := cleanCueText(strings.Join(body, "\n")); t != "" {
			cues = append(cues, SubtitleCue{Start: start, End: end, Text: t})
		}
	}
	return cues
}

func parseASS(text string) []SubtitleCue {
	format := []string{"layer", "start", "end", "style", "name", "marginl", "marginr", "marginv", "effect", "text"}
	inEvents := false
	var cues []SubtitleCue
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inEvents = strings.EqualFold(line, "[Events]")
			continue
		}
		if !inEvents {
			continue
		}
		if v, ok := strings.CutPrefix(line, "Format:"); ok {
			format = format[:0:0]
			for _, f := range strings.Split(v, ",") {
				format = append(format, strings.ToLower(strings.TrimSpace(f)))
			}
			continue
		}
		v, ok := strings.CutPrefix(line, "Dialogue:")
		if !ok {
			continue
		}
		fields := strings.SplitN(v, ",", len(format))
		if len(fields) < len(format) {
			continue
		}
		var start, end time.Duration
		var okS, okE bool
		var body string
		for i, name := range format {
			switch name {
			case "start":
				start, okS = parseClock(strings.TrimSpace(fields[i]))
			case "end":
				end, okE = parseClock(strings.TrimSpace(fields[i]))
			case "text":
				body = fields[i]
			}
		}
		if !okS || !okE {
			continue
		}
		if t := cleanCueText(body); t != "" {
			cues = append(cues, SubtitleCue{Start: start, End: end, Text: t})
		}
	}
	return cues
}

func cleanCueText(s string) string {
	s = assOverride.ReplaceAllString(s, "")
	s = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ").Replace(s)
	s = html.UnescapeString(subTagRe.ReplaceAllString(s, ""))
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// parseClock parses "hh:mm:ss,mmm", "mm:ss.mmm" and ASS "h:mm:ss.cc".
func parseClock(s string) (time.Duration, bool) {
	s = strings.ReplaceAll(s, ",", ".")
	main, frac, _ := strings.Cut(s, ".")
	parts := strings.Split(main, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var total time.Duration
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, false
		}
		total = total*60 + time.Duration(n)
	}
	total *= time.Second
	if frac != "" {
		if len(frac) > 3 {
			frac = frac[:3]
		}
		n, err := strconv.Atoi(frac)
		if err != nil {
			return 0, false
		}
		for i := len(frac); i < 3; i++ {
			n *= 10
		}
		total += time.Duration(n) * time.Millisecond
	}
	return total, true
}

func pathExt(nameOrURL string) string {
	s := nameOrURL
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "."); i >= 0 && !strings.ContainsAny(s[i:], `/\`) {
		return s[i:]
	}
	return ""
}
