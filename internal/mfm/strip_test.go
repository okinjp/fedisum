package mfm

import "testing"

func TestStrip(t *testing.T) {
	cases := []struct{ in, want string }{
		{"**太字** と ~~取り消し~~", "太字 と 取り消し"},
		{"$[spin $[x2 🍮]] おいしい", "🍮 おいしい"},
		{"$[fg.color=f0f 色付き]", "色付き"},
		{"見て https://example.com/a?b=1 これ", "見て <url> これ"},
		{"[公式](https://misskey-hub.net) を参照", "公式 を参照"},
		{":blobcat: :neko@misskey.io:", "blobcat neko"},
		{"<small>小さい</small><center>中央</center>", "小さい中央"},
		{"前\n```go\nfmt.Println()\n```\n後", "前\n[code]\n後"},
		{"> 引用\n本文", "引用\n本文"},
		{"`code` です", "code です"},
		{"misskey 検索", "misskey"},
		{"閉じ括弧だけ ] は残る", "閉じ括弧だけ ] は残る"},
	}
	for _, c := range cases {
		if got := Strip(c.in); got != c.want {
			t.Errorf("Strip(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("あいうえお", 3); got != "あいう…" {
		t.Fatal(got)
	}
	if got := Truncate("abc", 3); got != "abc" {
		t.Fatal(got)
	}
}
