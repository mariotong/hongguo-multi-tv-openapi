// Package companion is the LAN link between the desktop MyDouyin (the
// companion server, "客厅伴侣服务") and the Android TV core (its client):
// discovery, pairing by a 6-digit code, config and session export, watch
// history sync, offloaded YouTube signing and Douyin/TikTok page scripts,
// the desktop's TVBox T3 engine, and handoff of what plays to the TV.
//
// Pairing agrees a key by X25519, so no later request carries a secret: each
// is signed with an HMAC of the key, and every JSON body both ways is sealed
// with AES-GCM under it. The 6-digit code gates the pairing itself and is
// spent by it.
package companion

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"douyin/internal/hub"
)

const (
	// ServiceType is the mDNS service the desktop registers.
	ServiceType = "_mydouyin-companion._tcp"
	// DiscoveryPort is the UDP port the desktop answers broadcast probes on,
	// for networks that drop multicast.
	DiscoveryPort = 43219
	probeMessage  = "MYDOUYIN-COMPANION?"
	// Version is the protocol's.
	Version = "1"
	// signSkew is how far a request's time may be from the server's.
	signSkew = 5 * time.Minute
)

// Capabilities a desktop offers.
const (
	CapExport   = "export"
	CapHistory  = "history"
	CapYTSign   = "yt-sign"
	CapWebEval  = "web-eval"
	CapTVEngine = "tvbox-engine"
	CapHandoff  = "handoff"
)

// Peer is a desktop found on the LAN.
type Peer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"ver"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
}

// PairRequest is POST /companion/v1/pair: the code the desktop shows and
// the TV's half of the key agreement.
type PairRequest struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Code       string `json:"code"`
	Pub        []byte `json:"pub"`
}

// PairResponse is the desktop's half.
type PairResponse struct {
	PeerID       string   `json:"peerId"`
	PeerName     string   `json:"peerName"`
	Version      string   `json:"version"`
	Pub          []byte   `json:"pub"`
	Capabilities []string `json:"capabilities"`
}

// PingInfo is GET /companion/v1/ping.
type PingInfo struct {
	PeerID       string   `json:"peerId"`
	PeerName     string   `json:"peerName"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// Export parts.
const (
	PartConfig   = "config"   // settings and TVBox sources, disks, lives, TMDB key
	PartSessions = "sessions" // the seven sites' sign-ins
)

// Export is GET /companion/v1/export: files under the desktop's
// os.UserConfigDir(), by slash path relative to it ("Douyin/settings.json"),
// which the TV writes under its own.
type Export struct {
	Files []File `json:"files"`
}

type File struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
}

// HistorySync is POST /companion/v1/history/sync both ways: the TV's items
// in, the merged timeline out.
type HistorySync struct {
	Items []hub.Item `json:"items"`
}

// YTPrepareRequest asks the desktop's YouTube signer: with ServerABRURL the n
// parameter solved and a poToken minted for VideoID; with VideoID alone a
// poToken; with OrigN and PlayerJSURL alone n solved.
type YTPrepareRequest struct {
	VideoID      string `json:"videoId"`
	ServerABRURL string `json:"serverAbrUrl"`
	PlayerJSURL  string `json:"playerJsUrl"`
	OrigN        string `json:"origN"`
}

type YTPrepareResult struct {
	SolvedURL string `json:"solvedUrl"`
	SolvedN   string `json:"solvedN"`
	PoToken   []byte `json:"poToken"`
}

// Web ops: eval runs JS (the body of an async function) in the page, load
// goes to URL, cookies reads the page's cookies.
const (
	OpEval    = "eval"
	OpLoad    = "load"
	OpCookies = "cookies"
)

// WebEvalRequest runs on the desktop's Douyin or TikTok page.
type WebEvalRequest struct {
	Platform string `json:"platform"` // douyin tiktok
	Op       string `json:"op"`
	URL      string `json:"url"`
	JS       string `json:"js"`
}

type WebCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
	Path   string `json:"path"`
}

type WebEvalResult struct {
	Value   json.RawMessage `json:"value"`
	Cookies []WebCookie     `json:"cookies"`
}

// Event is one frame the desktop pushes to a TV.
type Event struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// EvHandoff hands what plays on the desktop to the TV; its payload is
// Handoff.
const EvHandoff = "companion.handoff"

// Handoff is what the desktop sends to continue playback on the TV.
type Handoff struct {
	Item        hub.Item `json:"item"`
	PositionSec int      `json:"positionSec"`
	Episode     int      `json:"episode"` // 0-based playback index (Item.Episode is the 1-based history number).
}

// keyPair is an X25519 key for one pairing.
func newKeyPair() (*ecdh.PrivateKey, error) { return ecdh.X25519().GenerateKey(rand.Reader) }

// deriveKey is the pairing's key from the agreement and both public halves.
func deriveKey(priv *ecdh.PrivateKey, peerPub, tvPub, desktopPub []byte) ([]byte, error) {
	pub, err := ecdh.X25519().NewPublicKey(peerPub)
	if err != nil {
		return nil, err
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte("mydouyin-companion-v1"))
	h.Write(shared)
	h.Write(tvPub)
	h.Write(desktopPub)
	return h.Sum(nil), nil
}

// subKey derives a key for one use from the pairing key.
func subKey(key []byte, use string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(use))
	return m.Sum(nil)
}

// sealed is a body sealed under a pairing key.
type sealed struct {
	Nonce []byte `json:"n"`
	Data  []byte `json:"c"`
}

func seal(key []byte, dir string, v any) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return json.Marshal(sealed{Nonce: nonce, Data: gcm.Seal(nil, nonce, plain, []byte(dir))})
}

func open(key []byte, dir string, body []byte, v any) error {
	var s sealed
	if err := json.Unmarshal(body, &s); err != nil {
		return fmt.Errorf("companion: sealed body: %w", err)
	}
	gcm, err := newGCM(key)
	if err != nil {
		return err
	}
	if len(s.Nonce) != gcm.NonceSize() {
		return errors.New("companion: bad nonce")
	}
	plain, err := gcm.Open(nil, s.Nonce, s.Data, []byte(dir))
	if err != nil {
		return errors.New("companion: body does not open under this pairing")
	}
	return json.Unmarshal(plain, v)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(subKey(key, "seal"))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Directions a body is sealed for, so one cannot be replayed as the other.
const (
	dirRequest  = "req"
	dirResponse = "resp"
)

// authHeader signs a request: "Bearer v1.<device>.<unix>.<nonce>.<mac>",
// the MAC over method, path with query, time, nonce and the body's hash.
func authHeader(key []byte, deviceID, method, pathQuery string, body []byte, now time.Time) string {
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	ts := strconv.FormatInt(now.Unix(), 10)
	n := hex.EncodeToString(nonce)
	return "Bearer v1." + deviceID + "." + ts + "." + n + "." + requestMAC(key, method, pathQuery, ts, n, body)
}

func requestMAC(key []byte, method, pathQuery, ts, nonce string, body []byte) string {
	bh := sha256.Sum256(body)
	m := hmac.New(sha256.New, subKey(key, "sign"))
	fmt.Fprintf(m, "%s\n%s\n%s\n%s\n%x", method, pathQuery, ts, nonce, bh)
	return hex.EncodeToString(m.Sum(nil))
}

// signedAuth is a parsed Authorization header.
type signedAuth struct {
	deviceID, ts, nonce, mac string
	at                       time.Time
}

func parseAuth(h string) (signedAuth, bool) {
	rest, ok := strings.CutPrefix(h, "Bearer v1.")
	if !ok {
		return signedAuth{}, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 4 {
		return signedAuth{}, false
	}
	sec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return signedAuth{}, false
	}
	return signedAuth{deviceID: parts[0], ts: parts[1], nonce: parts[2], mac: parts[3], at: time.Unix(sec, 0)}, true
}

// engineKey is the secret path segment of a device's route to the desktop's
// TVBox engine, which the tvbox package calls with plain HTTP.
func engineKey(key []byte) string { return hex.EncodeToString(subKey(key, "engine")[:16]) }
