package pipeline

import "testing"

func TestConsolidate(t *testing.T) {
	valid := map[string]bool{"a": true, "b": true, "c": true, "d": true, "e": true, "f": true}
	cands := []mapTopic{
		{Title: "x", NoteIDs: []string{"a", "b"}},
		{Title: "y", NoteIDs: []string{"c"}},
		{Title: "z", NoteIDs: []string{"d"}},
		{Title: "w", NoteIDs: []string{"e", "f"}},
	}
	in := []reduceTopic{
		{Title: "技術・ソフトウェアの議論", From: []int{0}, NoteIDs: []string{"a"}, Importance: 4},
		{Title: "VRChat・ゲーム関連", From: []int{1}, NoteIDs: []string{"c", "zzz"}, Importance: 4},
		{Title: "開発・技術の話題（ソフトウェア・ツール）", From: []int{2}, NoteIDs: []string{"d"}, Importance: 5},
		{Title: "VRChatイベント", From: []int{1}, NoteIDs: []string{"c"}, Importance: 2}, // same source as #2
		{Title: "病院の混雑・待ち時間", From: []int{3}, Importance: 3},                         // no ids: fill from source
		{Title: "幻の話題", From: []int{99}},                                             // nothing valid
	}
	out := consolidate(in, cands, valid)
	if len(out) != 3 {
		for _, o := range out {
			t.Log(o.Title, o.NoteIDs)
		}
		t.Fatalf("got %d topics, want 3", len(out))
	}
	tech := out[0]
	if tech.Importance != 5 || len(tech.NoteIDs) != 3 { // a + b (filled from source 0) + d
		t.Errorf("tech merge: %+v", tech)
	}
	if got := out[1].NoteIDs; len(got) != 1 || got[0] != "c" {
		t.Errorf("vrchat ids: %v", got)
	}
	if got := out[2].NoteIDs; len(got) != 2 {
		t.Errorf("hospital fill: %v", got)
	}
}

func TestSimilarKeepsDistinctTopics(t *testing.T) {
	pairs := [][2]string{
		{"VRChat・ゲーム関連", "経済・投資に関する議論"},
		{"個人情報漏洩の影響と対応", "病院の混雑・待ち時間の苦情"},
		{"デザインシステム・デザイン関連", "イラスト・創作活動の質問とリクエスト"},
	}
	for _, p := range pairs {
		if similar(bigrams(p[0]), bigrams(p[1])) {
			t.Errorf("%s ~ %s should differ", p[0], p[1])
		}
	}
}
