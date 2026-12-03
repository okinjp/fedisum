package mfm

import (
	"html"
	"regexp"
	"strings"
)

// LLM replies often carry Markdown (**bold**, `code`, "# heading", lists,
// [links](url)). In a Misskey note (MFM) most of it shows as stray symbols,
// and some MFM syntax does more than format: "@user" mentions — which in a
// specified (direct) note adds that user to the recipients — "#tag",
// "$[fn ...]", <center> and friends, and "query 検索" search boxes.
//
// MFM shares "**bold**" with Markdown, so bold is kept; everything else is
// reduced to plain text. (Written from the public MFM syntax documentation;
// no Misskey code is used.)

var (
	reFence      = regexp.MustCompile("(?m)^[ \t]*```[^\n]*\n?")
	reMdCode     = regexp.MustCompile("`+([^`\n]*)`+")
	reHeading    = regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t]+`)
	reRule       = regexp.MustCompile(`(?m)^[ \t]*(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$\n?`)
	reMdQuote    = regexp.MustCompile(`(?m)^[ \t]*>[ \t]?`)
	reBullet     = regexp.MustCompile(`(?m)^([ \t]*)[*+][ \t]+`)
	reImage      = regexp.MustCompile(`!\[([^\]\n]*)\]\([^)\n]*\)`)
	reMdLink     = regexp.MustCompile(`\??\[([^\]\n]+)\]\([^)\n]*\)`)
	reTriple     = regexp.MustCompile(`\*\*\*([^*\n]+)\*\*\*`)
	reUnderBold  = regexp.MustCompile(`__([^_\n]+)__`)
	reItalic     = regexp.MustCompile(`\*([^*\n]+)\*`)
	reStrike     = regexp.MustCompile(`~~([^~\n]+)~~`)
	reManyBlanks = regexp.MustCompile(`\n{3,}`)

	reAt      = regexp.MustCompile(`@([A-Za-z0-9_])`)
	reHash    = regexp.MustCompile(`#([^\s#])`)
	reMFMTag  = regexp.MustCompile(`</?(small|center|i|b|s|plain|motion|flip|jump|sup|sub)>`)
	reSearchQ = regexp.MustCompile(`(?m)[ 　]+(検索|Search|\[検索\]|\[Search\])$`)
	reBold    = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
)

const boldMark = "\x00"

// CleanMarkdown turns an LLM reply into plain text, keeping only "**bold**"
// (balanced pairs on one line). It is idempotent.
func CleanMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, boldMark, "")
	s = reFence.ReplaceAllString(s, "")
	s = reMdCode.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "") // leftovers would open MFM inline code
	s = reRule.ReplaceAllString(s, "")
	s = reHeading.ReplaceAllString(s, "")
	s = reMdQuote.ReplaceAllString(s, "")
	s = reImage.ReplaceAllString(s, "$1")
	s = reMdLink.ReplaceAllString(s, "$1")
	s = reTriple.ReplaceAllString(s, "**$1**")
	s = reUnderBold.ReplaceAllString(s, "**$1**")
	s = reBullet.ReplaceAllString(s, "$1・")
	s = reStrike.ReplaceAllString(s, "$1")
	// protect balanced bold, drop the other asterisk emphasis
	s = reBold.ReplaceAllString(s, boldMark+"$1"+boldMark)
	s = strings.ReplaceAll(s, "**", "")
	s = reItalic.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, boldMark, "**")
	s = reManyBlanks.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// ForNote makes LLM text safe to embed in a Misskey note: CleanMarkdown,
// then the MFM syntax that acts (mentions, hashtags, functions, tags, search
// boxes) is defused with full-width look-alikes. "**bold**" is kept.
func ForNote(s string) string {
	s = CleanMarkdown(s)
	s = reAt.ReplaceAllString(s, "＠$1")
	s = reHash.ReplaceAllString(s, "＃$1")
	s = strings.ReplaceAll(s, "$[", "＄[")
	s = reMFMTag.ReplaceAllStringFunc(s, func(m string) string { return "＜" + m[1:] })
	s = reSearchQ.ReplaceAllString(s, "$1")
	return s
}

// HTML renders LLM text for a web page: CleanMarkdown, HTML-escaped, with
// "**bold**" as <strong>.
func HTML(s string) string {
	s = html.EscapeString(CleanMarkdown(s))
	return reBold.ReplaceAllString(s, "<strong>$1</strong>")
}
