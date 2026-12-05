package secret

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestBox(t *testing.T) {
	if _, err := New([]byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
	b, err := New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := b.Seal("token")
	if err != nil || strings.Contains(enc, "token") {
		t.Fatalf("seal: %v %q", err, enc)
	}
	if p, err := b.Open(enc); err != nil || p != "token" {
		t.Fatalf("open: %v %q", err, p)
	}
	if _, err := b.Open(enc[:len(enc)-2] + "AA"); err == nil {
		t.Error("tampered ciphertext opened")
	}
	if _, err := b.Open("!!"); err == nil {
		t.Error("non-base64 opened")
	}
	if _, err := b.Open("AA"); err == nil {
		t.Error("short ciphertext opened")
	}
	other, _ := New([]byte(strings.Repeat("o", 32)))
	if _, err := other.Open(enc); err == nil {
		t.Error("opened with another key")
	}
	s := b.Sign("v.with.dots")
	if v, ok := b.Verify(s); !ok || v != "v.with.dots" {
		t.Errorf("verify: %q %v", v, ok)
	}
	if _, ok := b.Verify(s + "x"); ok {
		t.Error("tampered signature verified")
	}
	if _, ok := b.Verify("nodot"); ok {
		t.Error("unsigned value verified")
	}
	if _, ok := other.Verify(s); ok {
		t.Error("verified with another key")
	}
	if a, c := RandomID(12), RandomID(12); a == c || len(a) != 16 {
		t.Errorf("random ids %q %q", a, c)
	}
}

// legacySeal produces the unprefixed ciphertext of versions before key
// rotation (spec §22.3).
func legacySeal(t *testing.T, master []byte, plain string) string {
	t.Helper()
	k, err := newKey(master)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, k.aead.NonceSize())
	ct := k.aead.Seal(nonce, nonce, []byte(plain), nil)
	return base64.RawStdEncoding.EncodeToString(ct)
}

func TestRotation(t *testing.T) {
	oldM, newM := []byte(strings.Repeat("o", 32)), []byte(strings.Repeat("n", 32))
	old, _ := New(oldM)
	b, err := New(newM, oldM)
	if err != nil {
		t.Fatal(err)
	}
	if len(KID(oldM)) != 8 || KID(oldM) == KID(newM) || b.KID() != KID(newM) || !b.Has(KID(oldM)) || len(b.KIDs()) != 2 {
		t.Fatalf("kids: %v", b.KIDs())
	}
	enc, _ := b.Seal("tok")
	if !strings.HasPrefix(enc, "v1."+KID(newM)+".") || KIDOf(enc) != KID(newM) {
		t.Fatalf("seal format %q", enc)
	}
	// values sealed with the previous key, prefixed and legacy
	oenc, _ := old.Seal("old")
	for _, e := range []string{oenc, legacySeal(t, oldM, "old")} {
		p, kid, err := b.OpenKID(e)
		if err != nil || p != "old" || kid != KID(oldM) {
			t.Errorf("open %q: %q %q %v", e, p, kid, err)
		}
	}
	if KIDOf(legacySeal(t, oldM, "x")) != "" || KIDOf("v1.abc.x") != "" {
		t.Error("KIDOf on legacy / malformed")
	}
	// the old key alone cannot open what the new key sealed
	if _, err := old.Open(enc); err != ErrNoKey {
		t.Errorf("unknown kid: %v", err)
	}
	if _, err := b.Open("v1.zz.AAAA"); err == nil {
		t.Error("malformed prefix opened")
	}
	// signatures: made with the current key, previous ones still verify
	if v, ok := b.Verify(old.Sign("sid")); !ok || v != "sid" {
		t.Error("previous-key signature rejected")
	}
	if _, ok := old.Verify(b.Sign("sid")); ok {
		t.Error("old-only box verified a new signature")
	}
	if b.Sign("sid") == old.Sign("sid") {
		t.Error("signed with the previous key")
	}
	// after PREVIOUS is dropped the old values no longer open
	nb, _ := New(newM)
	if _, err := nb.Open(oenc); err == nil {
		t.Error("dropped key still opens")
	}
	if _, err := New(newM, newM); err != nil {
		t.Errorf("previous equal to current: %v", err)
	}
	if _, err := New(newM, []byte("short")); err == nil {
		t.Error("short previous key accepted")
	}
}
