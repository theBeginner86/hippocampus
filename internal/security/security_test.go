package security

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	s, err := New([]byte("a passphrase of arbitrary length"))
	if err != nil {
		t.Fatal(err)
	}
	c1, _ := s.Seal("hello", "h|user|name")
	c2, _ := s.Seal("hello", "h|user|name")
	if c1 == c2 {
		t.Fatal("ciphertexts must differ: nonce must be random per value")
	}
	if p, err := s.Open(c1, "h|user|name"); err != nil || p != "hello" {
		t.Fatalf("open: %q %v", p, err)
	}
	if _, err := s.Open(c1, "h|user|other"); err == nil {
		t.Fatal("ciphertext moved to another slot must fail authentication")
	}
	tampered := []byte(c1)
	tampered[len(tampered)-1] ^= 1
	if _, err := s.Open(string(tampered), "h|user|name"); err == nil {
		t.Fatal("tampering must be detected")
	}
	if _, err := s.Open("short", "x"); err == nil {
		t.Fatal("short input must error, not panic")
	}
}

func TestLoadKey(t *testing.T) {
	dir := t.TempDir()
	k1, err := LoadKey("", dir, true)
	if err != nil || len(k1) != 32 {
		t.Fatalf("generate: %v", err)
	}
	k2, _ := LoadKey("", dir, true)
	if string(k1) != string(k2) {
		t.Fatal("generated key must persist")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "encryption.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", fi.Mode().Perm())
	}
	if _, err := LoadKey("", dir, false); err == nil {
		t.Fatal("cluster mode must require an explicit key")
	}
	if k, _ := LoadKey("explicit", dir, false); string(k) != "explicit" {
		t.Fatal("env key must win")
	}
}
