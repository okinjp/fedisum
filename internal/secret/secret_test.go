package secret

import (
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
