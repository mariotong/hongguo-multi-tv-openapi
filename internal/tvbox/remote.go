package tvbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	remoteTokenTTL  = 30 * time.Minute
	remotePageSize  = 200
	remoteMaxPages  = 10
	remoteSearchMax = 60
	remoteWalkDepth = 2
	remoteWalkDirs  = 8
	maxSubsPerDir   = 4
)

var (
	videoExts    = map[string]bool{".mp4": true, ".mkv": true, ".mov": true, ".m3u8": true, ".webm": true, ".ts": true, ".avi": true, ".flv": true, ".rmvb": true, ".m4v": true, ".wmv": true}
	subtitleExts = map[string]bool{".srt": true, ".vtt": true, ".ass": true, ".ssa": true}
)

type remoteToken struct {
	token string
	exp   time.Time
}

// remoteItem is a listed entry plus the OpenList download sign.
type remoteItem struct {
	RemoteEntry
	sign string
}

// BrowseRemote lists the folders and video files in dirPath (default: the
// library root), folders first, both in natural name order.
func (c *Client) BrowseRemote(ctx context.Context, lib RemoteLibrary, dirPath string) ([]RemoteEntry, error) {
	lib, err := resolveLibrary(lib)
	if err != nil {
		return nil, err
	}
	dir := lib.RootPath
	if strings.TrimSpace(dirPath) != "" {
		dir = cleanRemotePath(dirPath)
	}
	items, err := c.listRemote(ctx, lib, dir)
	if err != nil {
		return nil, err
	}
	var out []RemoteEntry
	for _, it := range items {
		if it.IsDir || videoExts[fileExt(it.Name)] {
			out = append(out, it.RemoteEntry)
		}
	}
	sortEntries(out)
	return out, nil
}

// SearchRemote finds video files whose names contain keyword. OpenList uses
// its search index and falls back to a bounded folder walk when the index is
// disabled or empty; WebDAV always walks.
func (c *Client) SearchRemote(ctx context.Context, lib RemoteLibrary, keyword string) ([]RemoteEntry, error) {
	lib, err := resolveLibrary(lib)
	if err != nil {
		return nil, err
	}
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}
	if lib.Kind == RemoteOpenList {
		out, err := c.alistSearch(ctx, lib, keyword)
		if err != nil && errors.Is(err, ErrRemoteAuth) {
			return nil, err
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return c.walkSearch(ctx, lib, keyword)
}

// PlayRemote resolves a direct stream URL for filePath, the headers it needs,
// and subtitle files next to it.
func (c *Client) PlayRemote(ctx context.Context, lib RemoteLibrary, filePath string) (*RemotePlayResult, error) {
	lib, err := resolveLibrary(lib)
	if err != nil {
		return nil, err
	}
	filePath = cleanRemotePath(filePath)
	res := &RemotePlayResult{}
	var urlFor func(remoteItem) string
	switch lib.Kind {
	case RemoteWebDAV:
		res.URL = lib.BaseURL + escapePath(filePath)
		res.Headers = davAuth(lib)
		urlFor = func(it remoteItem) string { return lib.BaseURL + escapePath(it.Path) }
	default:
		var obj alistObj
		if err := c.alistCall(ctx, lib, "/api/fs/get", map[string]any{"path": filePath, "password": ""}, &obj); err != nil {
			return nil, err
		}
		if obj.IsDir {
			return nil, fmt.Errorf("tvbox: %s is a folder", filePath)
		}
		res.URL = resolveAgainst(lib.BaseURL, strings.TrimSpace(obj.RawURL))
		if res.URL == "" {
			res.URL = alistDownloadURL(lib, filePath, obj.Sign)
		}
		urlFor = func(it remoteItem) string { return alistDownloadURL(lib, it.Path, it.sign) }
	}
	if siblings, err := c.listRemote(ctx, lib, path.Dir(filePath)); err == nil {
		res.Subs = pickSubtitles(path.Base(filePath), siblings, urlFor)
	}
	res.NeedExternalHint = firstNonEmpty(
		SuggestExternalPlayerHint(res.URL, "", runtime.GOOS),
		SuggestExternalPlayerHint(filePath, "", runtime.GOOS),
	)
	return res, nil
}

func (c *Client) listRemote(ctx context.Context, lib RemoteLibrary, dir string) ([]remoteItem, error) {
	if lib.Kind == RemoteWebDAV {
		return c.davList(ctx, lib, dir)
	}
	return c.alistList(ctx, lib, dir)
}

// walkSearch lists the root and then at most remoteWalkDirs subfolders, two
// levels deep, matching video file names case-insensitively.
func (c *Client) walkSearch(ctx context.Context, lib RemoteLibrary, keyword string) ([]RemoteEntry, error) {
	type dirAt struct {
		path  string
		depth int
	}
	kw := strings.ToLower(keyword)
	queue := []dirAt{{lib.RootPath, 0}}
	queued := 0
	var out []RemoteEntry
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		items, err := c.listRemote(ctx, lib, cur.path)
		if err != nil {
			if cur.depth == 0 {
				return nil, err
			}
			continue
		}
		for _, it := range items {
			switch {
			case it.IsDir:
				if cur.depth < remoteWalkDepth && queued < remoteWalkDirs {
					queued++
					queue = append(queue, dirAt{it.Path, cur.depth + 1})
				}
			case videoExts[fileExt(it.Name)] && strings.Contains(strings.ToLower(it.Name), kw):
				out = append(out, it.RemoteEntry)
			}
		}
	}
	sortEntries(out)
	return out, nil
}

// ---------------------------------------------------------------- OpenList

type alistObj struct {
	Name     string `json:"name"`
	Parent   string `json:"parent"`
	Size     int64  `json:"size"`
	IsDir    bool   `json:"is_dir"`
	Modified string `json:"modified"`
	Sign     string `json:"sign"`
	Thumb    string `json:"thumb"`
	RawURL   string `json:"raw_url"`
}

func (c *Client) alistList(ctx context.Context, lib RemoteLibrary, dir string) ([]remoteItem, error) {
	var out []remoteItem
	for page := 1; page <= remoteMaxPages; page++ {
		var data struct {
			Content []alistObj `json:"content"`
			Total   int        `json:"total"`
		}
		body := map[string]any{"path": dir, "password": "", "page": page, "per_page": remotePageSize, "refresh": false}
		if err := c.alistCall(ctx, lib, "/api/fs/list", body, &data); err != nil {
			return nil, err
		}
		for _, o := range data.Content {
			out = append(out, alistItem(lib, dir, o))
		}
		if len(data.Content) < remotePageSize || len(out) >= data.Total {
			break
		}
	}
	return out, nil
}

func (c *Client) alistSearch(ctx context.Context, lib RemoteLibrary, keyword string) ([]RemoteEntry, error) {
	var data struct {
		Content []alistObj `json:"content"`
	}
	body := map[string]any{"parent": lib.RootPath, "keywords": keyword, "scope": 2, "page": 1, "per_page": remoteSearchMax, "password": ""}
	if err := c.alistCall(ctx, lib, "/api/fs/search", body, &data); err != nil {
		return nil, err
	}
	var out []RemoteEntry
	for _, o := range data.Content {
		if !o.IsDir && videoExts[fileExt(o.Name)] {
			out = append(out, alistItem(lib, cleanRemotePath(o.Parent), o).RemoteEntry)
		}
	}
	return out, nil
}

func alistItem(lib RemoteLibrary, dir string, o alistObj) remoteItem {
	mod, _ := time.Parse(time.RFC3339Nano, o.Modified)
	return remoteItem{
		RemoteEntry: RemoteEntry{
			LibraryID: lib.ID, LibraryName: lib.Name,
			Path: path.Join(dir, o.Name), Name: o.Name, IsDir: o.IsDir,
			Size: o.Size, Modified: mod, CoverURL: o.Thumb,
		},
		sign: o.Sign,
	}
}

func alistDownloadURL(lib RemoteLibrary, p, sign string) string {
	u := lib.BaseURL + "/d" + escapePath(p)
	if sign != "" {
		u += "?sign=" + url.QueryEscape(sign)
	}
	return u
}

// alistCall posts body to an OpenList API endpoint and decodes its data
// field into out. A login token rejected with 401/403 is dropped and the call
// retried once with a fresh login.
func (c *Client) alistCall(ctx context.Context, lib RemoteLibrary, endpoint string, body, out any) error {
	for attempt := 0; ; attempt++ {
		token, fromLogin, err := c.alistToken(ctx, lib)
		if err != nil {
			return err
		}
		err = c.alistPost(ctx, lib, endpoint, token, body, out)
		if attempt > 0 || !fromLogin || !errors.Is(err, ErrRemoteAuth) {
			return err
		}
		c.mu.Lock()
		delete(c.remoteTokens, tokenKey(lib))
		c.mu.Unlock()
	}
}

// alistToken returns the static token, a cached or fresh login token (with
// fromLogin set), or "" for guest access.
func (c *Client) alistToken(ctx context.Context, lib RemoteLibrary) (token string, fromLogin bool, err error) {
	if lib.Token != "" {
		return lib.Token, false, nil
	}
	if lib.Username == "" {
		return "", false, nil
	}
	key := tokenKey(lib)
	c.mu.RLock()
	cached := c.remoteTokens[key]
	c.mu.RUnlock()
	if cached.token != "" && time.Now().Before(cached.exp) {
		return cached.token, true, nil
	}
	var data struct {
		Token string `json:"token"`
	}
	if err := c.alistPost(ctx, lib, "/api/auth/login", "", map[string]string{"username": lib.Username, "password": lib.Password}, &data); err != nil {
		return "", false, fmt.Errorf("tvbox: OpenList login: %w", err)
	}
	if data.Token == "" {
		return "", false, errors.New("tvbox: OpenList login returned no token")
	}
	c.mu.Lock()
	if c.remoteTokens == nil {
		c.remoteTokens = map[string]remoteToken{}
	}
	c.remoteTokens[key] = remoteToken{token: data.Token, exp: time.Now().Add(remoteTokenTTL)}
	c.mu.Unlock()
	return data.Token, true, nil
}

func tokenKey(lib RemoteLibrary) string {
	return lib.ID + "\x00" + lib.BaseURL + "\x00" + lib.Username
}

func (c *Client) alistPost(ctx context.Context, lib RemoteLibrary, endpoint, token string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var headers map[string]string
	if token != "" {
		headers = map[string]string{"Authorization": token}
	}
	data, _, err := c.sendNoDowngrade(ctx, http.MethodPost, lib.BaseURL+endpoint, payload, "application/json", headers, DefaultUserAgent, maxAPIBytes)
	var status *statusError
	if errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden) {
		return fmt.Errorf("%w (HTTP %d)", ErrRemoteAuth, status.Code)
	}
	if err != nil {
		return err
	}
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("tvbox: OpenList %s returned invalid JSON: %w", endpoint, err)
	}
	switch env.Code {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", ErrRemoteAuth, env.Message)
	default:
		return fmt.Errorf("tvbox: OpenList %s: %d %s", endpoint, env.Code, env.Message)
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

// ---------------------------------------------------------------- WebDAV

const propfindBody = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/><d:getlastmodified/></d:prop></d:propfind>`

// davMultistatus matches elements by local name, so D:, d:, and default
// namespace prefixes all decode.
type davMultistatus struct {
	Responses []struct {
		Href     string `xml:"href"`
		Propstat []struct {
			Prop struct {
				ResourceType struct {
					Collection *struct{} `xml:"collection"`
				} `xml:"resourcetype"`
				Length   string `xml:"getcontentlength"`
				Modified string `xml:"getlastmodified"`
			} `xml:"prop"`
		} `xml:"propstat"`
	} `xml:"response"`
}

func (c *Client) davList(ctx context.Context, lib RemoteLibrary, dir string) ([]remoteItem, error) {
	target := lib.BaseURL + escapePath(dir)
	if !strings.HasSuffix(target, "/") {
		target += "/"
	}
	headers := mergeHeaders(davAuth(lib), map[string]string{"Depth": "1"})
	data, _, err := c.sendNoDowngrade(ctx, "PROPFIND", target, []byte(propfindBody), "application/xml; charset=utf-8", headers, DefaultUserAgent, maxAPIBytes)
	if err != nil {
		return nil, err
	}
	var ms davMultistatus
	if err := xml.Unmarshal(data, &ms); err != nil {
		return nil, fmt.Errorf("tvbox: WebDAV listing of %s is not valid XML: %w", dir, err)
	}
	basePath := ""
	if u, err := url.Parse(lib.BaseURL); err == nil {
		basePath = strings.TrimRight(u.Path, "/")
	}
	var out []remoteItem
	for _, r := range ms.Responses {
		href := strings.TrimSpace(r.Href)
		p := davHrefPath(href)
		if basePath != "" && (p == basePath || strings.HasPrefix(p, basePath+"/")) {
			p = p[len(basePath):]
		}
		p = cleanRemotePath(p)
		if p == dir || href == "" {
			continue
		}
		e := RemoteEntry{LibraryID: lib.ID, LibraryName: lib.Name, Path: p, Name: path.Base(p), IsDir: strings.HasSuffix(href, "/")}
		for _, ps := range r.Propstat {
			if ps.Prop.ResourceType.Collection != nil {
				e.IsDir = true
			}
			if n, err := strconv.ParseInt(strings.TrimSpace(ps.Prop.Length), 10, 64); err == nil {
				e.Size = n
			}
			if t, err := http.ParseTime(strings.TrimSpace(ps.Prop.Modified)); err == nil {
				e.Modified = t
			}
		}
		out = append(out, remoteItem{RemoteEntry: e})
	}
	return out, nil
}

func davHrefPath(href string) string {
	if u, err := url.Parse(href); err == nil {
		return u.Path
	}
	if p, err := url.PathUnescape(href); err == nil {
		return p
	}
	return href
}

func davAuth(lib RemoteLibrary) map[string]string {
	if lib.Username == "" && lib.Password == "" {
		return nil
	}
	cred := base64.StdEncoding.EncodeToString([]byte(lib.Username + ":" + lib.Password))
	return map[string]string{"Authorization": "Basic " + cred}
}

// ---------------------------------------------------------------- Helpers

// resolveLibrary normalizes lib's base URL, root path, and kind.
func resolveLibrary(lib RemoteLibrary) (RemoteLibrary, error) {
	base, err := normalizeBaseURL(lib.BaseURL)
	if err != nil {
		return lib, err
	}
	lib.BaseURL = base
	lib.RootPath = cleanRemotePath(lib.RootPath)
	switch lib.Kind {
	case "":
		lib.Kind = RemoteOpenList
	case RemoteOpenList, RemoteWebDAV:
	default:
		return lib, fmt.Errorf("tvbox: unsupported remote library kind %q", lib.Kind)
	}
	return lib, nil
}

// normalizeBaseURL adds a missing http:// scheme and drops the trailing slash,
// query, and fragment.
func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("tvbox: remote library needs a server address")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("tvbox: bad server address %q", raw)
	}
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}

func cleanRemotePath(p string) string {
	return path.Clean("/" + strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}

// escapePath percent-encodes each segment of a slash path.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func resolveAgainst(base, ref string) string {
	if ref == "" || isHTTP(ref) {
		return ref
	}
	b, err1 := url.Parse(base + "/")
	r, err2 := url.Parse(ref)
	if err1 != nil || err2 != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func fileExt(name string) string { return strings.ToLower(path.Ext(name)) }

// pickSubtitles returns the subtitle files whose names start with the video's
// stem, or every subtitle in the folder when none match and there are at most
// four.
func pickSubtitles(videoName string, siblings []remoteItem, urlFor func(remoteItem) string) []SubtitleTrack {
	stem := strings.ToLower(strings.TrimSuffix(videoName, path.Ext(videoName)))
	var matched, all []SubtitleTrack
	for _, it := range siblings {
		ext := fileExt(it.Name)
		if it.IsDir || !subtitleExts[ext] {
			continue
		}
		subStem := strings.ToLower(strings.TrimSuffix(it.Name, path.Ext(it.Name)))
		track := SubtitleTrack{URL: urlFor(it), Name: it.Name, Format: ext[1:]}
		if rest, ok := strings.CutPrefix(subStem, stem); ok {
			track.Lang = strings.Trim(rest, "._- ")
			matched = append(matched, track)
		}
		all = append(all, track)
	}
	if len(matched) > 0 {
		return matched
	}
	if len(all) <= maxSubsPerDir {
		return all
	}
	return nil
}

// sortEntries puts folders first, each group in natural name order.
func sortEntries(es []RemoteEntry) {
	slices.SortStableFunc(es, func(a, b RemoteEntry) int {
		if a.IsDir != b.IsDir {
			if a.IsDir {
				return -1
			}
			return 1
		}
		switch {
		case naturalLess(a.Name, b.Name):
			return -1
		case naturalLess(b.Name, a.Name):
			return 1
		}
		return 0
	})
}

// naturalLess compares case-insensitively with digit runs compared as
// numbers, so "第2集" sorts before "第10集".
func naturalLess(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	for a != "" && b != "" {
		da, db := leadingDigits(a), leadingDigits(b)
		if da != "" && db != "" {
			na, nb := strings.TrimLeft(da, "0"), strings.TrimLeft(db, "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)
		if ra != rb {
			return ra < rb
		}
		a, b = a[sa:], b[sb:]
	}
	return len(a) < len(b)
}

func leadingDigits(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}
