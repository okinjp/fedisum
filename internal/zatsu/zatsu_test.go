package zatsu

import (
	"strings"
	"testing"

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
	a := FromNotes(material(), "run-123")
	b := FromNotes(material(), "run-123")
	if a == "" {
		t.Fatal("no 雑まとめ from enough material")
	}
	if a != b {
		t.Fatalf("not deterministic:\n%s\n%s", a, b)
	}
	if !strings.HasSuffix(a, "。") {
		t.Fatalf("should end with 。: %s", a)
	}
}

func TestNoMentionsAuthorsOrURLs(t *testing.T) {
	ns := append(material(),
		note("5", "@erin@example.net", "public", "@alice@example.net それな。詳しくは https://example.net/post を見てね。週末は市場へ行く予定だ。"),
		note("6", "@fred@other.example", "public", "alice のケーキは絶品だった。また食べに行きたい。店は駅の近くにある。"),
	)
	out := FromNotes(ns, "run-xyz")
	if out == "" {
		t.Fatal("no 雑まとめ")
	}
	for _, bad := range []string{"@", "＠", "http", "example.net", "alice", "erin", "fred"} {
		if strings.Contains(out, bad) {
			t.Fatalf("output contains %q: %s", bad, out)
		}
	}
}

func TestCWNoteContributesLabelOnly(t *testing.T) {
	ns := append(material(),
		norm.NormNote{ID: "7", Author: "@gina@example.net", Vis: "public", HasCW: true,
			CW: "虫の写真", Text: "秘密の本文カブトムシが三匹もいた。これは表に出てはいけない文だ。"})
	out := FromNotes(ns, "run-cw")
	if strings.Contains(out, "カブトムシ") || strings.Contains(out, "秘密の本文") {
		t.Fatalf("CW body leaked: %s", out)
	}
}

func TestFollowersNoteExcluded(t *testing.T) {
	ns := append(material(),
		note("8", "@hana@example.net", "followers", "フォロワーだけの内緒話をする。合言葉はスイカだ。誰にも言わないでね。"))
	out := FromNotes(ns, "run-fol")
	if strings.Contains(out, "スイカ") || strings.Contains(out, "内緒話") {
		t.Fatalf("followers note leaked: %s", out)
	}
}

func TestTooLittleMaterial(t *testing.T) {
	if out := FromNotes([]norm.NormNote{note("1", "@a@b.example", "public", "短い。")}, "run-1"); out != "" {
		t.Fatalf("want empty, got %q", out)
	}
	if out := FromNotes(nil, "run-1"); out != "" {
		t.Fatalf("want empty, got %q", out)
	}
}

func TestSplit(t *testing.T) {
	frags := split("朝の紅茶がおいしいです、窓の外は雨。次は本を読む。")
	if len(frags) < 3 {
		t.Fatalf("too few fragments: %v", frags)
	}
	for _, f := range frags {
		if strings.ContainsAny(f, "、。") {
			t.Fatalf("fragment keeps punctuation: %q", f)
		}
	}
}
