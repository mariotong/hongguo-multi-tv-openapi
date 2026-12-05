package tvbox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"unicode/utf16"
)

// mvm1 is the stream cipher the Movy upstream (api.wecollege.net) encrypts
// its /sources responses with, ported byte-for-byte from the reference
// implementation in CineFlow's electron/movy-upstream.cjs. The plaintext
// starts with the magic bytes "mvm1"; a wrong seed or a tampered payload
// fails that check after the XOR.

var errMvm1BadMagic = errors.New("tvbox: mvm1 解密失败（种子错误或数据被篡改）")

var mvm1K = [16]uint32{
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5,
	0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3,
	0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
}

var mvm1Magic = []byte{109, 118, 109, 49} // "mvm1"

// mvm1Fmix is the murmur3-style finalizer o() of the reference.
func mvm1Fmix(h uint32) uint32 {
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return h
}

// mvm1Rotl is the reference's u(): a 32-bit rotation whose count is taken
// modulo 32 first.
func mvm1Rotl(x uint32, r uint32) uint32 {
	r &= 31
	if r == 0 {
		return x
	}
	return x<<r | x>>(32-r)
}

// mvm1State is the key schedule: a sparse table of at most 8 slots among 61
// positions plus the accumulator the stream words are mixed from. The table
// is sparse because the reference keeps it in a length-61 array where the
// presence of an index — not its value — decides how the next word mixes.
type mvm1State struct {
	table map[int]uint32
	acc   uint32
}

// mvm1KeySchedule seeds the state from the seed string and the media id,
// mirroring the reference: FNV-1a over the seed's UTF-16 code units mixed
// with the id, then eight rounds scattering words into the sparse table.
func mvm1KeySchedule(seed string, mediaID uint32) mvm1State {
	h := uint32(0x811c9dc5)
	for _, unit := range utf16.Encode([]rune(seed)) {
		h = (h ^ uint32(unit)) * 0x1000193
	}
	s := mvm1Fmix(mvm1Fmix(h) ^ mvm1Fmix(mediaID^0x9e3779b9))
	table := make(map[int]uint32, 8)
	for e := 0; e < 8; e++ {
		a := int(s % 61)
		s = mvm1Rotl(s+0x9e3779b9, uint32(7+(7&e)))
		table[a] = s ^ mvm1Fmix(s)
		s = mvm1Fmix(s + uint32(a))
	}
	return mvm1State{table: table, acc: mvm1Fmix(0xa5a5a5a5 ^ s)}
}

// nextWord yields the wordIdx-th stream word. An untouched slot mixes by
// XOR, a slot already written mixes by OR — that asymmetry is what the
// sparse table is for.
func (st *mvm1State) nextWord(wordIdx int) uint32 {
	l := st.acc
	d := int(l % 61)
	var i uint32
	if _, present := st.table[d]; present {
		i = 0xffffffff
	}
	r := st.table[d] // absent slots read as zero, like undefined >>> 0
	c := uint32(0x9e3779b9) * uint32(wordIdx+1)
	n := r ^ c
	b := (l ^ n) | (l & n & i)
	b = mvm1Rotl(b+l, uint32(31&d)) ^ mvm1Rotl(l, uint32(31&(d*7)))
	l = mvm1Fmix(b + 0x9e3779b9)
	st.table[d] = l
	st.acc = l
	return l
}

// mvm1Keystream fills n bytes little-endian from the stream words.
func mvm1Keystream(seed string, mediaID uint32, n int) []byte {
	st := mvm1KeySchedule(seed, mediaID)
	out := make([]byte, n)
	word := 0
	for e := 0; e < n; {
		a := st.nextWord(word)
		word++
		out[e] = byte(a)
		e++
		if e < n {
			out[e] = byte(a >> 8)
			e++
		}
		if e < n {
			out[e] = byte(a >> 16)
			e++
		}
		if e < n {
			out[e] = byte(a >> 24)
			e++
		}
	}
	return out
}

// mvm1DecodeBase64 normalizes unpadded base64url into standard padded
// base64 before decoding, mirroring the reference's replace+padEnd+atob.
func mvm1DecodeBase64(s string) ([]byte, error) {
	s = strings.NewReplacer("-", "+", "_", "/").Replace(s)
	if rem := len(s) % 4; rem != 0 {
		s += strings.Repeat("=", 4-rem)
	}
	return base64.StdEncoding.DecodeString(s)
}

// mvm1Decrypt decodes and decrypts an enc=2 payload. The result is the
// plaintext after the magic, which must be present exactly.
func mvm1Decrypt(ciphertext, seed string, mediaID uint32) ([]byte, error) {
	data, err := mvm1DecodeBase64(ciphertext)
	if err != nil {
		return nil, errMvm1BadMagic
	}
	ks := mvm1Keystream(seed, mediaID, len(data))
	for i := range data {
		data[i] ^= ks[i]
	}
	if len(data) < len(mvm1Magic) || !bytes.Equal(data[:len(mvm1Magic)], mvm1Magic) {
		return nil, errMvm1BadMagic
	}
	return data[len(mvm1Magic):], nil
}

// mvm1Encrypt is the symmetric counterpart used to answer as the upstream
// in tests; the real encryption happens server-side.
func mvm1Encrypt(plaintext []byte, seed string, mediaID uint32) string {
	plain := make([]byte, len(mvm1Magic)+len(plaintext))
	copy(plain, mvm1Magic)
	copy(plain[len(mvm1Magic):], plaintext)
	ks := mvm1Keystream(seed, mediaID, len(plain))
	for i := range plain {
		plain[i] ^= ks[i]
	}
	return base64.RawURLEncoding.EncodeToString(plain)
}
