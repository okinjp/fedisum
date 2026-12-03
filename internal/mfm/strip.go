// Package mfm converts MFM (Markup language For Misskey) text into plain text
// suitable for summarization. It is an independent implementation written
// from the public MFM documentation; it does not build a syntax tree and does
// not try to render anything.
package mfm

import (
	"regexp"
	"strings"
)

var (
	reCodeBlock  = regexp.MustCompile("(?s)```.*?```")
	reMathBlock  = regexp.MustCompile(`(?s)\\\[.*?\\\]`)
	reMathInline = regexp.MustCompile(`\\\(.*?\\\)`)
	reInlineCode = regexp.MustCompile("`[^`\n]+`")
	reTags       = regexp.MustCompile(`</?(small|center|i|b|s|plain|motion|flip|jump)>`)
	reLinkLabel  = regexp.MustCompile(`\??\[([^\]\n]*)\]\((https?://[^)\s]+)\)`)
	reURL        = regexp.MustCompile(`https?://[^\s<>"'）)」】]+`)
	reEmoji      = regexp.MustCompile(`:([a-zA-Z0-9_+\-]+)(@[a-zA-Z0-9.\-]+)?:`)
	reDecor      = regexp.MustCompile(`(\*\*\*|\*\*|__|~~)`)
	reSearch     = regexp.MustCompile(`(?m)^(.+?)[ 　](?:検索|Search|\[検索\]|\[Search\])$`)
	reQuote      = regexp.MustCompile(`(?m)^>\s?`)
	reSpaces     = regexp.MustCompile(`[ \t　]+`)
	reBlankLines = regexp.MustCompile(`\n{3,}`)
)

// Strip returns plain text. URLs become "<url>", custom emoji become their
// name, MFM functions ($[fn ...]) keep only their content.
func Strip(s string) string {
	s = reCodeBlock.ReplaceAllString(s, "[code]")
	s = reMathBlock.ReplaceAllString(s, "[math]")
	s = reMathInline.ReplaceAllString(s, "[math]")
	s = reInlineCode.ReplaceAllStringFunc(s, func(m string) string { return strings.Trim(m, "`") })
	s = stripFunctions(s)
	s = reTags.ReplaceAllString(s, "")
	s = reLinkLabel.ReplaceAllString(s, "$1")
	s = reURL.ReplaceAllString(s, "<url>")
	s = reEmoji.ReplaceAllString(s, "$1")
	s = reDecor.ReplaceAllString(s, "")
	s = reSearch.ReplaceAllString(s, "$1")
	s = reQuote.ReplaceAllString(s, "")
	s = reSpaces.ReplaceAllString(s, " ")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// stripFunctions removes "$[name.args " prefixes and their matching "]",
// handling nesting with a small stack scanner.
func stripFunctions(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '$' && i+1 < len(rs) && rs[i+1] == '[' {
			// skip "$[" + function name/args up to first space
			j := i + 2
			for j < len(rs) && rs[j] != ' ' && rs[j] != ']' && rs[j] != '\n' {
				j++
			}
			if j < len(rs) && rs[j] == ' ' {
				depth++
				i = j // skip the space too
				continue
			}
		}
		if rs[i] == ']' && depth > 0 {
			depth--
			continue
		}
		b.WriteRune(rs[i])
	}
	return b.String()
}

// Truncate cuts s to at most n runes, appending "…" when cut.
func Truncate(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
