package account

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zcode2api/internal/shared"
)

func LoadSecret(data string) (string, error) {
	p := filepath.Join(data, "secret.key")
	b, e := os.ReadFile(p)
	if e == nil {
		return strings.TrimSpace(string(b)), nil
	}
	if !os.IsNotExist(e) {
		return "", e
	}
	s := shared.Random(32)
	return s, os.WriteFile(p, []byte(s), 0600)
}

// CredentialCipher shares the key schedule across operations. Each encryption
// still generates an independent nonce and uses the existing enc:v1 format.
type CredentialCipher struct {
	gcm cipher.AEAD
}

func NewCredentialCipher(secret string) (*CredentialCipher, error) {
	k := sha256.Sum256([]byte(secret))
	return newCredentialCipherFromKey(k[:])
}

func newCredentialCipherFromKey(key []byte) (*CredentialCipher, error) {
	b, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	g, e := cipher.NewGCM(b)
	if e != nil {
		return nil, e
	}
	return &CredentialCipher{gcm: g}, nil
}

func (c *CredentialCipher) Encrypt(s string) (string, error) {
	iv := make([]byte, 12)
	if _, e := rand.Read(iv); e != nil {
		return "", e
	}
	v := c.gcm.Seal(nil, iv, []byte(s), nil)
	enc := base64.RawURLEncoding.EncodeToString
	return "enc:v1:" + enc(iv) + "." + enc(v[len(v)-16:]) + "." + enc(v[:len(v)-16]), nil
}

func Decrypt(s, secret string) (string, error) {
	c, err := NewCredentialCipher(secret)
	if err != nil {
		return "", err
	}
	return c.Decrypt(s)
}

func decryptCredentialPayload(payload string, key []byte) (string, error) {
	c, err := newCredentialCipherFromKey(key)
	if err != nil {
		return "", err
	}
	return c.decryptPayload(payload)
}

func (c *CredentialCipher) Decrypt(s string) (string, error) {
	payload, encrypted := strings.CutPrefix(s, "enc:v1:")
	if !encrypted {
		return s, nil
	}
	return c.decryptPayload(payload)
}

func (c *CredentialCipher) decryptPayload(payload string) (string, error) {
	parts := strings.Split(payload, ".")
	if len(parts) != 3 {
		return "", errors.New("凭据格式无效")
	}
	decode := base64.RawURLEncoding.DecodeString
	iv, e := decode(parts[0])
	if e != nil {
		return "", e
	}
	tag, e := decode(parts[1])
	if e != nil {
		return "", e
	}
	ct, e := decode(parts[2])
	if e != nil {
		return "", e
	}
	if len(iv) != 12 || len(tag) != 16 {
		return "", fmt.Errorf("凭据长度无效")
	}
	v, e := c.gcm.Open(nil, iv, append(ct, tag...), nil)
	return string(v), e
}
