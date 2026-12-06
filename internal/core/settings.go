package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"douyin/internal/hgopenapi"
)

// Settings are the TV's own (GET/PUT /api/v1/settings and /v1/settings).
type Settings struct {
	Theme             string   `json:"theme"` // dark oled
	ProxyURL          string   `json:"proxyUrl"`
	SkipLive          bool     `json:"skipLive"`
	AutoNext          bool     `json:"autoNext"`
	Danmaku           bool     `json:"danmaku"`
	DanmakuDensity    float64  `json:"danmakuDensity"` // 0..1 share of comments shown
	DanmakuSize       float64  `json:"danmakuSize"`    // scale, 1 standard
	DanmakuOpacity    float64  `json:"danmakuOpacity"`
	DanmakuArea       float64  `json:"danmakuArea"` // share of the screen's height from the top
	DanmakuBlock      []string `json:"danmakuBlock"`
	Subtitles         bool     `json:"subtitles"`
	SubtitleBilingual bool     `json:"subtitleBilingual"`
	SubtitleSize      float64  `json:"subtitleSize"`
	OLEDBlack         bool     `json:"oledBlack"` // pure black instead of the blurred ambience beside 9:16
	SkipIntroOutro    bool     `json:"skipIntroOutro"`
	TikTokRegion      string   `json:"tiktokRegion"`
	DefaultMode       Mode     `json:"defaultMode"`

	// Hongguo OpenAPI upstream settings. HongguoAPIKey is write-only on the wire
	// (never returned in GET /settings); HongguoAPIKeyConfigured reports presence.
	HongguoAPIBase          string `json:"hongguoApiBase,omitempty"`
	HongguoAPIKey           string `json:"hongguoApiKey,omitempty"`
	HongguoAPIKeyConfigured bool   `json:"hongguoApiKeyConfigured"`
}

var defaultSettings = Settings{
	Theme: "dark", SkipLive: true, AutoNext: true, Danmaku: true, DanmakuDensity: 1, DanmakuSize: 1,
	DanmakuOpacity: 0.85, DanmakuArea: 0.35, Subtitles: true, SubtitleBilingual: true,
	SubtitleSize: 1, SkipIntroOutro: true, DefaultMode: ModeHongguo, TikTokRegion: "US",
	HongguoAPIBase: hgopenapi.DefaultBaseURL,
}

// settingsStore keeps Settings in a file, written whole on each change.
type settingsStore struct {
	path           string
	defaultHGBase  string
	defaultHGKey   string
	mu             sync.Mutex
	s              Settings
}

func openSettings(path, defaultHGBase, defaultHGKey string) *settingsStore {
	base := strings.TrimSpace(defaultHGBase)
	if base == "" {
		base = hgopenapi.DefaultBaseURL
	}
	st := &settingsStore{
		path:          path,
		defaultHGBase: base,
		defaultHGKey:  strings.TrimSpace(defaultHGKey),
		s:             defaultSettings,
	}
	st.s.HongguoAPIBase = base
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st.s) // a damaged file leaves the defaults
	}
	if st.s.TikTokRegion == "" {
		st.s.TikTokRegion = defaultSettings.TikTokRegion
	}
	if strings.TrimSpace(st.s.HongguoAPIBase) == "" {
		st.s.HongguoAPIBase = base
	}
	return st
}

// EffectiveHongguo returns the resolved upstream base URL and API key.
func (st *settingsStore) EffectiveHongguo() (baseURL, apiKey string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	baseURL = strings.TrimSpace(st.s.HongguoAPIBase)
	if baseURL == "" {
		baseURL = st.defaultHGBase
	}
	apiKey = strings.TrimSpace(st.s.HongguoAPIKey)
	if apiKey == "" {
		apiKey = st.defaultHGKey
	}
	return baseURL, apiKey
}

// SetHongguo updates the Hongguo OpenAPI base URL and/or API key atomically.
func (st *settingsStore) SetHongguo(baseURL, apiKey string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.s
	if b := strings.TrimSpace(baseURL); b != "" {
		next.HongguoAPIBase = b
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		next.HongguoAPIKey = k
	}
	if err := st.write(next); err != nil {
		return err
	}
	st.s = next
	return nil
}

func (st *settingsStore) sanitize(s Settings) Settings {
	s.DanmakuBlock = append([]string(nil), s.DanmakuBlock...)
	if strings.TrimSpace(s.HongguoAPIBase) == "" {
		s.HongguoAPIBase = st.defaultHGBase
	}
	s.HongguoAPIKeyConfigured = strings.TrimSpace(s.HongguoAPIKey) != "" || st.defaultHGKey != ""
	s.HongguoAPIKey = "" // never return secret key over API
	return s
}

func (st *settingsStore) Get() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sanitize(st.s)
}

// Patch applies the fields patch names over the current settings, saves,
// and returns the old and new (sanitized for API response) along with
// whether Hongguo upstream config changed.
func (st *settingsStore) Patch(patch []byte) (old, cur Settings, hgChanged bool, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	oldRaw := st.s
	old = st.sanitize(oldRaw)
	next := st.s

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(patch, &probe); err != nil {
		return old, old, false, errBadRequest("设置格式不对：" + err.Error())
	}
	if err := json.Unmarshal(patch, &next); err != nil {
		return old, old, false, errBadRequest("设置格式不对：" + err.Error())
	}
	// If hongguoApiKey was omitted or blank in patch, keep the stored key.
	if rawKey, present := probe["hongguoApiKey"]; !present {
		next.HongguoAPIKey = oldRaw.HongguoAPIKey
	} else {
		var k string
		if json.Unmarshal(rawKey, &k) == nil && strings.TrimSpace(k) == "" {
			next.HongguoAPIKey = oldRaw.HongguoAPIKey
		}
	}
	if strings.TrimSpace(next.HongguoAPIBase) == "" {
		next.HongguoAPIBase = st.defaultHGBase
	}
	if next.DefaultMode != "" {
		if _, ok := parseMode(string(next.DefaultMode)); !ok {
			return old, old, false, errBadRequest("未知模式：" + string(next.DefaultMode))
		}
	}
	if _, err := hgopenapi.New(next.HongguoAPIBase, "", nil); err != nil {
		return old, old, false, errBadRequest(err.Error())
	}
	if err := st.write(next); err != nil {
		return old, old, false, err
	}
	st.s = next
	hgChanged = oldRaw.HongguoAPIBase != next.HongguoAPIBase || oldRaw.HongguoAPIKey != next.HongguoAPIKey
	return old, st.sanitize(next), hgChanged, nil
}

func (st *settingsStore) write(s Settings) error {
	if st.path == "" {
		return nil
	}
	// Never persist computed flag.
	s.HongguoAPIKeyConfigured = false
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(st.path, b)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}
