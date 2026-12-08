package apierr

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A server's own error text (Misskey's error.message and error.code,
// Mastodon's "error") is untrusted and unbounded up to the read limit of
// the reply (16 MiB): before 2026-12-08 it went whole into runs.error and
// into a Warn line on every attempt. Errors now carry it two ways: Snippet
// (flattened, at most MaxSnippet runes) in the error string, which is what
// runs.error and the Info and higher log lines see, and Detail (the text
// as sent, at most MaxDetail bytes) for Debug logging only.

// MaxDetail bounds the full text kept for Debug logs.
const MaxDetail = 4 << 10

// Snippet is s flattened to one line (every run of whitespace and control
// characters becomes one space, the ends trimmed, so the text cannot
// inject log lines) and cut to MaxSnippet runes ("…"
// marks a cut). It reads no further into s than it needs.
func Snippet(s string) string {
	var b strings.Builder
	n := 0
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = b.Len() > 0
			continue
		}
		if n == MaxSnippet {
			return b.String() + "…"
		}
		if space {
			if n+1 == MaxSnippet {
				return b.String() + "…"
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// Detail is s cut to at most MaxDetail bytes on a rune boundary ("…"
// marks a cut). Invalid UTF-8 is kept as it is; slog quotes it.
func Detail(s string) string {
	if len(s) <= MaxDetail {
		return s
	}
	i := MaxDetail
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + "…"
}

// Detailed is implemented by errors that carry a server's error text: the
// full text (Detail) for Debug logs, when it is longer than or differs
// from what the error string shows.
type Detailed interface {
	ServerDetail() string
}

// DetailOf returns the server text of err or of an error it wraps ("" if
// none).
func DetailOf(err error) string {
	var d Detailed
	if errors.As(err, &d) {
		return d.ServerDetail()
	}
	return ""
}
