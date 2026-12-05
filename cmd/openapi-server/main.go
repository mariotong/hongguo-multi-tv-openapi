package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"douyin/internal/core"
	"douyin/internal/hgopenapi"
)

func main() {
	var (
		listenHost    = flag.String("listen", envOr("MULTI_TV_LISTEN_HOST", "127.0.0.1"), "bind host")
		port          = flag.Int("port", envIntOr("MULTI_TV_PORT", 18871), "listen port")
		externalBase  = flag.String("external-base", strings.TrimSpace(os.Getenv("MULTI_TV_EXTERNAL_BASE_URL")), "public HTTPS base URL (e.g. https://multi-tv.example.com)")
		dataDir       = flag.String("data-dir", envOr("MULTI_TV_DATA_DIR", defaultDir("data")), "state directory")
		cacheDir      = flag.String("cache-dir", envOr("MULTI_TV_CACHE_DIR", defaultDir("cache")), "cache directory")
		hongguoBase   = flag.String("hongguo-base", envOr("HONGGUO_API_BASE", hgopenapi.DefaultBaseURL), "upstream Hongguo OpenAPI base URL")
		hongguoKeyF   = flag.String("hongguo-key-file", strings.TrimSpace(os.Getenv("HONGGUO_API_KEY_FILE")), "file holding upstream Hongguo OpenAPI key")
		keysJSONPath  = flag.String("keys-json", strings.TrimSpace(os.Getenv("MULTI_TV_KEYS_JSON")), "optional path to hongguotv-api keys.json (SHA-256 hashes)")
		apiKeyFile    = flag.String("api-key-file", strings.TrimSpace(os.Getenv("MULTI_TV_API_KEY_FILE")), "file holding static Bearer API key(s), one per line")
		proxyURL      = flag.String("proxy", strings.TrimSpace(os.Getenv("MULTI_TV_PROXY_URL")), "optional proxy URL for overseas modes")
		disableModes  = flag.String("disable-modes", envOr("MULTI_TV_DISABLE_MODES", ""), "comma-separated modes excluded from OpenAPI (handled directly by clients)")
		statelessAuth = flag.Bool("stateless-client-auth", envBoolOr("MULTI_TV_STATELESS_CLIENT_AUTH", false), "do not store/share server logins; authenticate per-request via X-Client-Auth / X-Mode-Auth")
		enableRemote  = flag.Bool("enable-remote-web", false, "also start LAN phone remote web server")
		remotePort    = flag.Int("remote-port", 0, "LAN remote web server port")
	)
	flag.Parse()

	hgKey := loadKeyFromEnvOrFile("HONGGUO_API_KEY", *hongguoKeyF)
	staticKeys := loadMultiKeys("MULTI_TV_API_KEY", *apiKeyFile)

	var keysStore *hashedKeyStore
	if *keysJSONPath != "" {
		keysStore = newHashedKeyStore(*keysJSONPath)
	}
	// If neither keys.json nor MULTI_TV_API_KEY was provided, allow reusing HONGGUO_API_KEY for single-user deployments.
	if keysStore == nil && len(staticKeys) == 0 && hgKey != "" {
		staticKeys = []string{hgKey}
	}
	if keysStore == nil && len(staticKeys) == 0 {
		log.Fatal("no API key configured: set MULTI_TV_KEYS_JSON, MULTI_TV_API_KEY, MULTI_TV_API_KEY_FILE, or HONGGUO_API_KEY_FILE")
	}

	authCheck := buildAuthCheck(keysStore, staticKeys)
	primaryToken := ""
	if len(staticKeys) > 0 {
		primaryToken = staticKeys[0]
	}

	var disabled []core.Mode
	for _, part := range strings.Split(*disableModes, ",") {
		if m := strings.TrimSpace(part); m != "" {
			disabled = append(disabled, core.Mode(m))
		}
	}

	c, err := core.Start(*dataDir, *cacheDir, core.Config{
		DeviceName:       "hongguo-multi-tv-openapi",
		AppVersion:       "1.0.0-openapi",
		SystemProxy:      *proxyURL,
		EnableRemoteWeb:  *enableRemote,
		ListenHost:       *listenHost,
		APIPort:          *port,
		RemotePort:       *remotePort,
		ExternalBaseURL:  *externalBase,
		ExposeMediaOnAPI: true,
		StaticToken:      primaryToken,
		HongguoAPIBase:   *hongguoBase,
		HongguoAPIKey:    hgKey,
		DisabledModes:       disabled,
		StatelessClientAuth: *statelessAuth,
		AuthCheck:           authCheck,
	})
	if err != nil {
		log.Fatalf("failed to start OpenAPI server: %v", err)
	}
	defer c.Stop()

	log.Printf("hongguo-multi-tv OpenAPI listening on http://%s:%d (public=%s, hongguo=%s, keyConfigured=%v, keysJson=%v)",
		*listenHost, *port, c.Info().APIBaseURL, *hongguoBase, hgKey != "", *keysJSONPath != "")

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down hongguo-multi-tv OpenAPI...")
}

type keysJSONEntry struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
}

// hashedKeyStore verifies Bearer tokens against hongguotv-api's keys.json
// (array of {"id","name","hash",...} where hash is lowercase SHA-256 hex).
type hashedKeyStore struct {
	path   string
	mu     sync.RWMutex
	modAt  time.Time
	hashes []string
}

func newHashedKeyStore(path string) *hashedKeyStore {
	s := &hashedKeyStore{path: path}
	s.reloadIfNeeded()
	return s
}

func (s *hashedKeyStore) reloadIfNeeded() {
	info, err := os.Stat(s.path)
	if err != nil {
		return
	}
	s.mu.RLock()
	unchanged := !s.modAt.IsZero() && info.ModTime().Equal(s.modAt)
	s.mu.RUnlock()
	if unchanged {
		return
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var entries []keysJSONEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return
	}
	hashes := make([]string, 0, len(entries))
	for _, e := range entries {
		if h := strings.ToLower(strings.TrimSpace(e.Hash)); len(h) == 64 {
			hashes = append(hashes, h)
		}
	}
	s.mu.Lock()
	s.modAt = info.ModTime()
	s.hashes = hashes
	s.mu.Unlock()
}

func (s *hashedKeyStore) Valid(secret string) bool {
	if secret == "" {
		return false
	}
	s.reloadIfNeeded()
	sum := sha256.Sum256([]byte(secret))
	digest := hex.EncodeToString(sum[:])

	s.mu.RLock()
	hashes := s.hashes
	s.mu.RUnlock()
	for _, h := range hashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(digest)) == 1 {
			return true
		}
	}
	return false
}

func buildAuthCheck(store *hashedKeyStore, staticKeys []string) func(string) bool {
	return func(tok string) bool {
		if tok == "" {
			return false
		}
		if store != nil && store.Valid(tok) {
			return true
		}
		for _, k := range staticKeys {
			if subtle.ConstantTimeCompare([]byte(k), []byte(tok)) == 1 {
				return true
			}
		}
		return false
	}
}

func loadKeyFromEnvOrFile(envName, filePath string) string {
	if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
		return v
	}
	if filePath != "" {
		if b, err := os.ReadFile(filePath); err == nil {
			if k := strings.TrimSpace(string(b)); k != "" {
				return k
			}
		}
	}
	return ""
}

func loadMultiKeys(envName, filePath string) []string {
	var out []string
	if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
		for _, part := range strings.Split(v, ",") {
			if t := strings.TrimSpace(part); t != "" {
				out = append(out, t)
			}
		}
	}
	if filePath != "" {
		if b, err := os.ReadFile(filePath); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
					out = append(out, t)
				}
			}
		}
	}
	return out
}

func defaultDir(sub string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".multi-tv", sub)
	}
	return filepath.Join(home, ".local", "share", "hongguo-multi-tv", sub)
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func envBoolOr(name string, fallback bool) bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envIntOr(name string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func init() {
	// Ensure fmt is referenced cleanly if needed in future CLI output.
	_ = fmt.Sprintf
}
