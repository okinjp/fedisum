// Package apierr formats the diagnostic context attached to API errors:
// which endpoint was called and, when the reply carried no structured
// error message, what the body actually looked like. Without this, a
// bare "api 500: " in the log cannot be told apart from an HTML error
// page or an empty reply, nor tied to the page (cursor) that failed.
package apierr

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxSnippet bounds the body excerpt kept in an error string. The body
// is a server's error reply, but it is still untrusted text headed for
// logs, so it is kept short and flattened to one line.
const MaxSnippet = 200

// BodyNote describes a reply body that carried no structured error
// message: "(empty body, content-type text/html)" for an empty reply,
// or a flattened, truncated excerpt otherwise. HTML is shown as-is
// (tags included): the point is recognising an error page, and the
// excerpt is too short to be anything but a fingerprint.
func BodyNote(data []byte, contentType string) string {
	flat := flatten(string(data))
	if flat == "" {
		if ct := mediaType(contentType); ct != "" {
			return "(empty body, content-type " + ct + ")"
		}
		return "(empty body)"
	}
	if utf8.RuneCountInString(flat) > MaxSnippet {
		flat = string([]rune(flat)[:MaxSnippet]) + "…"
	}
	return "(body: " + flat + ")"
}

// EmptyNote is BodyNote without the excerpt, for endpoints whose
// replies must not be quoted at all (OAuth token endpoints: a broken
// server might echo request parameters, which include secrets).
func EmptyNote(data []byte, contentType string) string {
	if strings.TrimSpace(string(data)) == "" {
		if ct := mediaType(contentType); ct != "" {
			return "(empty body, content-type " + ct + ")"
		}
		return "(empty body)"
	}
	if ct := mediaType(contentType); ct != "" {
		return "(unstructured body, content-type " + ct + ")"
	}
	return "(unstructured body)"
}

// flatten collapses every run of whitespace and control characters to
// one space and trims the ends, so a body cannot inject log lines.
func flatten(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// mediaType drops parameters ("text/html; charset=utf-8" -> "text/html").
func mediaType(ct string) string {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.TrimSpace(ct)
}
