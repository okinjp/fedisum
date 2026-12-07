package apierr

import (
	"strings"
	"testing"
)

func TestBodyNote(t *testing.T) {
	cases := []struct {
		data, ct, want string
	}{
		{"", "text/html; charset=utf-8", "(empty body, content-type text/html)"},
		{"  \n\t ", "", "(empty body)"},
		{"<html>\n<head><title>500</title></head>\n<body>oops</body></html>", "text/html",
			"(body: <html> <head><title>500</title></head> <body>oops</body></html>)"},
		{"line1\r\nline2\x00\x07end", "text/plain", "(body: line1 line2 end)"},
	}
	for _, c := range cases {
		if got := BodyNote([]byte(c.data), c.ct); got != c.want {
			t.Errorf("BodyNote(%q, %q) = %q, want %q", c.data, c.ct, got, c.want)
		}
	}
	long := BodyNote([]byte(strings.Repeat("あ", MaxSnippet+50)), "text/plain")
	if !strings.HasSuffix(long, "…)") || strings.Count(long, "あ") != MaxSnippet {
		t.Errorf("long body not truncated to %d runes: %q", MaxSnippet, long)
	}
}

func TestEmptyNote(t *testing.T) {
	if got := EmptyNote(nil, "text/html"); got != "(empty body, content-type text/html)" {
		t.Errorf("empty: %q", got)
	}
	if got := EmptyNote([]byte("<html>secret-echo</html>"), "text/html; charset=utf-8"); got != "(unstructured body, content-type text/html)" {
		t.Errorf("unstructured: %q", got)
	}
}
