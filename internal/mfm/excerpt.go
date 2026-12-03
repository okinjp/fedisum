package mfm

import "strings"

// CWPlaceholder is the excerpt of a CW note whose CW text is empty.
const CWPlaceholder = "(CW)"

// Excerpt is what a saved summary keeps of a note's text (spec "保持"): the
// first n characters (runes) of its plain text on one line, never the whole
// note. A note with a content warning keeps the CW text instead of its body
// (CWPlaceholder if the CW is empty). MFM is removed (Strip), line breaks
// and runs of spaces become one space, and what would act if the excerpt
// were ever posted as MFM is defused like ForNote does: "@" → "＠",
// "#" → "＃", "$[" → "＄[" (so a mention, hashtag or MFM function in a note
// cannot reach anyone through fedisum). An excerpt that was cut ends in "…"
// (one more rune than n).
func Excerpt(text, cw string, hasCW bool, n int) string {
	src := text
	if hasCW {
		src = cw
	}
	s := strings.Join(strings.Fields(Strip(src)), " ")
	if hasCW && s == "" {
		return CWPlaceholder
	}
	if n <= 0 {
		return ""
	}
	s = Truncate(s, n)
	return defuseExcerpt.Replace(s)
}

var defuseExcerpt = strings.NewReplacer("@", "＠", "#", "＃", "$[", "＄[")

// UndefuseExcerpt turns the defused characters of an excerpt back, for
// matching it against muted words written with "@" or "#".
func UndefuseExcerpt(s string) string { return undefuseExcerpt.Replace(s) }

var undefuseExcerpt = strings.NewReplacer("＠", "@", "＃", "#", "＄[", "$[")
