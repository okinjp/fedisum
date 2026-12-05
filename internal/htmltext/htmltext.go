// Package htmltext turns the small HTML subset of Mastodon API content
// (status content, account note) into plain text with the standard library
// only. It is not a general HTML parser: tags are dropped, <br> and block
// boundaries become newlines, entities are decoded. Mastodon wraps the
// hidden parts of long links in <span class="invisible"> / "ellipsis"; their
// text is kept, so a link reads as its full URL.
package htmltext

import (
	"html"
	"strings"
)

// Text converts content HTML to plain text.
func Text(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '<' {
			j := strings.IndexByte(s[i:], '<')
			if j < 0 {
				j = len(s) - i
			}
			b.WriteString(s[i : i+j])
			i += j
			continue
		}
		end := strings.IndexByte(s[i:], '>')
		if end < 0 { // a lone '<': keep it as text
			b.WriteString(s[i:])
			break
		}
		switch tagName(s[i+1 : i+end]) {
		case "br":
			b.WriteString("\n")
		case "/p", "/li", "/blockquote", "/pre", "/h1", "/h2", "/h3", "/h4", "/h5", "/h6":
			b.WriteString("\n\n")
		}
		i += end + 1
	}
	out := html.UnescapeString(b.String())
	// collapse the trailing blank lines left by the last block
	lines := strings.Split(out, "\n")
	for k := range lines {
		lines[k] = strings.TrimRight(lines[k], " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n ")
}

// tagName returns the lower-case tag name of "p class=x" or "/p" ("/p").
func tagName(t string) string {
	t = strings.TrimSpace(t)
	closing := strings.HasPrefix(t, "/")
	t = strings.TrimPrefix(t, "/")
	n := 0
	for n < len(t) && (t[n] >= 'a' && t[n] <= 'z' || t[n] >= 'A' && t[n] <= 'Z' || t[n] >= '0' && t[n] <= '9') {
		n++
	}
	name := strings.ToLower(t[:n])
	if closing {
		return "/" + name
	}
	return name
}
