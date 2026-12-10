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
				"Misskey 系と Mastodon 系のアカウントで使えます", "毎日のまとめ", "読んだかどうかに関わらず毎日届き",
				"「前回以降」の起点は動かしません", "手動の回数にも数えません",
				"preventAiLearning", "まとめは本人だけが見られます",
				"<h2>このサービスについて</h2>", "<h3>役に立つ場面</h3>", "昨夜のホームの話題を短時間で掴みたいとき", "流れに追いつきたいとき", "見落としがちなとき", "ローカルの話題を眺めたいとき", "1つのまとめで見たいとき", "<h2>仕様</h2>", "<h3>対象と回数</h3>", "<th>対象</th>", "<th>期間</th>", "<th>回数</th>", "<h3>まとめ対象とデータの扱い</h3>", "<h3>API</h3>", "<th>エンドポイント</th>"},
			[]string{"運営者", "簡易モード", "<h3>使い方</h3>", "対象のタイムラインを選んで", "(最長", "(グループのまとめ", "（preventAiLearning）", "ローカルタイムラインを選ぶと"}},
		{"bot", &config.Config{Bot: &config.BotConfig{Host: "mi.example"}}, name,
			[]string{"「@fedisum まとめ」"}, []string{"簡易モード"}},
		{"all local, bot not ready", &config.Config{IncludeHome: &no, Bot: &config.BotConfig{Host: "mi.example"}, Providers: []llm.ProviderConfig{{Name: "l", Local: true}}}, func() string { return "" },
			[]string{"公開のノートだけ", "外部のサービスには送りません"}, []string{"mi.example/@", "<h2>bot</h2>"}},
		{"bot off, operator", &config.Config{Bot: &config.BotConfig{Host: "mi.example"}, Web: config.Web{About: config.About{Bot: &no, Operator: "おきん<b>",
			Links: []config.Link{{Name: "Misskey", URL: "https://mi.example/@okin", Description: "連絡はこちら"}}}}}, name,
			[]string{"<h2>運営者</h2>", "<p>おきん&lt;b&gt;</p>", `<a href="https://mi.example/@okin" rel="noopener">Misskey</a> <span class="muted">連絡はこちら</span>`}, []string{"<h2>bot</h2>"}},
		{"custom text", &config.Config{Web: config.Web{About: config.About{Text: []string{"一行目\n二行目 https://x.example/a", "  ", "<script>"}}}}, nil,
			[]string{"<p>一行目<br>二行目 <a href=\"https://x.example/a\" rel=\"noopener nofollow\">https://x.example/a</a></p>", "<p>&lt;script&gt;</p>",
				// Custom text replaces only the first card; the spec
				// section with the mandatory items stays.
				"<h2>このサービスについて</h2>", "<h2>仕様</h2>", "<h3>まとめ対象とデータの扱い</h3>", "外部の AI サービスに送ります", "#nobot", "preventAiLearning"},
			[]string{"<p></p>", "Misskey 系と Mastodon 系"}},
		{"empty text", &config.Config{Web: config.Web{About: config.About{Text: []string{}}}}, nil,
			[]string{"<h2>このサービスについて</h2>", "<h2>仕様</h2>"}, []string{"Misskey 系と Mastodon 系"}},
		{"no training", &config.Config{Providers: []llm.ProviderConfig{{Name: "a", NoTraining: true}, {Name: "b", NoTraining: true}}}, nil,
			[]string{"bot、#nobot設定のユーザーのノートは除外します"},
			// The bot/#nobot exclusion is stated once, and the thinning
			// note is not promised on the summary page (meta notes were
			// removed there except for partial failures).
			[]string{"preventAiLearning", "bot、#nobot設定のユーザーのノートも除外します", "そのことはまとめページに書きます"}},
		{"one provider may train", &config.Config{Providers: []llm.ProviderConfig{{Name: "a", NoTraining: true}, {Name: "b"}}}, nil,
			[]string{"preventAiLearning"}, nil},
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
