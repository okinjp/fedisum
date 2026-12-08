package norm

import (
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

func sp(s string) *string { return &s }

func TestDecidePrivacy(t *testing.T) {
	pub := NormNote{ID: "a", Vis: "public", Text: "長めの公開ノートです"}
	cases := []struct {
		vis  string
		pol  Policy
		want string
	}{
		{"public", Policy{}, Included},
		{"home", Policy{IncludeHome: true}, Included},
		{"home", Policy{IncludeHome: false}, ExcludedPrivate}, // include_home=false
		{"followers", Policy{IncludeHome: true}, ExcludedPrivate},
		{"followers", Policy{IncludeFollowers: true}, Included},
		{"specified", Policy{IncludeHome: true, IncludeFollowers: true}, ExcludedPrivate}, // never, even with a local model
		{"", Policy{IncludeHome: true, IncludeFollowers: true}, ExcludedPrivate},
	}
	for _, c := range cases {
		n := pub
		n.Vis = c.vis
		if got := Decide(n, c.pol, false); got != c.want {
			t.Errorf("%s %+v: %q want %q", c.vis, c.pol, got, c.want)
		}
	}
	if Decide(NormNote{Vis: "public", IsBot: true, Text: "長い文章です"}, Policy{}, false) != ExcludedBot {
		t.Error("bot")
	}
	if Decide(pub, Policy{}, true) != ExcludedNoBot {
		t.Error("nobot")
	}
	if Decide(NormNote{Vis: "public", Text: "ok", LowSignal: true}, Policy{}, false) != ExcludedLow {
		t.Error("low")
	}
	if !HasNoBot(sp("静かに #nobot")) || HasNoBot(sp("#nobots")) || HasNoBot(nil) {
		t.Error("HasNoBot")
	}
}

// A CW note gives the LLM its CW label only, never the hidden body.
func TestLineCW(t *testing.T) {
	c := misskey.New("h.example", "")
	n, ok := FromNote(c, misskey.Note{ID: "n1", CreatedAt: time.Now(), UserID: "u", User: misskey.User{Username: "a"},
		CW: sp("ネタバレ注意"), Text: sp("犯人はHIDDENBODYだった"), Visibility: "public"})
	if !ok || !n.HasCW {
		t.Fatal(n)
	}
	l := Line(n)
	if strings.Contains(l, "HIDDENBODY") || !strings.Contains(l, "[CW: ネタバレ注意]") {
		t.Errorf("line leaks CW body: %s", l)
	}
	if n.LowSignal {
		t.Error("CW notes are never low signal")
	}
	n.ThreadText = "should not appear"
	if strings.Contains(Line(n), "should not") {
		t.Error("CW head shows thread text")
	}
}

func TestFromNoteFields(t *testing.T) {
	c := misskey.New("h.example", "")
	long := strings.Repeat("あ", 3500)
	orig := misskey.Note{ID: "o1", CreatedAt: time.Now(), UserID: "u2", User: misskey.User{Username: "b", Host: sp("r.example")}, Text: sp(long),
		Visibility: "home", ReplyID: sp("p0"), Files: []misskey.File{{Comment: sp("猫の写真")}, {Comment: sp("")}},
		Reactions: map[string]int{"a": 2, "b": 3}, RenoteCount: 4}
	rn := misskey.Note{ID: "rn1", CreatedAt: time.Now(), UserID: "u1", User: misskey.User{Username: "a"}, Renote: &orig, Visibility: "public"}
	n, ok := FromNote(c, rn)
	if !ok || n.ID != "o1" || n.Author != "@b@r.example" || len(n.RenotedBy) != 1 || n.RenotedBy[0] != "@a" {
		t.Fatalf("renote fold: %+v", n)
	}
	if n.ReplyID != "p0" || n.FilesAlt != "猫の写真" || n.Reactions != 5 || n.Renotes != 4 || n.Vis != "home" {
		t.Errorf("fields: %+v", n)
	}
	if len([]rune(n.Text)) > MaxTextRunes+1 {
		t.Errorf("caps: text %d", len([]rune(n.Text)))
	}
	if !strings.Contains(Line(n), "[画像: 猫の写真]") || !strings.Contains(Line(n), "R5 RN4") {
		t.Errorf("line: %s", Line(n))
	}
	if _, ok := FromNote(c, misskey.Note{}); ok {
		t.Error("note without id accepted")
	}
	m := Merge(n, NormNote{ID: "o1", RenotedBy: []string{"@c", "@a"}, Text: "x"})
	if len(m.RenotedBy) != 2 {
		t.Errorf("merge: %+v", m)
	}
	if EstimateTokens("abcd") != 2 || EstimateTokens("あい") != 3 {
		t.Errorf("tokens %d %d", EstimateTokens("abcd"), EstimateTokens("あい"))
	}
}

// Reply chains fold into their first note (spec §4): one author keeps the
// plain " / " text; with more authors each reply carries "@author: ".
func TestMergeThreads(t *testing.T) {
	notes := []NormNote{
		{ID: "h", AuthorID: "a", Author: "@a", Vis: "public", Text: "スレッドを始めます", CreatedMs: 1},
		{ID: "c2", AuthorID: "a", Author: "@a", Vis: "public", Text: "その2", ReplyID: "c1", CreatedMs: 3},
		{ID: "c1", AuthorID: "a", Author: "@a", Vis: "public", Text: "その1", ReplyID: "h", CreatedMs: 2},
		{ID: "cf", AuthorID: "a", Author: "@a", Vis: "followers", Text: "フォロワー向けの続き", ReplyID: "h", CreatedMs: 4},
		{ID: "cw", AuthorID: "a", Author: "@a", Vis: "public", Text: "隠した続き", HasCW: true, ReplyID: "h", CreatedMs: 5},
		{ID: "other", AuthorID: "b", Author: "@b", Vis: "public", Text: "他人の返信", ReplyID: "h", CreatedMs: 6},
		{ID: "lowh", AuthorID: "c", Vis: "public", Text: "ok", CreatedMs: 1},
		{ID: "lowc", AuthorID: "c", Vis: "public", Text: "続きの長い説明です", ReplyID: "lowh", CreatedMs: 2},
		{ID: "privh", AuthorID: "d", Vis: "followers", Text: "非公開の先頭", CreatedMs: 1},
		{ID: "pubc", AuthorID: "d", Vis: "public", Text: "公開の返信", ReplyID: "privh", CreatedMs: 2},
	}
	dec := map[string]string{"h": Included, "c1": Included, "c2": Included, "cf": Included, "cw": Included, "other": Included,
		"lowh": ExcludedLow, "lowc": Included, "privh": ExcludedPrivate, "pubc": Included}
	out := MergeThreads(notes, dec)
	h := out[0]
	if h.ThreadText != "スレッドを始めます / @a: その1 / @a: その2 / @a→@a: フォロワー向けの続き / @b→@a: 他人の返信" || !h.ThreadPrivate || !h.NeedsLocal() || h.ThreadCount != 4 {
		t.Errorf("head: %q private=%v", h.ThreadText, h.ThreadPrivate)
	}
	for id, want := range map[string]string{"c1": ExcludedThread, "c2": ExcludedThread, "cf": ExcludedThread, "cw": Included, "other": ExcludedThread,
		"lowh": Included, "lowc": ExcludedThread, "privh": ExcludedPrivate, "pubc": Included} {
		if dec[id] != want {
			t.Errorf("%s: %q want %q", id, dec[id], want)
		}
	}
	if !strings.Contains(Line(h), "その2") {
		t.Errorf("line uses thread text: %s", Line(h))
	}
	// re-running is idempotent
	dec2 := map[string]string{"h": Included, "c1": Included, "c2": Included, "cf": Included, "cw": Included, "other": Included,
		"lowh": ExcludedLow, "lowc": Included, "privh": ExcludedPrivate, "pubc": Included}
	if again := MergeThreads(out, dec2); again[0].ThreadText != h.ThreadText {
		t.Errorf("not idempotent: %q", again[0].ThreadText)
	}
	// cap
	var long []NormNote
	dl := map[string]string{}
	prev := ""
	for i := 0; i < 10; i++ {
		id := string(rune('A' + i))
		long = append(long, NormNote{ID: id, AuthorID: "x", Vis: "public", Text: strings.Repeat("字", 150), ReplyID: prev, CreatedMs: int64(i)})
		dl[id] = Included
		prev = id
	}
	if r := MergeThreads(long, dl); len([]rune(r[0].ThreadText)) != MaxThreadRunes {
		t.Errorf("cap: %d", len([]rune(r[0].ThreadText)))
	}
}

// A long conversation keeps the first and the latest replies around an
// omission marker; a bot (excluded) note in the middle splits the chain.
func TestMergeConversation(t *testing.T) {
	var ns []NormNote
	dec := map[string]string{}
	prev := ""
	for i := 0; i < 12; i++ {
		id := "n" + itoa(i)
		au := []string{"a", "b"}[i%2]
		ns = append(ns, NormNote{ID: id, AuthorID: au, Author: "@" + au, Vis: "public", Text: "発言" + itoa(i), ReplyID: prev, CreatedMs: int64(i)})
		dec[id] = Included
		prev = id
	}
	out := MergeThreads(ns, dec)
	want := "発言0 / @b: 発言1 / @a: 発言2 / @b: 発言3 / (4件省略) / @a: 発言8 / @b: 発言9 / @a: 発言10 / @b: 発言11"
	if out[0].ThreadText != want || out[0].ThreadCount != 11 {
		t.Errorf("got %q (%d)", out[0].ThreadText, out[0].ThreadCount)
	}
	dec2 := map[string]string{}
	for _, n := range ns {
		dec2[n.ID] = Included
	}
	dec2["n5"] = ExcludedBot
	out = MergeThreads(ns, dec2)
	if out[0].ThreadCount != 4 || out[6].ThreadCount != 5 || dec2["n6"] != Included || dec2["n5"] != ExcludedBot {
		t.Errorf("split: %d %d %q", out[0].ThreadCount, out[6].ThreadCount, dec2["n6"])
	}
}

// Image alt goes through the same Strip as the body.
func TestFromNoteAltStrip(t *testing.T) {
	c := misskey.New("h.example", "")
	n, ok := FromNote(c, misskey.Note{ID: "n2", CreatedAt: time.Now(), UserID: "u", User: misskey.User{Username: "a"},
		Text: sp("写真だよ :blobcat@other.example:"), Visibility: "public",
		Files: []misskey.File{{Comment: sp("$[x2 猫] :neko@other.example: https://example.com/cat")}}})
	if !ok {
		t.Fatal(n)
	}
	if n.Text != "写真だよ :blobcat:" {
		t.Errorf("text %q", n.Text)
	}
	if n.FilesAlt != "猫 :neko: <url>" {
		t.Errorf("alt %q", n.FilesAlt)
	}
}

func TestDedupByURI(t *testing.T) {
	notes := []NormNote{
		{ID: "a", URI: "https://h.example/notes/a", Text: "本文", Sources: []string{"htl"}, RenotedBy: []string{"@x"}},
		{ID: "b", Text: "別の投稿", Sources: []string{"htl"}},
		// the same post through the local timeline, under another id
		{ID: "a2", URI: "https://h.example/notes/a", Text: "本文", Sources: []string{"ltl"}, RenotedBy: []string{"@y"}},
		// no URI: same id, another source — a different server's note
		{ID: "b", Text: "同IDの別サーバー", Sources: []string{"acc:other"}},
		// no URI: same id, same source — the same sighting again
		{ID: "b", Text: "別の投稿", Sources: []string{"htl"}},
	}
	kept, idx, merged := DedupByURI(notes, false)
	if merged != 2 || len(kept) != 3 {
		t.Fatalf("kept %d merged %d", len(kept), merged)
	}
	if len(idx) != 3 || idx[0] != 0 || idx[1] != 1 || idx[2] != 3 {
		t.Errorf("keptIdx %v", idx)
	}
	if len(kept[0].Sources) != 2 || kept[0].Sources[0] != "htl" || kept[0].Sources[1] != "ltl" {
		t.Errorf("sources %v", kept[0].Sources)
	}
	if len(kept[0].RenotedBy) != 2 {
		t.Errorf("renotedBy %v", kept[0].RenotedBy)
	}
	if kept[0].ID != "a" || kept[2].Text != "同IDの別サーバー" {
		t.Errorf("kept %+v", kept)
	}
	// same server (both): a URI-less local post seen through home
	// and local is one note, by server-local id
	kept, _, merged = DedupByURI([]NormNote{
		{ID: "x", Text: "ローカルの投稿", Sources: []string{"htl"}},
		{ID: "x", Text: "ローカルの投稿", Sources: []string{"ltl"}},
		{ID: "y", Text: "別の投稿", Sources: []string{"ltl"}},
	}, true)
	if merged != 1 || len(kept) != 2 || len(kept[0].Sources) != 2 {
		t.Errorf("sameServer kept %+v merged %d", kept, merged)
	}
}

// A group whose members read several timelines: a URI-less post
// merges by id within its server (one account's home+local, or
// two accounts on one server) and stays apart across servers.
func TestDedupByURIHosts(t *testing.T) {
	hosts := map[string]string{
		"acc:a:htl": "one.example", "acc:a:ltl": "one.example",
		"acc:b:ltl": "two.example",
	}
	kept, _, merged := DedupByURIHosts([]NormNote{
		{ID: "x", Text: "一台目の投稿", Sources: []string{"acc:a:htl"}},
		{ID: "x", Text: "一台目の投稿", Sources: []string{"acc:a:ltl"}},
		{ID: "x", Text: "二台目の同IDの投稿", Sources: []string{"acc:b:ltl"}},
	}, hosts)
	if merged != 1 || len(kept) != 2 || len(kept[0].Sources) != 2 {
		t.Errorf("kept %+v merged %d", kept, merged)
	}
}
