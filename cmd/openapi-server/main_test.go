package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestHashedKeyStoreCompatibleWithHongguoKeysJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	secret := "hgk_test_secret_1234567890"
	sum := sha256.Sum256([]byte(secret))
	entries := []map[string]any{
		{
			"id":             "k1",
			"name":           "TV Key",
			"hash":           hex.EncodeToString(sum[:]),
			"prefix":         "hgk_test_sec",
			"createdAt":      "2026-12-04T00:00:00Z",
			"favoritesWrite": true,
		},
	}
	b, _ := json.Marshal(entries)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	store := newHashedKeyStore(path)
	check := buildAuthCheck(store, nil)
	if !check(secret) {
		t.Fatal("expected valid key from keys.json to pass")
	}
	if check("hgk_wrong") {
		t.Fatal("expected wrong key to fail")
	}
}
