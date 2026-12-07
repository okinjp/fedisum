package mfm

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExcerpt(t *testing.T) {
	long := strings.Repeat("あ", 300)
	for _, c := range []struct {
		name, text, cw string
		hasCW          bool
		n              int
		want           string
	}{
		{"short", "こんにちは", "", false, 40, "こんにちは"},
		{"cut", long, "", false, 40, strings.Repeat("あ", 40) + "…"},
		{"exact", strings.Repeat("a", 40), "", false, 40, strings.Repeat("a", 40)},
		{"lines and spaces", "一行目\n\n二行目　 三行目\t四", "", false, 40, "一行目 二行目 三行目 四"},
		{"mfm", "$[x2 **大きい**] <center>中央</center> :blobcat: https://example.com/a", "", false, 40, "大きい 中央 :blobcat: <url>"},
		{"mention hashtag fn", "@alice@example.com #tag $[x2", "", false, 40, "＠alice＠example.com ＃tag ＄[x2"},
		{"cw text", "本文の秘密", "ネタバレ注意", true, 40, "ネタバレ注意"},
		{"cw empty", "本文の秘密", "", true, 40, CWPlaceholder},
		{"cw spaces only", "本文の秘密", "  \n ", true, 40, CWPlaceholder},
		{"cw cut", "本文", strings.Repeat("注", 60), true, 10, strings.Repeat("注", 10) + "…"},
		{"empty", "", "", false, 40, ""},
		{"n zero", "abc", "", false, 0, ""},
	} {
		got := Excerpt(c.text, c.cw, c.hasCW, c.n)
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if c.hasCW && strings.Contains(got, "本文") {
			t.Errorf("%s: CW body leaked: %q", c.name, got)
		}
		if utf8.RuneCountInString(got) > c.n+1 && got != CWPlaceholder {
			t.Errorf("%s: %d runes > %d+1", c.name, utf8.RuneCountInString(got), c.n)
		}
		if strings.ContainsAny(got, "@#\n") || strings.Contains(got, "$[") {
			t.Errorf("%s: active syntax left: %q", c.name, got)
		}
	}
	if got := UndefuseExcerpt("＠a ＃b ＄[c"); got != "@a #b $[c" {
		t.Errorf("undefuse: %q", got)
	}
}
