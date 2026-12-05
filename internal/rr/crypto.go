package rr

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	signSecret     = "ES513W0B1CsdUrR13Qk5EgDAKPeeKZY"
	responseAESKey = "3b744389882a4067"
	playURLIV      = "b1da7878016e4e2b"
	clientType     = "web_pc"
	clientVersion  = "1.0.0"

	imgResizeQuery = "imageMogr2/thumbnail/400x/strip/quality/70/format/webp"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// SignRequest computes the x-ca-sign header value for a Renren Video API request.
// sortedQuery must match the exact encoded query string sent in the HTTP URL.
func SignRequest(method, aliID, timestamp, path, sortedQuery string) string {
	signPath := path
	if sortedQuery != "" {
		signPath += "?" + sortedQuery
	}
	msg := fmt.Sprintf("%s\naliId:%s\nct:%s\ncv:%s\nt:%s\n%s",
		strings.ToUpper(method), aliID, clientType, clientVersion, timestamp, signPath)
	mac := hmac.New(sha256.New, []byte(signSecret))
	mac.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// encodeSortedQuery encodes query values with keys sorted lexicographically,
// matching JS URLSearchParams.sort().toString() so signing and transport URL
// are always byte-identical.
func encodeSortedQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	return q.Encode()
}

// DecryptResponse returns the JSON payload from a Renren API body.
// Plain JSON bodies starting with '{' or '[' pass through untouched; otherwise
// the body is Base64-decoded and AES-128-ECB decrypted with PKCS7 unpadding.
func DecryptResponse(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return trimmed, nil
	}
	// Work on raw's bytes and decrypt in place: responses run to hundreds of
	// KB, and string round trips would copy each one twice more.
	cleaned := bytes.Trim(trimmed, `"`)
	if bytes.IndexByte(cleaned, ' ') >= 0 || bytes.IndexByte(cleaned, '\t') >= 0 {
		cleaned = bytes.Map(func(r rune) rune {
			if r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, cleaned)
	}
	ct := make([]byte, base64.RawStdEncoding.DecodedLen(len(cleaned)))
	n, err := base64.StdEncoding.Decode(ct, cleaned) // skips \r and \n itself
	if err != nil {
		n, err = base64.RawStdEncoding.Decode(ct, cleaned)
	}
	if err != nil {
		return nil, fmt.Errorf("rr: decode encrypted response: %w", err)
	}
	ct = ct[:n]
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("rr: invalid encrypted response length %d", len(ct))
	}
	block, err := aes.NewCipher([]byte(responseAESKey))
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(ct); i += aes.BlockSize {
		block.Decrypt(ct[i:i+aes.BlockSize], ct[i:i+aes.BlockSize])
	}
	return pkcs7Unpad(ct)
}

// DecryptPlayURL decrypts an encrypted Renren media URL (m3u8.url,
// fiveMinutePlayUrl, or tria4kPlayInfo.url) using AES-128-CBC with key
// newSign[4:20] and the fixed IV. Plain HTTP(S) URLs are returned unchanged.
func DecryptPlayURL(raw, newSign string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		return s, nil
	}
	if len(newSign) < 20 {
		return "", errors.New("rr: invalid newSign length for play url decryption")
	}
	cleaned := strings.NewReplacer("\r", "", "\n", "", " ", "", "\t", "").Replace(s)
	ct, err := decodeBase64(cleaned)
	if err != nil {
		return "", fmt.Errorf("rr: decode encrypted play url: %w", err)
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return "", fmt.Errorf("rr: invalid encrypted play url length %d", len(ct))
	}
	block, err := aes.NewCipher([]byte(newSign[4:20]))
	if err != nil {
		return "", err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, []byte(playURLIV)).CryptBlocks(out, ct)
	plain, err := pkcs7Unpad(out)
	if err != nil {
		return "", fmt.Errorf("rr: unpad play url: %w", err)
	}
	return strings.TrimSpace(string(plain)), nil
}

func decodeBase64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 || len(b)%aes.BlockSize != 0 {
		return nil, errors.New("rr: invalid pkcs7 block length")
	}
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(b) {
		return nil, fmt.Errorf("rr: invalid pkcs7 padding %d", pad)
	}
	for i := len(b) - pad; i < len(b); i++ {
		if int(b[i]) != pad {
			return nil, errors.New("rr: corrupted pkcs7 padding")
		}
	}
	return b[:len(b)-pad], nil
}

func newDeviceUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NormalizeImageURL upgrades http://img.bwcgee.cn URLs to https:// and, when
// resizeWebP is true and no query string is present, appends the Renren WebP
// thumbnail transformation query.
func NormalizeImageURL(raw string, resizeWebP bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return s
	}
	if strings.EqualFold(u.Hostname(), "img.bwcgee.cn") {
		if strings.EqualFold(u.Scheme, "http") {
			u.Scheme = "https"
		}
		if resizeWebP && u.RawQuery == "" {
			u.RawQuery = imgResizeQuery
		}
		return u.String()
	}
	return s
}

func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

// Flexible JSON boundary types handle endpoints that mix strings and numbers
// (e.g. score "9.8" vs 9.8, dramaId "16119" vs 58458, mainDuration "3136").

type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		*f = flexString(strings.TrimSpace(str))
		return nil
	}
	*f = flexString(s)
	return nil
}

func (f flexString) String() string { return string(f) }

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		s = strings.TrimSpace(str)
		if s == "" {
			*f = 0
			return nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt64(fl)
		return nil
	}
	*f = 0
	return nil
}

type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		s = strings.TrimSpace(str)
		if s == "" {
			*f = 0
			return nil
		}
	}
	if fl, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexFloat64(fl)
		return nil
	}
	*f = 0
	return nil
}

type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = false
		return nil
	}
	switch strings.Trim(s, `"`) {
	case "true", "1", "TRUE", "True":
		*f = true
	default:
		*f = false
	}
	return nil
}
