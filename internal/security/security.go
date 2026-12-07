//  Copyright 2024 Pranav Singh
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

// Package security implements encryption of values at rest.
//
// Values are sealed with AES-256-GCM using a fresh random 96-bit nonce per
// value. The output layout is nonce || ciphertext || tag and is stored as raw
// bytes (RESP bulk strings are binary safe, so no base64 inflation).
//
// The additional authenticated data (AAD) binds a ciphertext to the slot it
// was written to (namespace, key, field), so a ciphertext copied to another
// key or field fails authentication instead of silently decrypting.
package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const nonceSize = 12

var ErrCiphertextTooShort = errors.New("security: ciphertext too short")

type Security struct {
	aead cipher.AEAD
}

// New builds a Security from key material. Keys of exactly 16, 24 or 32 bytes
// are used as AES keys directly; any other length is treated as a passphrase
// and hashed with SHA-256 to a 32-byte key.
func New(key []byte) (*Security, error) {
	if len(key) == 0 {
		return nil, errors.New("security: empty encryption key")
	}
	k := key
	if l := len(key); l != 16 && l != 24 && l != 32 {
		sum := sha256.Sum256(key)
		k = sum[:]
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Security{aead: aead}, nil
}

// Seal encrypts plaintext. aad must be supplied identically to Open.
func (s *Security) Seal(plaintext, aad string) (string, error) {
	out := make([]byte, nonceSize, nonceSize+len(plaintext)+s.aead.Overhead())
	if _, err := io.ReadFull(rand.Reader, out); err != nil {
		return "", fmt.Errorf("security: nonce: %w", err)
	}
	out = s.aead.Seal(out, out[:nonceSize], []byte(plaintext), []byte(aad))
	return string(out), nil
}

// Open decrypts and authenticates a value produced by Seal.
func (s *Security) Open(sealed, aad string) (string, error) {
	if len(sealed) < nonceSize+s.aead.Overhead() {
		return "", ErrCiphertextTooShort
	}
	nonce, ct := []byte(sealed[:nonceSize]), []byte(sealed[nonceSize:])
	pt, err := s.aead.Open(nil, nonce, ct, []byte(aad))
	if err != nil {
		return "", fmt.Errorf("security: authentication failed: %w", err)
	}
	return string(pt), nil
}

// Overhead is the number of bytes Seal adds to a plaintext.
func (s *Security) Overhead() int { return nonceSize + s.aead.Overhead() }

// LoadKey resolves the encryption key.
//
// If envKey is non-empty it is used. Otherwise, when allowGenerate is true, a
// random 32-byte key is read from (or created at) <dataDir>/encryption.key
// with mode 0600. Cluster nodes must all share one key, so callers pass
// allowGenerate=false in cluster mode and require the operator to provide it
// (for example from a Kubernetes Secret).
func LoadKey(envKey, dataDir string, allowGenerate bool) ([]byte, error) {
	if envKey != "" {
		return []byte(envKey), nil
	}
	if !allowGenerate {
		return nil, errors.New("security: HIPPOCAMPUS_ENCRYPTION_KEY must be set in cluster mode (all nodes need the same key)")
	}
	path := filepath.Join(dataDir, "encryption.key")
	if b, err := os.ReadFile(path); err == nil && len(b) == 32 {
		return b, nil
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}
