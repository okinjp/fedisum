package apierr

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSnippet(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"short", "short"},
		{"  a \n\t b\x00c  ", "a b c"},
		{strings.Repeat("あ", 200), strings.Repeat("あ", 200)},
		{strings.Repeat("あ", 201), strings.Repeat("あ", 200) + "…"},
		{strings.Repeat("x", 199) + " y", strings.Repeat("x", 199) + "…"},
	} {
		if got := Snippet(c.in); got != c.want {
			t.Errorf("Snippet(%.20q…) = %.30q…, want %.30q…", c.in, got, c.want)
		}
	}
}

// Regression (leak audit 2026-12-08): an 8 MiB server message is cut to
// 200 runes for the error string and to MaxDetail bytes for Debug.
func TestHugeServerTextBounded(t *testing.T) {
	big := strings.Repeat("A", 8<<20)
	if s := Snippet(big); utf8.RuneCountInString(s) != MaxSnippet+1 || !strings.HasSuffix(s, "…") {
		t.Errorf("Snippet of 8 MiB: %d runes", utf8.RuneCountInString(s))
	}
	d := Detail(strings.Repeat("あ", 3<<20)) // 9 MiB, 3-byte runes
	if len(d) > MaxDetail+len("…") || !utf8.ValidString(d) || !strings.HasSuffix(d, "…") {
		t.Errorf("Detail: %d bytes, valid %v", len(d), utf8.ValidString(d))
	}
	if Detail("small") != "small" {
		t.Error("Detail cut a short text")
	}
}

type detailed struct{ d string }

func (e *detailed) Error() string        { return "x" }
func (e *detailed) ServerDetail() string { return e.d }

func TestDetailOf(t *testing.T) {
	if DetailOf(fmt.Errorf("wrap: %w", &detailed{"full"})) != "full" || DetailOf(errors.New("plain")) != "" || DetailOf(nil) != "" {
		t.Error("DetailOf")
	}
}
