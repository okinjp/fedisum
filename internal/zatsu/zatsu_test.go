package zatsu

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

func note(id, author, vis, text string) norm.NormNote {
	return norm.NormNote{ID: id, Author: author, Vis: vis, Text: text}
}

func material() []norm.NormNote {
	return []norm.NormNote{
		note("1", "@alice@example.net", "public", "朝の紅茶がとてもおいしい。窓の外では雨が降っている。今日は本を読む日にしよう。"),
		note("2", "@bob@other.example", "home", "新しい傘を買ったので、雨の日が少し楽しみになった。駅前のパン屋で焼きたてのパンも買った。"),
		note("3", "@carol@example.net", "public", "庭のミントがぐんぐん育っている。摘んでお茶に入れると香りがよい。夕方の空がきれいだった。"),
		note("4", "@dan@other.example", "public", "電車の窓から海が見えた。波の音が聞こえそうなほど近い。次の駅で降りて歩いてみた。"),
	}
}

func TestDeterministic(t *testing.T) {
	a, as := FromNotes(material(), "run-123")
	b, bs := FromNotes(material(), "run-123")
	if a == "" {
		t.Fatal("no 雑まとめ from enough material")
	}
	if a != b || fmt.Sprint(as) != fmt.Sprint(bs) {
		t.Fatalf("not deterministic:\n%s %v\n%s %v", a, as, b, bs)
	}
	if !strings.HasSuffix(a, "。") {
		t.Fatalf("should end with 。: %s", a)
	}
}

// With plenty of material the long text lands near 100 runes and each
// short near 60, three of them.
func TestShapes(t *testing.T) {
	var ns []norm.NormNote
	for i := 0; i < 60; i++ {
		ns = append(ns, note(fmt.Sprint(i), "@u"+fmt.Sprint(i)+"@example.net", "public",
			fmt.Sprintf("今日は%d番目の散歩で、川沿いの風が気持ちよかった。帰りに%d軒目の店で焼きたてのパンを買った。夕方の空がきれいだった。", i, i)))
	}
	long, shorts := FromNotes(ns, "run-shape")
	if n := utf8.RuneCountInString(long); n < 80 || n > 120 {
		t.Errorf("long = %d runes: %s", n, long)
	}
	if len(shorts) != 3 {
		t.Fatalf("shorts = %d, want 3", len(shorts))
	}
	for _, s := range shorts {
		if n := utf8.RuneCountInString(s); n < 40 || n > 80 {
			t.Errorf("short = %d runes: %s", n, s)
		}
	}
}

func TestNoMentionsAuthorsOrURLs(t *testing.T) {
	ns := append(material(),
		note("5", "@erin@example.net", "public", "@alice@example.net それな。詳しくは https://example.net/post を見てね。週末は市場へ行く予定だ。"),
		note("6", "@fred@other.example", "public", "alice のケーキは絶品だった。また食べに行きたい。店は駅の近くにある。"),
	)
	long, shorts := FromNotes(ns, "run-xyz")
	out := long + strings.Join(shorts, "")
	if out == "" {
		t.Fatal("no 雑まとめ")
	}
	for _, bad := range []string{"@", "＠", "http", "example.net", "alice", "erin", "fred"} {
		if strings.Contains(out, bad) {
			t.Fatalf("output contains %q: %s", bad, out)
		}
	}
}

func TestCWNoteContributesNothing(t *testing.T) {
	ns := append(material(),
		norm.NormNote{ID: "7", Author: "@gina@example.net", Vis: "public", HasCW: true,
			CW: "虫の写真", Text: "秘密の本文カブトムシが三匹もいた。これは表に出てはいけない文だ。"})
	long, shorts := FromNotes(ns, "run-cw")
	out := long + strings.Join(shorts, "")
	if strings.Contains(out, "カブトムシ") || strings.Contains(out, "秘密の本文") || strings.Contains(out, "虫の写真") {
		t.Fatalf("CW note leaked: %s", out)
	}
}

func TestFollowersNoteExcluded(t *testing.T) {
	ns := append(material(),
		note("8", "@hana@example.net", "followers", "フォロワーだけの内緒話をする。合言葉はスイカだ。誰にも言わないでね。"))
	long, shorts := FromNotes(ns, "run-fol")
	out := long + strings.Join(shorts, "")
	if strings.Contains(out, "スイカ") || strings.Contains(out, "内緒話") {
		t.Fatalf("followers note leaked: %s", out)
	}
}

func TestTooLittleMaterial(t *testing.T) {
	if out, _ := FromNotes([]norm.NormNote{note("1", "@a@b.example", "public", "短い。")}, "run-1"); out != "" {
		t.Fatalf("want empty, got %q", out)
	}
	if out, _ := FromNotes(nil, "run-1"); out != "" {
		t.Fatalf("want empty, got %q", out)
	}
}

func TestSentences(t *testing.T) {
	got := sentences("朝の紅茶がおいしいです、窓の外は雨。次は本を読む！\n最後の行")
	want := []string{"朝の紅茶がおいしいです、窓の外は雨。", "次は本を読む！", "最後の行"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("sentences = %q, want %q", got, want)
	}
}

// Emoji survive tokenization whole: Unicode clusters (ZWJ, skin tone,
// flag), :shortcode:, and ASCII word runs such as an emoji name left by
// MFM stripping.
func TestTokenizeEmoji(t *testing.T) {
	got := tokenize("プリン🍮と:blobcat:と blobcat と👩‍💻と👍🏽と🇯🇵です。")
	want := []string{"プ", "リ", "ン", "🍮", "と", ":blobcat:", "と", " ", "blobcat", " ", "と", "👩‍💻", "と", "👍🏽", "と", "🇯🇵", "で", "す", "。"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tokenize = %q\nwant     %q", got, want)
	}
}

// MFM function syntax is stripped to its content before training, so
// broken notation never reaches the output, while emoji stay.
func TestStripMFM(t *testing.T) {
	cases := []struct{ in, want string }{
		{"$[sparkle プリン🍮] おいしい", "プリン🍮 おいしい"},
		{"$[x2 $[spin :blobcat:]] かわいい", ":blobcat: かわいい"},
		{"$[fg.color=f0f 色付き]の文字", "色付きの文字"},
		{"<center>中央</center>と<small>小さい</small>", "中央と小さい"},
		{"**太字**と~~取り消し~~", "太字と取り消し"},
	}
	for _, c := range cases {
		if got := stripMFM(c.in); got != c.want {
			t.Errorf("stripMFM(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Material carrying MFM and emoji generates text with the emoji kept and
// no MFM syntax left.
func TestEmojiInOutput(t *testing.T) {
	var ns []norm.NormNote
	for i := 0; i < 30; i++ {
		ns = append(ns, note(fmt.Sprint(i), "@u"+fmt.Sprint(i)+"@example.net", "public",
			fmt.Sprintf("$[sparkle プリン🍮]がおいしい。:blobcat: が窓辺で眠っている。%d杯目の紅茶☕を淹れて本を読む。", i)))
	}
	long, shorts := FromNotes(ns, "run-emoji")
	out := long + strings.Join(shorts, "")
	if out == "" {
		t.Fatal("no 雑まとめ")
	}
	if strings.Contains(out, "$[") || strings.ContainsAny(out, "<>") {
		t.Fatalf("MFM syntax leaked: %s", out)
	}
	if !strings.Contains(out, "🍮") && !strings.Contains(out, ":blobcat:") && !strings.Contains(out, "☕") {
		t.Fatalf("no emoji survived: %s", out)
	}
}
