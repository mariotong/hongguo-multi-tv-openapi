package tvbox

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const maxLiveBytes = 16 << 20

func allowLiveChannelURL(raw string, allowLocal bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" || isUNCPath(s) {
		return false
	}
	if allowLocal {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || len(u.Scheme) <= 1 || strings.EqualFold(u.Scheme, "file") {
		return false
	}
	return true
}

// LoadLive returns the grouped channels of a live source: its inline
// channels, or the M3U / TVBox TXT playlist at src.URL (http(s) or local).
func (c *Client) LoadLive(ctx context.Context, src LiveSource) ([]LiveGroup, error) {
	channels := src.Channels
	if len(channels) == 0 {
		u := strings.TrimSpace(src.URL)
		if u == "" {
			return nil, fmt.Errorf("tvbox: live source %q has no url", src.Name)
		}
		allowLocal := !src.Remote && !isHTTP(u)
		data, _, err := c.fetchSource(ctx, u, src.Headers, maxLiveBytes, allowLocal)
		if err != nil {
			return nil, err
		}
		channels = parsePlaylist(decodeConfigText(string(data)), src.Headers, allowLocal)
	} else if src.Remote {
		filtered := make([]LiveChannel, 0, len(channels))
		for _, ch := range channels {
			var urls []string
			for _, u := range ch.URLs {
				if allowLiveChannelURL(u, false) {
					urls = append(urls, u)
				}
			}
			if len(urls) > 0 {
				ch.URLs = urls
				filtered = append(filtered, ch)
			}
		}
		channels = filtered
	}
	groups := groupChannels(channels)
	if len(groups) == 0 {
		return nil, fmt.Errorf("tvbox: live source %q has no channels", src.Name)
	}
	return groups, nil
}

var m3uAttrRe = regexp.MustCompile(`([\w-]+)="([^"]*)"`)

// parsePlaylist parses #EXTM3U or TVBox TXT ("分组,#genre#" / "名称,地址1#地址2")
// playlists; defaults are copied into each channel's headers.
func parsePlaylist(text string, defaults map[string]string, allowLocal bool) []LiveChannel {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	if isM3U(text) {
		return parseM3U(text, defaults, allowLocal)
	}
	return parseLiveTXT(text, defaults, allowLocal)
}

// isM3U reports an M3U playlist by its header anywhere on the first line
// (published lists ship stray bytes such as "&#EXTM3U") or by an #EXTINF
// line, which a TVBox TXT playlist never has.
func isM3U(text string) bool {
	text = strings.TrimSpace(text)
	first, _, _ := strings.Cut(text, "\n")
	return strings.Contains(first, "#EXTM3U") || strings.HasPrefix(text, "#EXTINF") || strings.Contains(text, "\n#EXTINF")
}

func parseM3U(text string, defaults map[string]string, allowLocal bool) []LiveChannel {
	var out []LiveChannel
	var cur *LiveChannel
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#EXTM3U"):
		case strings.HasPrefix(line, "#EXTINF"):
			ch := LiveChannel{Headers: mergeHeaders(defaults, nil)}
			attrs := map[string]string{}
			for _, m := range m3uAttrRe.FindAllStringSubmatch(line, -1) {
				attrs[strings.ToLower(m[1])] = strings.TrimSpace(m[2])
			}
			// The display name follows the first comma after the attributes.
			rest := line
			if i := strings.LastIndex(rest, `"`); i >= 0 {
				rest = rest[i+1:]
			}
			if i := strings.Index(rest, ","); i >= 0 {
				ch.Name = strings.TrimSpace(rest[i+1:])
			}
			ch.Name = firstNonEmpty(ch.Name, attrs["tvg-name"])
			ch.Group = attrs["group-title"]
			ch.Logo = attrs["tvg-logo"]
			cur = &ch
		case strings.HasPrefix(line, "#EXTGRP:"):
			if cur != nil && cur.Group == "" {
				cur.Group = strings.TrimSpace(line[len("#EXTGRP:"):])
			}
		case strings.HasPrefix(line, "#EXTVLCOPT:"):
			if cur == nil {
				continue
			}
			opt := line[len("#EXTVLCOPT:"):]
			k, v, ok := strings.Cut(opt, "=")
			if !ok {
				continue
			}
			key := map[string]string{"http-user-agent": "User-Agent", "http-referrer": "Referer", "http-referer": "Referer", "http-origin": "Origin"}[strings.ToLower(strings.TrimSpace(k))]
			if key != "" {
				cur.Headers = mergeHeaders(cur.Headers, map[string]string{key: strings.TrimSpace(v)})
			}
		case strings.HasPrefix(line, "#"):
		default:
			if cur == nil {
				continue
			}
			if allowLiveChannelURL(line, allowLocal) {
				cur.URLs = []string{safeMediaURL(line)}
				if cur.Name == "" {
					cur.Name = line
				}
				out = append(out, *cur)
			}
			cur = nil
		}
	}
	return out
}

func parseLiveTXT(text string, defaults map[string]string, allowLocal bool) []LiveChannel {
	var out []LiveChannel
	group := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		name, rest, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		name, rest = strings.TrimSpace(name), strings.TrimSpace(rest)
		if rest == "#genre#" {
			group = name
			continue
		}
		var urls []string
		for _, u := range strings.Split(rest, "#") {
			if i := strings.Index(u, "$"); i >= 0 {
				u = u[:i] // "url$线路名"
			}
			if u = strings.TrimSpace(u); u != "" && allowLiveChannelURL(u, allowLocal) {
				urls = append(urls, safeMediaURL(u))
			}
		}
		if name == "" || len(urls) == 0 {
			continue
		}
		out = append(out, LiveChannel{Name: name, Group: group, URLs: urls, Headers: mergeHeaders(defaults, nil)})
	}
	return out
}

// groupChannels groups channels in first-seen order and merges channels with
// the same name in a group into one entry with deduplicated URLs.
func groupChannels(channels []LiveChannel) []LiveGroup {
	var groups []LiveGroup
	groupIdx := map[string]int{}
	chanIdx := map[string]int{}
	for _, ch := range channels {
		g := firstNonEmpty(ch.Group, "未分组")
		gi, ok := groupIdx[g]
		if !ok {
			gi = len(groups)
			groupIdx[g] = gi
			groups = append(groups, LiveGroup{Name: g})
		}
		key := g + "\x00" + ch.Name
		ci, ok := chanIdx[key]
		if !ok {
			ch.Group = g
			ch.URLs = appendUnique(nil, ch.URLs...)
			chanIdx[key] = len(groups[gi].Channels)
			groups[gi].Channels = append(groups[gi].Channels, ch)
			continue
		}
		existing := &groups[gi].Channels[ci]
		existing.URLs = appendUnique(existing.URLs, ch.URLs...)
		if existing.Logo == "" {
			existing.Logo = ch.Logo
		}
		if len(existing.Headers) == 0 {
			existing.Headers = ch.Headers
		}
	}
	return groups
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		if v != "" && !containsString(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}
