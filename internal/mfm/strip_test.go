package mfm

import "testing"

var stripCases = []struct{ in, want string }{
	{"**太字** と ~~取り消し~~", "太字 と 取り消し"},
	{"$[spin $[x2 🍮]] おいしい", "🍮 おいしい"},
	{"$[fg.color=f0f 色付き]", "色付き"},
	{"見て https://example.com/a?b=1 これ", "見て <url> これ"},
	{"[公式](https://misskey-hub.net) を参照", "公式 を参照"},
	{":blobcat: :neko@misskey.io:", ":blobcat: :neko:"},
	{"<small>小さい</small><center>中央</center>", "小さい中央"},
	{"前\n```go\nfmt.Println()\n```\n後", "前\n[code]\n後"},
	{"> 引用\n本文", "引用\n本文"},
	{"`code` です", "code です"},
	{"misskey 検索", "misskey"},
	{"閉じ括弧だけ ] は残る", "閉じ括弧だけ ] は残る"},
	// sup/sub tags
	{"x<sup>2</sup> と H<sub>2</sub>O", "x2 と H2O"},
	// emoji boundaries: times, namespaces and identifiers are not emoji
	{"12:30:45 に集合", "12:30:45 に集合"},
	{"std::move と a:b:c", "std::move と a:b:c"},
	{"かわいい:blobcat:だね", "かわいい:blobcat:だね"},
	{":blobcat:かわいい", ":blobcat:かわいい"},
	{"絵文字 :+1: と :blobcat_wave:", "絵文字 :+1: と :blobcat_wave:"},
	// MFM functions: ordinary brackets inside, broken markup, separators
	{"$[x2 配列[0] です] 後", "配列[0] です 後"},
	{"$[x2 大きい [0] の後", "$[x2 大きい [0] の後"},
	{"$[x2 閉じていない", "$[x2 閉じていない"},
	{"$[x2] 中身なし", "$[x2] 中身なし"},
	{"$[x2\n改行区切り]", "改行区切り"},
	{"$[x2\tタブ区切り]", "タブ区切り"},
	{"$[123 数字の関数名]", "$[123 数字の関数名]"},
	{"$[scale.x=2,y=3 大きい]", "大きい"},
	// literal regions keep their content
	{"<plain>$[x2 そのまま] :blobcat:</plain> 外", "＄[x2 そのまま] :blobcat: 外"},
	{"`__init__` と `:30:`", "__init__ と :30:"},
	{"<plain>閉じていない $[x2 大]", "閉じていない 大"},
	// emphasis only when paired; code/arithmetic look-alikes stay
	{"2**3 は8", "2**3 は8"},
	{"2**3**4", "2**3**4"},
	{"__init__ メソッド", "__init__ メソッド"},
	{"__太字__ と **bold** と ***両方***", "太字 と bold と 両方"},
	{"**閉じていない", "**閉じていない"},
	{"a ** b ** c", "a ** b ** c"},
	// unclosed code fence takes the rest as code
	{"前\n```\ncode のまま", "前\n[code]"},
}

func TestStrip(t *testing.T) {
	for _, c := range stripCases {
		if got := Strip(c.in); got != c.want {
			t.Errorf("Strip(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStripIdempotent(t *testing.T) {
	for _, c := range stripCases {
		once := Strip(c.in)
		if twice := Strip(once); twice != once {
			t.Errorf("Strip not idempotent for %q: %q -> %q", c.in, once, twice)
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
