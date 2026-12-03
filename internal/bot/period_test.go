package bot

import (
	"testing"
	"time"
)

func TestParsePeriod(t *testing.T) {
	h := time.Hour
	cases := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"@sum 3時間分まとめて", 3 * h, true},
		{"@sum まとめ 2日", 48 * h, true},
		{"@sum 12h まとめ", 12 * h, true},
		{"@sum 12hまとめ", 12 * h, true},
		{"@sum summary 2d", 48 * h, true},
		{"@sum 30分", 30 * time.Minute, true},
		{"@sum 90min summary", 90 * time.Minute, true},
		{"@sum 1週間", 7 * 24 * h, true},
		{"@sum ３時間", 3 * h, true}, // full-width digits
		{"@sum １２ｈ", 12 * h, true},
		{"@sum 半日まとめて", 12 * h, true},
		{"@sum まとめ", 0, false},
		{"@sum123 まとめ", 0, false},                            // digits in the bot's name
		{"@sum まとめ https://ex.example/3h", 0, false},         // inside a URL
		{"@sum 3dプリンタの話をまとめて", 0, false},                     // a word, not a period
		{"@sum 2months", 0, false},                           // unit followed by letters
		{"@sum 0時間", 0, false},                               // zero is no period
		{"@sum **6時間**まとめ", 6 * h, true},                     // MFM stripped
		{"@sum@bot.example まとめ 4 hours please", 4 * h, true}, // spaced English
	}
	for _, c := range cases {
		got, ok := ParsePeriod(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ParsePeriod(%q) = %v,%v want %v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}
