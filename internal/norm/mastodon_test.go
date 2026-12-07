package norm

import (
	"encoding/json"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
)

func status(t *testing.T, js string) mastodon.Status {
	t.Helper()
	var s mastodon.Status
	if err := json.Unmarshal([]byte(js), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

const acc = `"account":{"id":"7","username":"bob","acct":"bob@other.example","bot":false,"note":"<p>hi</p>"}`

func TestFromStatusBasic(t *testing.T) {
	s := status(t, `{"id":"110","created_at":"2026-12-06T01:02:03.000Z","visibility":"unlisted","spoiler_text":"",
		"content":"<p>今日は<br>晴れ &amp; 暖かい</p>","url":"https://other.example/@bob/110","uri":"https://other.example/users/bob/statuses/110",
		"in_reply_to_id":"100",`+acc+`,"media_attachments":[{"description":"空の写真"},{"description":null}],
		"favourites_count":2,"reblogs_count":1,"replies_count":3,"emoji_reactions":[{"name":"👍","count":4}]}`)
	nn, ok := FromStatus(s)
	if !ok {
		t.Fatal("not ok")
	}
	if nn.ID != "110" || nn.Author != "@bob@other.example" || nn.AuthorID != "7" || nn.Vis != "home" ||
		nn.Text != "今日は\n晴れ & 暖かい" || nn.FilesAlt != "空の写真" || nn.Reactions != 6 || nn.Renotes != 1 ||
		nn.Replies != 3 || nn.ReplyID != "100" || nn.URL != "https://other.example/@bob/110" || nn.HasCW || nn.OnlyRenote {
		t.Errorf("%+v", nn)
	}
}

func TestFromStatusReblogAndCW(t *testing.T) {
	s := status(t, `{"id":"200","created_at":"2026-12-06T01:00:00Z","visibility":"public","content":"",
		"account":{"id":"1","username":"alice","acct":"alice"},
		"reblog":{"id":"150","created_at":"2026-12-05T23:00:00Z","visibility":"public","spoiler_text":"ネタバレ","content":"<p>犯人は…</p>","uri":"https://x/1",`+acc+`}}`)
	nn, ok := FromStatus(s)
	if !ok || nn.ID != "150" || !nn.OnlyRenote || len(nn.RenotedBy) != 1 || nn.RenotedBy[0] != "@alice" ||
		!nn.HasCW || nn.CW != "ネタバレ" || nn.URL != "https://x/1" || nn.AuthorID != "7" {
		t.Errorf("%v %+v", ok, nn)
	}
	if l := Line(nn); l != "[n:150] @bob@other.example RN0 | [CW: ネタバレ]" {
		t.Errorf("line %q", l)
	}
}

func TestFromStatusFilters(t *testing.T) {
	hide := status(t, `{"id":"1","created_at":"2026-12-06T00:00:00Z","visibility":"public","content":"<p>x</p>",`+acc+`,
		"filtered":[{"filter":{"title":"spoilers","filter_action":"hide"}}]}`)
	if _, ok := FromStatus(hide); ok {
		t.Error("hide filter must drop the status")
	}
	warn := status(t, `{"id":"2","created_at":"2026-12-06T00:00:00Z","visibility":"public","content":"<p>本文はたっぷりある</p>",`+acc+`,
		"filtered":[{"filter":{"title":"選挙","filter_action":"warn"}}]}`)
	nn, ok := FromStatus(warn)
	if !ok || !nn.HasCW || nn.CW != "選挙" {
		t.Errorf("warn: %v %+v", ok, nn)
	}
}

func TestMastodonVis(t *testing.T) {
	for in, want := range map[string]string{"public": "public", "unlisted": "home", "public_unlisted": "home",
		"private": "followers", "direct": "specified", "login": "login", "limited": "limited", "mutual": "mutual", "": "unknown"} {
		if got := MastodonVis(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
	p := Policy{IncludeHome: true}
	for _, v := range []string{"limited", "mutual", "unknown", "specified"} {
		if Decide(NormNote{Vis: v, Text: "長い本文です"}, p, false) != ExcludedPrivate {
			t.Errorf("%s must be excluded", v)
		}
	}
	login := NormNote{Vis: "login", Text: "長い本文です"}
	if Decide(login, p, false) != Included || !login.LoginOnly() || login.NeedsLocal() {
		t.Error("login is summarized like home, page needs login, external LLM allowed")
	}
	if Decide(login, Policy{}, false) != ExcludedPrivate {
		t.Error("login follows include_home")
	}
}

func TestHasNoBotHTML(t *testing.T) {
	if !HasNoBotHTML(`<p>静かに <a href="https://x/tags/nobot" class="mention hashtag">#<span>nobot</span></a></p>`) {
		t.Error("hashtag link")
	}
	if HasNoBotHTML(`<p>#nobotany</p>`) {
		t.Error("prefix only")
	}
}

// Mastodon text goes through the same Strip as Misskey text: shortcodes
// keep ":name:" (host dropped), bare URLs become <url>, and CW, filter
// titles and image alt are stripped too.
func TestFromStatusStrip(t *testing.T) {
	s := status(t, `{"id":"300","created_at":"2026-12-06T01:00:00Z","visibility":"public",
		"spoiler_text":"$[x2 ネタバレ] :blobcat@other.example:",
		"content":"<p>見て :blobcat@other.example: https://example.com/a?b=1 $[sparkle きらきら]</p>",`+acc+`,
		"media_attachments":[{"description":"$[x2 猫] :neko@other.example: https://example.com/cat"}]}`)
	nn, ok := FromStatus(s)
	if !ok {
		t.Fatal("not ok")
	}
	if nn.Text != "見て :blobcat: <url> きらきら" {
		t.Errorf("text %q", nn.Text)
	}
	if !nn.HasCW || nn.CW != "ネタバレ :blobcat:" {
		t.Errorf("cw %q", nn.CW)
	}
	if nn.FilesAlt != "猫 :neko: <url>" {
		t.Errorf("alt %q", nn.FilesAlt)
	}
	warn := status(t, `{"id":"301","created_at":"2026-12-06T01:00:00Z","visibility":"public","content":"<p>本文はたっぷりある</p>",`+acc+`,
		"filtered":[{"filter":{"title":"$[x2 選挙] :blobcat@other.example:","filter_action":"warn"}}]}`)
	nn, ok = FromStatus(warn)
	if !ok || !nn.HasCW || nn.CW != "選挙 :blobcat:" {
		t.Errorf("filter title cw: %v %q", ok, nn.CW)
	}
}
