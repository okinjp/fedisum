package bot

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
)

var (
	rePeriod = regexp.MustCompile(`(?i)(\d{1,4})\s*(時間|日間|日|分間|分|週間|週|hours|hour|hrs|hr|h|days|day|d|minutes|minute|mins|min|m|weeks|week|w)`)
	reURL    = regexp.MustCompile(`https?://\S+`)
	reHalf   = regexp.MustCompile(`半日`)
)

// ParsePeriod reads an explicit period from a mention ("3時間", "2日",
// "12h", "30分", "1週間", "2d", "半日"; full-width digits too). It reports
// false when the text names none. An ASCII unit followed directly by a letter
// or katakana ("3dプリンタ", "2months") is not taken as a period.
func ParsePeriod(text string) (time.Duration, bool) {
	t := fold(mfm.Strip(text))
	t = reMention.ReplaceAllString(t, " ")
	t = reURL.ReplaceAllString(t, " ")
	for _, m := range rePeriod.FindAllStringSubmatchIndex(t, -1) {
		unit := strings.ToLower(t[m[4]:m[5]])
		if isASCII(unit) && m[1] < len(t) && isLetterAfter(t[m[1]:]) {
			continue
		}
		n, err := strconv.Atoi(t[m[2]:m[3]])
		if err != nil || n <= 0 {
			continue
		}
		var u time.Duration
		switch unit {
		case "分", "分間", "minutes", "minute", "mins", "min", "m":
			u = time.Minute
		case "時間", "hours", "hour", "hrs", "hr", "h":
			u = time.Hour
		case "日", "日間", "days", "day", "d":
			u = 24 * time.Hour
		case "週", "週間", "weeks", "week", "w":
			u = 7 * 24 * time.Hour
		}
		return time.Duration(n) * u, true
	}
	if reHalf.MatchString(t) {
		return 12 * time.Hour, true
	}
	return 0, false
}

// stripPeriod removes the period expressions ParsePeriod would read, so
// the command words around them can be matched exactly.
func stripPeriod(t string) string {
	var b strings.Builder
	last := 0
	for _, m := range rePeriod.FindAllStringSubmatchIndex(t, -1) {
		unit := strings.ToLower(t[m[4]:m[5]])
		if isASCII(unit) && m[1] < len(t) && isLetterAfter(t[m[1]:]) {
			continue
		}
		b.WriteString(t[last:m[0]])
		b.WriteString(" ")
		last = m[1]
	}
	b.WriteString(t[last:])
	return reHalf.ReplaceAllString(b.String(), " ")
}

// fold maps full-width ASCII (０-９, ｈ, ｄ ...) to ASCII.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0xFF01 && r <= 0xFF5E {
			return r - 0xFEE0
		}
		return r
	}, s)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// isLetterAfter reports whether rest starts with an ASCII letter or katakana
// (as in "3dプリンタ"), meaning the unit is part of a longer word.
func isLetterAfter(rest string) bool {
	for _, r := range rest {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= 0x30A0 && r <= 0x30FF)
	}
	return false
}
