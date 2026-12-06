package web

import (
	"net/http"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

func aboutBody(t *testing.T, cfg *config.Config, bot func() string) string {
	t.Helper()
	e := newWebEnv(t, cfg)
	e.s.BotUsername = bot
	r := e.do("GET", "/about", nil, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("/about: %d", r.Code)
	}
	return r.Body.String()
}

func TestAboutPage(t *testing.T) {
	no := false
	home := true
	name := func() string { return "fedisum" }
	for _, c := range []struct {
		name string
		cfg  *config.Config
		bot  func() string
		want []string
		not  []string
	}{
		{"default with bot", &config.Config{IncludeHome: &home, Bot: &config.BotConfig{Host: "mi.example"}, Retention: config.Retention{ResultDays: 5},
			Providers: []llm.ProviderConfig{{Name: "m"}}}, name,
			[]string{"公開・ホームのノートだけ", "外部の AI サービスに送ります", "5日で削除", "最長7日", "1日3回", `<a href="https://mi.example/@fedisum" rel="noopener">@fedisum@mi.example</a>`, "「@fedisum まとめ」",
				"フォロー一覧が公開設定の場合だけ", "サーバーが一覧を返しても使いません", "一覧は実行中だけ保存し、終了時に削除します", "まとめは本人だけが見られます"},
			[]string{"運営者"}},
		{"passive off", &config.Config{Bot: &config.BotConfig{Host: "mi.example", Passive: &no}}, name,
			[]string{"「@fedisum まとめ」"}, []string{"簡易モード"}},
		{"all local, bot not ready", &config.Config{IncludeHome: &no, Bot: &config.BotConfig{Host: "mi.example"}, Providers: []llm.ProviderConfig{{Name: "l", Local: true}}}, func() string { return "" },
			[]string{"公開のノートだけ", "外部のサービスには送りません"}, []string{"mi.example/@", "<h2>bot</h2>"}},
		{"bot off, operator", &config.Config{Bot: &config.BotConfig{Host: "mi.example"}, Web: config.Web{About: config.About{Bot: &no, Operator: "おきん<b>",
			Links: []config.Link{{Name: "Misskey", URL: "https://mi.example/@okin", Description: "連絡はこちら"}}}}}, name,
			[]string{"<h2>運営者</h2>", "<p>おきん&lt;b&gt;</p>", `<a href="https://mi.example/@okin" rel="noopener">Misskey</a> <span class="muted">連絡はこちら</span>`}, []string{"<h2>bot</h2>"}},
		{"custom text", &config.Config{Web: config.Web{About: config.About{Text: []string{"一行目\n二行目 https://x.example/a", "  ", "<script>"}}}}, nil,
			[]string{"<p>一行目<br>二行目 <a href=\"https://x.example/a\" rel=\"noopener nofollow\">https://x.example/a</a></p>", "<p>&lt;script&gt;</p>"},
			[]string{"外部の AI", "<p></p>"}},
		{"empty text", &config.Config{Web: config.Web{About: config.About{Text: []string{}}}}, nil, nil, []string{"外部の AI", `<div class="card"><p>`}},
	} {
		body := aboutBody(t, c.cfg, c.bot)
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing %q", c.name, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(body, w) {
				t.Errorf("%s: unexpected %q", c.name, w)
			}
		}
	}
}

// Every page's footer links /about.
func TestFooterAboutLink(t *testing.T) {
	e := newWebEnv(t, nil)
	if b := e.do("GET", "/", nil, nil).Body.String(); !strings.Contains(b, `<a href="/about">about</a>`) {
		t.Fatal("no about link in footer")
	}
}
