// Package mfm converts MFM (Markup language For Misskey) text into plain text
// suitable for summarization. It is an independent implementation written
// from the public MFM documentation; it does not build a syntax tree and does
// not try to render anything.
package mfm

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	reMathBlock  = regexp.MustCompile(`(?s)\\\[.*?\\\]`)
	reMathInline = regexp.MustCompile(`\\\(.*?\\\)`)
	reTags       = regexp.MustCompile(`</?(small|center|i|b|s|plain|motion|flip|jump|sup|sub)>`)
	reLinkLabel  = regexp.MustCompile(`\??\[([^\]\n]*)\]\((https?://[^)\s]+)\)`)
	reURL        = regexp.MustCompile(`https?://[^\s<>"'）)」】]+`)
	reSearch     = regexp.MustCompile(`(?m)^(.+?)[ 　](?:検索|Search|\[検索\]|\[Search\])$`)
	reQuote      = regexp.MustCompile(`(?m)^>\s?`)
	reSpaces     = regexp.MustCompile(`[ \t　]+`)
	reBlankLines = regexp.MustCompile(`\n{3,}`)
)

// Strip returns plain text. URLs become "<url>", code blocks "[code]",
// custom emoji keep their ":name:" form (the host of ":name@host:" is
// dropped), MFM functions ($[fn ...]) keep only their content, and paired
// emphasis markers are removed. Literal regions (<plain>...</plain> and
// inline code) keep their content untouched. Broken markup is left as
// close to the original as possible rather than eating the text after it.
// Strip is idempotent: Strip(Strip(s)) == Strip(s).
func Strip(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = stripCodeBlocks(s)
	s = reMathBlock.ReplaceAllString(s, "[math]")
	s = reMathInline.ReplaceAllString(s, "[math]")
	var protected []string
	s, protected = protectLiteral(s)
	s = stripFunctions(s)
	s = reTags.ReplaceAllString(s, "")
	s = reLinkLabel.ReplaceAllString(s, "$1")
	s = reURL.ReplaceAllString(s, "<url>")
	s = normalizeEmoji(s)
	s = stripDecor(s)
	s = reSearch.ReplaceAllString(s, "$1")
	s = reQuote.ReplaceAllString(s, "")
	s = reSpaces.ReplaceAllString(s, " ")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	s = restoreLiteral(s, protected)
	return strings.TrimSpace(s)
}

// stripCodeBlocks replaces fenced code blocks with "[code]". An unclosed
// fence takes the rest of the text as code.
func stripCodeBlocks(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "```")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		rest := s[i+3:]
		j := strings.Index(rest, "```")
		b.WriteString(s[:i])
		b.WriteString("[code]")
		if j < 0 {
			return b.String()
		}
		s = rest[j+3:]
	}
}

// protectLiteral swaps <plain>...</plain> contents and inline code contents
// for placeholders so the later passes cannot strip markup inside them.
// The tags/backticks themselves are dropped. An unclosed <plain> or
// backtick is left alone.
func protectLiteral(s string) (string, []string) {
	var protected []string
	placeholder := func(content string) string {
		// Defuse "$[" like Excerpt does, so the literal text survives a
		// second Strip (idempotence) instead of being read as a function.
		content = strings.ReplaceAll(content, "$[", "＄[")
		protected = append(protected, content)
		return "\x00" + strconv.Itoa(len(protected)-1) + "\x00"
	}
	// <plain>...</plain> (nesting is not a thing in MFM plain)
	var b strings.Builder
	for {
		i := strings.Index(s, "<plain>")
		if i < 0 {
			b.WriteString(s)
			break
		}
		rest := s[i+len("<plain>"):]
		j := strings.Index(rest, "</plain>")
		if j < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:i])
		b.WriteString(placeholder(rest[:j]))
		s = rest[j+len("</plain>"):]
	}
	s = b.String()
	// inline code `...` on one line
	b.Reset()
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] != '`' {
			b.WriteRune(rs[i])
			continue
		}
		j := i + 1
		for j < len(rs) && rs[j] != '`' && rs[j] != '\n' {
			j++
		}
		if j < len(rs) && rs[j] == '`' && j > i+1 {
			b.WriteString(placeholder(string(rs[i+1 : j])))
			i = j
			continue
		}
		b.WriteRune(rs[i])
	}
	return b.String(), protected
}

func restoreLiteral(s string, protected []string) string {
	for i, p := range protected {
		s = strings.ReplaceAll(s, "\x00"+strconv.Itoa(i)+"\x00", p)
	}
	return s
}

// stripFunctions removes "$[name.args " prefixes and their matching "]",
// keeping the content. Nested functions are handled by recursion, and
// ordinary balanced brackets inside the content (配列[0] and the like) are
// kept. A function with no closing "]" is left as written (its content is
// still scanned for nested functions), so broken markup cannot swallow the
// text after it.
func stripFunctions(s string) string {
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(rs); {
		if rs[i] == '$' && i+1 < len(rs) && rs[i+1] == '[' {
			if content, next, ok := parseFunction(rs, i); ok {
				b.WriteString(stripFunctions(content))
				i = next
				continue
			}
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

// parseFunction parses "$[header content]" at rs[i] (rs[i] == '$'). The
// header is a function name with optional ".arg=value" parts, separated
// from the content by whitespace (space, tab or newline). It returns the
// content and the index just past the closing "]". ok is false when the
// header is not a plausible function name or there is no closing "]"
// (ordinary balanced "[...]" pairs inside the content do not close it).
func parseFunction(rs []rune, i int) (string, int, bool) {
	j := i + 2
	for j < len(rs) && !unicode.IsSpace(rs[j]) && rs[j] != ']' {
		j++
	}
	if j >= len(rs) || !unicode.IsSpace(rs[j]) || !validFuncHeader(rs[i+2:j]) {
		return "", 0, false
	}
	start := j + 1 // skip the separator; content may itself start with space
	depth := 0     // ordinary bracket nesting inside the content
	for k := start; k < len(rs); k++ {
		switch {
		case rs[k] == '$' && k+1 < len(rs) && rs[k+1] == '[':
			// A nested function: skip over it whole if it parses, so its
			// "]" is not mistaken for ours. If it does not parse, fall
			// through and treat its "[" as an ordinary bracket.
			if _, next, ok := parseFunction(rs, k); ok {
				k = next - 1
				continue
			}
			depth++
			k++ // consume the "["
		case rs[k] == '[':
			depth++
		case rs[k] == ']':
			if depth == 0 {
				return string(rs[start:k]), k + 1, true
			}
			depth--
		}
	}
	return "", 0, false
}

// validFuncHeader reports whether h looks like an MFM function name with
// optional arguments: "x2", "fg.color=f0f", "scale.x=2,y=3", "font.serif".
func validFuncHeader(h []rune) bool {
	if len(h) == 0 || !unicode.IsLetter(h[0]) {
		return false
	}
	for _, r := range h {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			continue
		}
		switch r {
		case '.', '=', ',', '-', '_', '+':
		default:
			return false
		}
	}
	return true
}

// normalizeEmoji rewrites custom emoji ":name@host:" to ":name:" and
// leaves ":name:" as it is. A colon pair is only an emoji when the name
// contains a letter or "_" (so the ":30:" in "12:30:45" is safe) and the
// surrounding characters are not identifier-like (so "std::move" and
// "a:b:c" are safe). Japanese text may touch the colons directly.
func normalizeEmoji(s string) string {
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(rs); {
		if rs[i] == ':' && (i == 0 || !emojiBoundaryBlocker(rs[i-1])) {
			if name, next, ok := parseEmoji(rs, i); ok {
				b.WriteString(":")
				b.WriteString(name)
				b.WriteString(":")
				i = next
				continue
			}
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

// emojiBoundaryBlocker reports whether r next to a colon means the colon
// is part of a larger identifier, time or namespace rather than an emoji.
func emojiBoundaryBlocker(r rune) bool {
	return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == ':' || r == '.' || r == '+' || r == '-')
}

// parseEmoji parses ":name:" or ":name@host:" at rs[i] (rs[i] == ':').
func parseEmoji(rs []rune, i int) (string, int, bool) {
	j := i + 1
	hasLetter := false
	for j < len(rs) && isEmojiNameRune(rs[j]) {
		if unicode.IsLetter(rs[j]) || rs[j] == '_' {
			hasLetter = true
		}
		j++
	}
	if j == i+1 || !hasLetter {
		return "", 0, false
	}
	name := string(rs[i+1 : j])
	if j < len(rs) && rs[j] == '@' { // drop the host
		k := j + 1
		for k < len(rs) && (unicode.IsLetter(rs[k]) || unicode.IsDigit(rs[k]) || rs[k] == '.' || rs[k] == '-') {
			k++
		}
		if k == j+1 {
			return "", 0, false
		}
		j = k
	}
	if j >= len(rs) || rs[j] != ':' {
		return "", 0, false
	}
	if j+1 < len(rs) && emojiBoundaryBlocker(rs[j+1]) {
		return "", 0, false
	}
	return name, j + 1, true
}

func isEmojiNameRune(r rune) bool {
	return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '+' || r == '-')
}

// stripDecor removes paired emphasis markers (***, **, __, ~~). Unpaired
// markers stay, so "2**3" is untouched, and a pair whose content is a bare
// ASCII identifier or number stays too, so "__init__" and "2**3**4" are
// not mangled.
func stripDecor(s string) string {
	for _, marker := range []string{"***", "**", "__", "~~"} {
		s = stripDecorPair(s, marker)
	}
	return s
}

func stripDecorPair(s, marker string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, marker)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		rest := s[i+len(marker):]
		j := strings.Index(rest, marker)
		if j < 0 {
			b.WriteString(s)
			return b.String()
		}
		content := rest[:j]
		if !decorContentOK(marker, content) {
			// Not emphasis: keep this marker and look further. The
			// would-be closing marker may still open a real pair.
			b.WriteString(s[:i+len(marker)])
			s = rest
			continue
		}
		b.WriteString(s[:i])
		b.WriteString(content)
		s = rest[j+len(marker):]
	}
}

func decorContentOK(marker, content string) bool {
	if content == "" || strings.Contains(content, "\n") {
		return false
	}
	if strings.TrimSpace(content) != content {
		return false
	}
	// A bare number between markers is arithmetic, not emphasis
	// ("2**3**4"). For "__" a bare ASCII identifier is code far more
	// often than emphasis ("__init__"); "**bold**" still strips.
	bare := true
	for _, r := range content {
		if r >= 128 || !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '-') {
			bare = false
			break
		}
	}
	if !bare {
		return true
	}
	if marker == "__" {
		return false
	}
	for _, r := range content {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// Truncate cuts s to at most n runes, appending "…" when cut.
func Truncate(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
