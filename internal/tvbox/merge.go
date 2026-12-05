package tvbox

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	// bracketRe matches one innermost [..] 【..】 (..) （..） {..} group.
	bracketRe = regexp.MustCompile(`[\[【(（{]([^\[\]【】()（）{}]*)[\]】)）}]`)
	// seasonRe keeps bracketed season / part / derivative markers so seasons
	// and commentary/trailer clips don't merge with the main title.
	seasonRe = regexp.MustCompile(`(?i)季|部|season|part|s\d|解说|预告|花絮|片段|番外|彩蛋|trailer`)
	// qualityRe matches ASCII quality tags as whole words; Chinese characters
	// count as word boundaries.
	qualityRe   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(4k|2160p|1080p|720p|tc|ts|hd|bd)([^a-z0-9]|$)`)
	cnNoiseRepl = strings.NewReplacer(
		"未删减版", "", "国语版", "", "粤语版", "", "未删减", "", "国语", "", "粤语", "",
		"中字", "", "双语", "", "蓝光", "", "超清", "", "高清", "",
	)
)

// NormalizeTitle reduces a title to a cross-site match key: lowercase, with
// bracketed tags, quality and language noise, punctuation, and spaces removed.
// A title that normalizes to nothing falls back to its trimmed lowercase form.
func NormalizeTitle(title string) string {
	s := strings.ToLower(title)
	for prev := ""; prev != s; {
		prev = s
		s = bracketRe.ReplaceAllStringFunc(s, func(m string) string {
			if inner := bracketRe.FindStringSubmatch(m)[1]; seasonRe.MatchString(inner) {
				return " " + inner + " "
			}
			return " "
		})
	}
	for prev := ""; prev != s; {
		prev = s
		s = qualityRe.ReplaceAllString(s, "$1$3")
	}
	s = cnNoiseRepl.Replace(s)
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
	if s == "" {
		return strings.ToLower(strings.TrimSpace(title))
	}
	return s
}

// MergeSearchHits groups items from every site by NormalizeTitle, drops
// repeats of the same (site, id), fills metadata from the first hit that has
// it, and ranks groups by how their title matches query (titleRank), more
// hits first within a rank, ties keeping first-appearance order.
func MergeSearchHits(query string, hits []SearchHit) []MergedVod {
	var groups []*MergedVod
	byKey := map[string]*MergedVod{}
	seen := map[string]bool{}
	for _, h := range hits {
		for _, v := range h.Items {
			key := NormalizeTitle(v.Title)
			if key == "" {
				continue
			}
			v.SiteKey = firstNonEmpty(v.SiteKey, h.SiteKey)
			v.SiteName = firstNonEmpty(v.SiteName, h.SiteName)
			id := key + "\x00" + itemKey(v.SiteKey, v.ID)
			if seen[id] {
				continue
			}
			seen[id] = true
			g := byKey[key]
			if g == nil {
				g = &MergedVod{Key: key, Title: strings.TrimSpace(v.Title)}
				byKey[key] = g
				groups = append(groups, g)
			}
			g.Hits = append(g.Hits, v)
			g.CoverURL = firstNonEmpty(g.CoverURL, v.CoverURL)
			g.Year = firstNonEmpty(g.Year, v.Year)
			g.Area = firstNonEmpty(g.Area, v.Area)
			g.Remarks = firstNonEmpty(g.Remarks, v.Remarks)
			if s := strings.TrimSpace(v.Score); g.Score == "" && s != "" && strings.Trim(s, "0.") != "" {
				g.Score = s
			}
		}
	}
	q := NormalizeTitle(query)
	sort.SliceStable(groups, func(i, j int) bool {
		if ri, rj := titleRank(groups[i].Key, q), titleRank(groups[j].Key, q); ri != rj {
			return ri < rj
		}
		return len(groups[i].Hits) > len(groups[j].Hits)
	})
	out := make([]MergedVod, len(groups))
	for i, g := range groups {
		out[i] = *g
	}
	return out
}

// titleRank orders a normalized title against the normalized query: the same
// title, then one starting with it, then one containing it, then the rest
// (sites also match on actors and aliases). An empty query ranks all alike.
func titleRank(key, q string) int {
	switch {
	case q == "" || key == q:
		return 0
	case strings.HasPrefix(key, q):
		return 1
	case strings.Contains(key, q):
		return 2
	}
	return 3
}
