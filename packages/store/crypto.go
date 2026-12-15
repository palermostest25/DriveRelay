package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SecretBox encrypts and decrypts stored provider/webhook/OIDC secrets using AES-256-GCM.
type SecretBox struct {
	aead cipher.AEAD
}

// OpenSecretBox loads a 32-byte master key from envKey (hex or passphrase) or creates/loads
// `<keyPath>` with mode 0600.
func OpenSecretBox(keyPath, envKey string) (*SecretBox, error) {
	var raw [32]byte
	envKey = strings.TrimSpace(envKey)
	if envKey != "" {
		if b, err := hex.DecodeString(envKey); err == nil && len(b) == 32 {
			copy(raw[:], b)
		} else {
			raw = sha256.Sum256([]byte(envKey))
		}
	} else {
		if b, err := os.ReadFile(keyPath); err == nil {
			dec, err := hex.DecodeString(strings.TrimSpace(string(b)))
			if err != nil || len(dec) != 32 {
				return nil, fmt.Errorf("invalid master key in %s", keyPath)
			}
			copy(raw[:], dec)
		} else if os.IsNotExist(err) {
			if _, err := rand.Read(raw[:]); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(keyPath), 0o750); err != nil {
				return nil, err
			}
			if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(raw[:])+"\n"), 0o600); err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	blk, err := aes.NewCipher(raw[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

func (s *SecretBox) Seal(plaintext []byte) (string, error) {
	if len(plaintext) == 0 {
		return "", nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := s.aead.Seal(nonce, nonce, plaintext, nil)
	return "v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

func (s *SecretBox) Open(encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, nil
	}
	b64 := strings.TrimPrefix(encoded, "v1:")
	ct, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	ns := s.aead.NonceSize()
	if len(ct) < ns {
		return nil, fmt.Errorf("ciphertext too short")
	}
	return s.aead.Open(nil, ct[:ns], ct[ns:], nil)
}
