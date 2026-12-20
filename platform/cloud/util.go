package cloud

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
)

func newID() string { return uuid.NewString() }

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// encryptSecrets serializes and encrypts MCP secrets with AES-256-GCM.
func encryptSecrets(key []byte, s MCPSecret) (string, error) {
	plain, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plain, nil)
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

// decryptSecrets reverses encryptSecrets.
func decryptSecrets(key []byte, encoded string) (MCPSecret, error) {
	if strings.TrimSpace(encoded) == "" {
		return MCPSecret{}, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return MCPSecret{}, errors.New("corrupt secrets payload")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return MCPSecret{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return MCPSecret{}, err
	}
	if len(raw) < gcm.NonceSize() {
		return MCPSecret{}, errors.New("corrupt secrets payload")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return MCPSecret{}, errors.New("could not decrypt secrets; check MOTE_CLOUD_SECRET_KEY")
	}
	var out MCPSecret
	if err := json.Unmarshal(plain, &out); err != nil {
		return MCPSecret{}, err
	}
	return out, nil
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func truncateBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Do not split a UTF-8 rune.
	cut := max
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func formatTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func fmtErr(format string, args ...any) error { return fmt.Errorf(format, args...) }

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
