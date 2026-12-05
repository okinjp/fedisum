// Package secret encrypts tokens at rest (AES-256-GCM) and signs cookies
// (HMAC-SHA256), with key rotation (spec §22.3).
//
// A Box holds the current master key and any number of previous ones.
// Seal and Sign use the current key only; Open and Verify accept every key.
// Ciphertext is "v1.<kid>.<base64>", where kid names the master key that
// sealed it (first 8 hex digits of HMAC(master, "fedisum kid")). Values
// sealed before rotation existed have no prefix; Open tries every key on
// them. Raw base64 never contains '.', so the two forms cannot be confused.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// Prefix starts every ciphertext sealed with a key id.
const Prefix = "v1."

type key struct {
	kid     string
	aead    cipher.AEAD
	hmacKey []byte
}

type Box struct {
	keys []key // keys[0] is the current key
}

// ErrNoKey: the ciphertext names a key id the Box does not hold.
var ErrNoKey = errors.New("secret: ciphertext sealed with an unknown key")

// New derives the encryption and HMAC keys from the current 32+ byte master
// secret and from any previous ones (decryption and verification only).
func New(master []byte, previous ...[]byte) (*Box, error) {
	b := &Box{}
	for i, m := range append([][]byte{master}, previous...) {
		k, err := newKey(m)
		if err != nil {
			return nil, err
		}
		dup := false
		for _, o := range b.keys {
			dup = dup || o.kid == k.kid
		}
		if dup {
			if i == 0 {
				return nil, errors.New("secret: duplicate key")
			}
			continue // a previous key equal to the current one changes nothing
		}
		b.keys = append(b.keys, k)
	}
	return b, nil
}

func newKey(master []byte) (key, error) {
	if len(master) < 32 {
		return key{}, errors.New("secret: master key must be at least 32 bytes")
	}
	block, err := aes.NewCipher(derive(master, "fedisum-enc-v1"))
	if err != nil {
		return key{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return key{}, err
	}
	return key{kid: KID(master), aead: aead, hmacKey: derive(master, "fedisum-mac-v1")}, nil
}

// KID returns the key id of a master secret.
func KID(master []byte) string {
	return hex.EncodeToString(derive(master, "fedisum kid"))[:8]
}

func derive(master []byte, label string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(label))
	return m.Sum(nil)
}

// KID is the id of the current key.
func (b *Box) KID() string { return b.keys[0].kid }

// KIDs lists the ids of all keys, current first.
func (b *Box) KIDs() []string {
	out := make([]string, len(b.keys))
	for i, k := range b.keys {
		out[i] = k.kid
	}
	return out
}

// Has reports whether the Box holds the key with this id.
func (b *Box) Has(kid string) bool {
	for _, k := range b.keys {
		if k.kid == kid {
			return true
		}
	}
	return false
}

// KIDOf returns the key id named by a ciphertext, or "" for the unprefixed
// legacy form (and anything else without a valid prefix).
func KIDOf(enc string) string {
	if !strings.HasPrefix(enc, Prefix) {
		return ""
	}
	rest := enc[len(Prefix):]
	i := strings.IndexByte(rest, '.')
	if i != 8 {
		return ""
	}
	return rest[:i]
}

func (b *Box) Seal(plain string) (string, error) {
	k := b.keys[0]
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := k.aead.Seal(nonce, nonce, []byte(plain), nil)
	return Prefix + k.kid + "." + base64.RawStdEncoding.EncodeToString(ct), nil
}

func (b *Box) Open(enc string) (string, error) {
	p, _, err := b.OpenKID(enc)
	return p, err
}

// OpenKID is Open that also returns the id of the key that opened enc
// (rekey and export use it to place legacy values).
func (b *Box) OpenKID(enc string) (string, string, error) {
	if strings.HasPrefix(enc, Prefix) {
		kid := KIDOf(enc)
		if kid == "" {
			return "", "", errors.New("secret: malformed ciphertext")
		}
		for _, k := range b.keys {
			if k.kid == kid {
				p, err := k.open(enc[len(Prefix)+len(kid)+1:])
				return p, kid, err
			}
		}
		return "", kid, ErrNoKey
	}
	var first error
	for _, k := range b.keys {
		p, err := k.open(enc)
		if err == nil {
			return p, k.kid, nil
		}
		if first == nil {
			first = err
		}
	}
	return "", "", first
}

func (k key) open(enc string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	ns := k.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("secret: short ciphertext")
	}
	pt, err := k.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// Sign returns "value.signature" made with the current key.
func (b *Box) Sign(value string) string {
	return value + "." + b.keys[0].mac(value)
}

func (k key) mac(value string) string {
	m := hmac.New(sha256.New, k.hmacKey)
	m.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Verify checks a value signed with any of the keys and returns the original.
func (b *Box) Verify(signed string) (string, bool) {
	i := strings.LastIndexByte(signed, '.')
	if i < 0 {
		return "", false
	}
	v, sig := signed[:i], signed[i+1:]
	for _, k := range b.keys {
		if hmac.Equal([]byte(k.mac(v)), []byte(sig)) {
			return v, true
		}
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
