package htmltext

import "testing"

func TestText(t *testing.T) {
	cases := map[string]string{
		`<p>hello <a href="https://x/@a" class="u-url mention">@<span>a</span></a></p>`:                                                                                                "hello @a",
		`<p>one<br>two<br />three</p><p>next &amp; &lt;b&gt; &#39;q&#39;</p>`:                                                                                                          "one\ntwo\nthree\n\nnext & <b> 'q'",
		`<p><a href="https://example.com/very/long"><span class="invisible">https://</span><span class="ellipsis">example.com/ve</span><span class="invisible">ry/long</span></a></p>`: "https://example.com/very/long",
		`<p><a href="https://x/tags/nobot" class="mention hashtag">#<span>nobot</span></a></p>`:                                                                                        "#nobot",
		`a < b`: "a < b",
		``:      "",
	}
	for in, want := range cases {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}
