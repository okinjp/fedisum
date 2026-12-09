package web

import (
	"strings"
	"testing"
)

// The summary page meta card is a definition list: summarized count and
// one excluded line (no breakdown), expiry integrated, and no retention
// paragraph. Deletion is a closed details card for the owner.
func TestSummaryMetaAndDeleteUI(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	seedSummary(t, e, a.ID, "r1", exportResult()) // fetched 10, summarized 8

	page := e.do("GET", "/s/p-r1", nil, nil, c).Body.String()
	for _, want := range []string{
		`<dl class="meta">`, `<dt>要約</dt><dd>8 / 10件</dd>`,
		`対象外</dt><dd class="muted">2件 (非公開/短文等)</dd>`,
		`<dt>削除予定</dt>`, `<dt>ダウンロード</dt>`,
		`<details class="card delete"><summary>このまとめを削除</summary>`,
		`<li>元に戻せません</li>`, `<li>1日の実行回数は戻りません</li>`,
		`上記を確認しました`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	for _, gone := range []string{
		"ノートの本文は保存していません", "非公開 0 / bot", "このまとめを削除しますか",
		"実行回数が戻らないことを確認しました",
		// 2026-12-09: the delete card no longer mentions the bot's DMs.
		"bot から届いたダイレクト投稿",
	} {
		if strings.Contains(page, gone) {
			t.Errorf("page still shows %q", gone)
		}
	}
	if strings.Count(page, "1日の実行回数は戻りません") != 1 {
		t.Error("quota note should appear once")
	}
}

// The top page keeps only the compact important-notes list; the repeated
// retention/scope paragraphs are gone (about carries the full text).
func TestIndexImportantNotes(t *testing.T) {
	e := newWebEnv(t, nil)
	_, c := e.login("dave")
	body := e.do("GET", "/", nil, nil, c).Body.String()
	for _, want := range []string{
		`<ul class="muted notes">`,
		"日で削除します。ノートの本文そのものは保存しません",
		"要約するのは公開・ホームのノートだけです。ローカルを選ぶと、フォローしていない同じサーバーの人の公開ノートも対象になります。bot と #nobot のノートは除きます",
		`詳しくは <a href="/about">about</a> へ`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index lacks %s", want)
		}
	}
	for _, gone := range []string{"日保存されます", "各ノートの先頭数十文字", "フォロワー限定・ダイレクトのノートは件数だけ数えます"} {
		if strings.Contains(body, gone) {
			t.Errorf("index still shows %q", gone)
		}
	}
}
