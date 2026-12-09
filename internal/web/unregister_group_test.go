package web

import (
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
)

// groupStaysText is what the unregister card, the done page and /about
// add while the group feature is on (spec §16, user decision
// 2026-12-09): the group summaries stay.
const groupStaysText = "参加していたグループのまとめは残ります"

// tokenText is the done page's sentence on the token (user decision
// 2026-12-09), with the service name (app_name) filled in.
const tokenText = "アクセストークンは、fedisum側から取り消します。もし残っている場合は、ご利用のサーバー側で消してください。"

// The sentence shows on the top page's unregister card, the page after
// unregistering and /about only while group_enabled is on (the
// default); with it off the pages read as before.
func TestUnregisterGroupStaysText(t *testing.T) {
	off := false
	for _, c := range []struct {
		name string
		cfg  *config.Config
		want bool
	}{
		{"enabled (default)", nil, true},
		{"disabled", &config.Config{GroupEnabled: &off}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWebEnv(t, c.cfg)
			_, ck := e.login("dave")
			body := e.do("GET", "/", nil, nil, ck).Body.String()
			i := strings.Index(body, "<h2>登録の解除</h2>")
			if i < 0 {
				t.Fatalf("no unregister card: %s", body)
			}
			card := body[i:]
			card = card[:strings.Index(card, "</form>")]
			if got := strings.Contains(card, groupStaysText); got != c.want {
				t.Errorf("unregister card has the sentence: %v, want %v\n%s", got, c.want, card)
			}
			if !strings.Contains(card, "すぐに削除し、あなたのサーバーでもアクセストークンを取り消します。") {
				t.Errorf("unregister card lost its text: %s", card)
			}
			// fedisum deletes no one's posts: neither page talks about the bot's DMs
			if strings.Contains(card, "ダイレクト投稿") {
				t.Errorf("unregister card still mentions the DMs: %s", card)
			}
			if got := strings.Contains(e.do("GET", "/about", nil, nil).Body.String(), groupStaysText); got != c.want {
				t.Errorf("/about has the sentence: %v, want %v", got, c.want)
			}
			rec := e.do("POST", "/unregister", url.Values{"csrf": {csrfOf(t, body)}}, map[string]string{"Origin": "https://sum.example"}, ck)
			done := rec.Body.String()
			if rec.Code != 200 || !strings.Contains(done, "登録を解除し") {
				t.Fatalf("unregister: %d %s", rec.Code, done)
			}
			if !strings.Contains(done, tokenText) || strings.Contains(done, "ダイレクト投稿") {
				t.Errorf("done page text: %s", done)
			}
			if got := strings.Contains(done, groupStaysText); got != c.want {
				t.Errorf("done page has the sentence: %v, want %v\n%s", got, c.want, done)
			}
		})
	}
}
