package mfm

import "testing"

func TestCleanMarkdown(t *testing.T) {
	cases := []struct{ in, want string }{
		{"**Go 1.27** が出た", "**Go 1.27** が出た"},
		{"# 今日のまとめ\n本文", "今日のまとめ\n本文"},
		{"### 見出し3", "見出し3"},
		{"`fedisum` と ``a`b`` の話", "fedisum と ab の話"}, // no backtick survives
		{"```go\nfmt.Println(1)\n```\n後", "fmt.Println(1)\n後"},
		{"*強調* と _snake_case_ は別", "強調 と _snake_case_ は別"},
		{"***大きい*** と __太字__", "**大きい** と **太字**"},
		{"閉じない **太字", "閉じない 太字"},
		{"- 項目1\n* 項目2\n+ 項目3", "- 項目1\n・項目2\n・項目3"},
		{"> 引用\n本文", "引用\n本文"},
		{"[公式](https://example.com) と ![図](x.png)", "公式 と 図"},
		{"上\n\n---\n\n下", "上\n\n下"},
		{"~~取り消し~~", "取り消し"},
		{"a\n\n\n\nb", "a\n\nb"},
	}
	for _, c := range cases {
		if got := CleanMarkdown(c.in); got != c.want {
			t.Errorf("CleanMarkdown(%q) = %q, want %q", c.in, got, c.want)
		}
		if got := CleanMarkdown(CleanMarkdown(c.in)); got != CleanMarkdown(c.in) {
			t.Errorf("not idempotent for %q: %q", c.in, got)
		}
	}
}

func TestForNote(t *testing.T) {
	cases := []struct{ in, want string }{
		// a mention in a specified note would add that user as a recipient
		{"@alice と @bob@example.com が **新機能** の話", "＠alice と ＠bob＠example.com が **新機能** の話"},
		{"#misskey のタグと # 見出し", "＃misskey のタグと # 見出し"},
		{"$[spin 回る] と <center>中央</center>", "＄[spin 回る] と ＜center>中央＜/center>"},
		{"Misskey 検索", "Misskey検索"},
		{"## 見出し\n`code` と mail@example.com", "見出し\ncode と mail＠example.com"},
		{"3/4 の 50% と :emoji: はそのまま", "3/4 の 50% と :emoji: はそのまま"},
	}
	for _, c := range cases {
		if got := ForNote(c.in); got != c.want {
			t.Errorf("ForNote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHTML(t *testing.T) {
	if got := HTML("**重要** <script> `x` & # 見"); got != "<strong>重要</strong> &lt;script&gt; x &amp; # 見" {
		t.Errorf("HTML: %q", got)
	}
}
