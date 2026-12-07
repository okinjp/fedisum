package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// While frozen, pages are readable and changes get the 503 maintenance page.
func TestFrozen(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("x", 32)))
	s := &Server{Cfg: &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 1, MaxPeriodDays: 7}, Store: st, Box: box, Log: slog.Default()}
	h := s.Handler()
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("host=misskey.example&t=dark"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if err := st.SetMaintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/login", "/run", "/unregister", "/daily", "/s/x/delete"} {
		rec := do("POST", p)
		if rec.Code != 503 || !strings.Contains(rec.Body.String(), "メンテナンス中") || rec.Header().Get("Retry-After") == "" {
			t.Errorf("POST %s: %d", p, rec.Code)
		}
	}
	if rec := do("GET", "/callback?session=x"); rec.Code != 503 {
		t.Errorf("callback: %d", rec.Code)
	}
	if rec := do("GET", "/"); rec.Code != 200 {
		t.Errorf("GET /: %d", rec.Code)
	}
	if rec := do("POST", "/theme"); rec.Code != 303 {
		t.Errorf("theme: %d", rec.Code)
	}
	if rec := do("POST", "/logout"); rec.Code != 303 {
		t.Errorf("logout: %d", rec.Code)
	}
	if err := st.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if rec := do("POST", "/login"); rec.Code == 503 {
		t.Error("still 503 after unfreeze")
	}
}

// While frozen every templated page shows the banner under the logo (with
// the administrator's message, URLs linked), and the buttons that change
// data are disabled; theme and logout are not.
func TestFrozenBanner(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	e.finishedRun("r1", dave.ID, "pub1", pipeline.Result{Headline: "h"})
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "r2", AccountID: dave.ID, OwnerKey: "x"})
	_, _ = e.st.Fail(e.ctx, "r2", "x", store.Now(), 1)
	if rec := e.do("GET", "/", nil, nil, dc); strings.Contains(rec.Body.String(), `class="maint"`) || strings.Contains(rec.Body.String(), " disabled") {
		t.Fatalf("banner or disabled before freeze:\n%s", rec.Body)
	}
	_ = e.st.SetKV(e.ctx, store.MaintenanceKey, "1733400000000") // 2024-12-05 21:00 JST
	if err := e.st.SetMaintenanceMessage(e.ctx, "21時ごろ再開。詳細は https://status.example/a?b=1&c=2 を参照"); err != nil {
		t.Fatal(err)
	}
	e.s.maint = maintCache{} // the flag changed under the cache
	pages := []struct {
		name, method, path string
		cookie             *http.Cookie
	}{
		{"top (logged out)", "GET", "/", nil},
		{"top (logged in)", "GET", "/", dc},
		{"summary", "GET", "/s/pub1", dc},
		{"run", "GET", "/run/r2", dc},
		{"maintenance (503)", "POST", "/run", dc},
	}
	h1Banner := regexp.MustCompile(`</h1><div class="maint" role="status"><p class="mh">メンテナンス中\(12/05 21:00 から\)</p>`)
	for _, p := range pages {
		var form url.Values
		if p.method == "POST" {
			form = url.Values{}
		}
		rec := e.do(p.method, p.path, form, nil, p.cookie)
		b := rec.Body.String()
		if !h1Banner.MatchString(b) || strings.Count(b, `class="maint"`) != 1 {
			t.Errorf("%s (%d): no banner under the logo:\n%s", p.name, rec.Code, b)
		}
		if !strings.Contains(b, "サーバー移行のため、まとめの作成・ログイン・設定の変更を止めています。これまでのまとめは読めます。") ||
			!strings.Contains(b, `管理者より: 21時ごろ再開。詳細は <a href="https://status.example/a?b=1&amp;c=2" rel="noopener nofollow">https://status.example/a?b=1&amp;c=2</a> を参照`) {
			t.Errorf("%s: banner text:\n%s", p.name, b)
		}
		for _, btn := range regexp.MustCompile(`<button[^>]*>[^<]*</button>`).FindAllString(b, -1) {
			keep := strings.Contains(btn, "ログアウト") || strings.Contains(btn, "トップ") || strings.Contains(btn, `name="t"`)
			if dis := strings.Contains(btn, " disabled"); dis == keep {
				t.Errorf("%s: %s (disabled=%v)", p.name, btn, dis)
			}
		}
	}
	// the other templated pages: expired summary, gate, unregistered
	_ = e.st.SetKV(e.ctx, store.MaintenanceKey, "1733400000000")
	if rec := e.do("GET", "/s/pub1", nil, nil); !strings.Contains(rec.Body.String(), `class="maint"`) {
		t.Errorf("gate page (%d):\n%s", rec.Code, rec.Body)
	}
	for _, name := range []string{"unregistered.html", "expired.html", "gate.html"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/", nil)
		e.s.renderStatus(rec, req, 200, name, map[string]any{"AppName": "fedisum", "Host": "h", "Days": 7, "Owner": "@a@h", "Active": true, "Next": "/s/x"})
		if !h1Banner.MatchString(rec.Body.String()) {
			t.Errorf("%s: no banner:\n%s", name, rec.Body)
		}
	}

	// GETs reuse the flag for a while; POSTs read it every time
	if err := e.st.SetMaintenance(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	if rec := e.do("GET", "/", nil, nil); !strings.Contains(rec.Body.String(), `class="maint"`) {
		t.Error("GET did not use the cached flag")
	}
	if rec := e.do("POST", "/daily", url.Values{"hour": {"off"}}, nil, dc); rec.Code == 503 {
		t.Error("POST used the cached flag")
	}
	if rec := e.do("GET", "/", nil, nil); strings.Contains(rec.Body.String(), `class="maint"`) {
		t.Error("the POST's fresh read did not refresh the cache")
	}
	e.s.maint.mu.Lock()
	e.s.maint.at = time.Now().Add(-maintCacheTTL)
	e.s.maint.mu.Unlock()
	if rec := e.do("GET", "/", nil, nil); strings.Contains(rec.Body.String(), `class="maint"`) {
		t.Error("banner after unfreeze")
	}
}

// A run start that passed the middleware but meets the flag at its INSERT
// gets the 503 maintenance page, and no run is created.
func TestStartRunFrozenAfterCheck(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	if err := e.st.SetMaintenance(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/run", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(dc)
	rec := httptest.NewRecorder()
	e.s.startRun(rec, req) // the handler alone: the middleware's check is passed
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "メンテナンス中") {
		t.Errorf("frozen start: %d\n%s", rec.Code, rec.Body)
	}
	if r, err := e.st.ActiveRun(e.ctx, dave.ID); err == nil {
		t.Errorf("run created: %+v", r)
	}
}

func TestLinkify(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"no links <b>here</b> & there", "no links &lt;b&gt;here&lt;/b&gt; &amp; there"},
		{"see https://a.example/x.", `see <a href="https://a.example/x" rel="noopener nofollow">https://a.example/x</a>.`},
		{"(http://a.example/p)", `(<a href="http://a.example/p" rel="noopener nofollow">http://a.example/p</a>)`},
		{"https://w.example/A_(b)", `<a href="https://w.example/A_(b)" rel="noopener nofollow">https://w.example/A_(b)</a>`},
		{"「https://a.example/」で、https://b.example/q?x=1!?", `「<a href="https://a.example/" rel="noopener nofollow">https://a.example/</a>」で、<a href="https://b.example/q?x=1" rel="noopener nofollow">https://b.example/q?x=1</a>!?`},
		{"『https://a.example』。", `『<a href="https://a.example" rel="noopener nofollow">https://a.example</a>』。`},
		{"（https://a.example/）", `（<a href="https://a.example/" rel="noopener nofollow">https://a.example/</a>）`},
		{"HTTPS://A.example/", `<a href="HTTPS://A.example/" rel="noopener nofollow">HTTPS://A.example/</a>`},
		// not http(s): text
		{"javascript:alert(1)", "javascript:alert(1)"},
		{"javascript:http://a.example/", "javascript:http://a.example/"},
		{"xhttp://a.example/", "xhttp://a.example/"},
		{"data:text/html,<script>alert(1)</script>", "data:text/html,&lt;script&gt;alert(1)&lt;/script&gt;"},
		{"ftp://a.example/ mailto:a@b.example", "ftp://a.example/ mailto:a@b.example"},
		{"http:// https:///path http://[::1", "http:// https:///path http://[::1"},
		// markup and quotes never get into the link
		{"<script>alert(1)</script>", "&lt;script&gt;alert(1)&lt;/script&gt;"},
		{`https://a.example/"onmouseover="alert(1)`, `<a href="https://a.example/" rel="noopener nofollow">https://a.example/</a>&#34;onmouseover=&#34;alert(1)`},
		{`https://a.example/'onmouseover='alert(1)`, `<a href="https://a.example/" rel="noopener nofollow">https://a.example/</a>&#39;onmouseover=&#39;alert(1)`},
		{"https://a.example/<script>x</script>", `<a href="https://a.example/" rel="noopener nofollow">https://a.example/</a>&lt;script&gt;x&lt;/script&gt;`},
		{"https://a.example/?q=a&b=<c>", `<a href="https://a.example/?q=a&amp;b=" rel="noopener nofollow">https://a.example/?q=a&amp;b=</a>&lt;c&gt;`},
	}
	for _, c := range cases {
		if got := string(linkify(c.in)); got != c.want {
			t.Errorf("linkify(%q)\n got %s\nwant %s", c.in, got, c.want)
		}
	}
	// whatever the input, every href is an http(s) URL and no tag but <a> appears
	href := regexp.MustCompile(`<a href="([^"]*)" rel="noopener nofollow">`)
	for _, in := range []string{
		`https://a.example/"><img src=x onerror=alert(1)>`,
		"https://a.example/\u0000x javascript://a.example/%0Aalert(1)",
		"http://a.example/#\"style=x data:,x vbscript:x",
		"https://x.example/a<svg onload=alert(1)>",
	} {
		out := string(linkify(in))
		for _, m := range href.FindAllStringSubmatch(out, -1) {
			if !strings.HasPrefix(strings.ToLower(m[1]), "http") || strings.ContainsAny(m[1], `"'<> `) {
				t.Errorf("%q: href %q", in, m[1])
			}
		}
		rest := href.ReplaceAllString(out, "")
		rest = strings.ReplaceAll(rest, "</a>", "")
		if strings.ContainsAny(rest, `<>"'`) {
			t.Errorf("%q: unescaped markup: %s", in, out)
		}
	}
}
