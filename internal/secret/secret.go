// Package secret encrypts tokens at rest (AES-256-GCM) and signs cookies (HMAC-SHA256).
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

type Box struct {
	aead    cipher.AEAD
	hmacKey []byte
}

// New derives an encryption key and an HMAC key from a 32+ byte master secret.
func New(master []byte) (*Box, error) {
	if len(master) < 32 {
		return nil, errors.New("secret: master key must be at least 32 bytes")
	}
	ek := derive(master, "fedisum-enc-v1")
	block, err := aes.NewCipher(ek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead, hmacKey: derive(master, "fedisum-mac-v1")}, nil
}

func derive(master []byte, label string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(label))
	return m.Sum(nil)
}

func (b *Box) Seal(plain string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := b.aead.Seal(nonce, nonce, []byte(plain), nil)
	return base64.RawStdEncoding.EncodeToString(ct), nil
}

func (b *Box) Open(enc string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("secret: short ciphertext")
	}
	pt, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// Sign returns "value.signature".
func (b *Box) Sign(value string) string {
	m := hmac.New(sha256.New, b.hmacKey)
	m.Write([]byte(value))
	return value + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Verify checks a signed value and returns the original.
func (b *Box) Verify(signed string) (string, bool) {
	i := strings.LastIndexByte(signed, '.')
	if i < 0 {
		return "", false
	}
	v := signed[:i]
	if hmac.Equal([]byte(b.Sign(v)), []byte(signed)) {
		return v, true
	}
	return "", false
}

// RandomID returns a URL-safe random identifier with n bytes of entropy.
func RandomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}
