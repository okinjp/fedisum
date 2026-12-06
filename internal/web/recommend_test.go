package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

const notestockLink = `<a href="https://notestock.osa-p.net/" rel="noopener">notestock</a>`

// Every page with the common layout (top, /run, /s, the 410 page, the
// login gate, unregistered) ends with the "おすすめのサービス" section
// from web.recommended; an empty list removes the section.
func TestRecommendedFooter(t *testing.T) {
	for _, c := range []struct {
		name string
		rec  []config.Link
		want []string
		not  []string
	}{
		{"default", config.DefaultRecommended(), []string{"おすすめのサービス", notestockLink, "過去の投稿をさかのぼって見られます"}, nil},
		{"custom", []config.Link{{Name: "A&B", URL: "https://a.example/?x=1&y=2"}, {Name: "c", URL: "http://c.example/", Description: "説明<b>"}},
			[]string{`<a href="https://a.example/?x=1&amp;y=2" rel="noopener">A&amp;B</a></li>`, `<a href="http://c.example/" rel="noopener">c</a> <span class="muted">説明&lt;b&gt;</span>`}, []string{"notestock"}},
		{"empty", []config.Link{}, nil, []string{"おすすめのサービス", "notestock"}},
	} {
		yes := true
		e := newWebEnv(t, &config.Config{Web: config.Web{Recommended: c.rec}, Retention: config.Retention{ResultDays: 5}})
		a, ck := e.login("dave")
		e.finishedRun("r1", a.ID, "pub1", pipeline.Result{Version: 2, Headline: "h"})
		_ = e.st.Advance(e.ctx, "r1", store.StateDone, nil, 0)
		e.finishedRun("r2", a.ID, "pub2", pipeline.Result{Version: 2, Headline: "h", Private: &yes})
		_ = e.st.Advance(e.ctx, "r2", store.StateDone, nil, 0)
		_, _ = e.st.DB.Exec(`UPDATE runs SET finished_ms=? WHERE id='r1'`, store.Now()-6*24*3600*1000)
		_ = e.st.CreateRun(e.ctx, store.Run{ID: "run", AccountID: a.ID, OwnerKey: "k"})
		pages := map[string]func() (int, string){
			"top":  func() (int, string) { r := e.do("GET", "/", nil, nil); return r.Code, r.Body.String() },
			"/run": func() (int, string) { r := e.do("GET", "/run/run", nil, nil, ck); return r.Code, r.Body.String() },
			"/s":   func() (int, string) { r := e.do("GET", "/s/pub2", nil, nil, ck); return r.Code, r.Body.String() },
			"gate": func() (int, string) { r := e.do("GET", "/s/pub2", nil, nil); return r.Code, r.Body.String() },
		}
		order := []string{"top", "/run", "/s", "gate", "410", "unregistered"}
		for _, name := range order {
			var code int
			var body string
			switch name {
			case "410":
				if _, err := e.st.Cleanup(e.ctx, store.Retention{Result: 5 * 24 * time.Hour}); err != nil {
					t.Fatal(err)
				}
				r := e.do("GET", "/s/pub1", nil, nil, ck)
				code, body = r.Code, r.Body.String()
				if code != http.StatusGone {
					t.Fatalf("%s: 410 page %d", c.name, code)
				}
			case "unregistered":
				r := e.do("POST", "/unregister", url.Values{"csrf": {e.box.Sign("unregister:sess-dave")}}, map[string]string{"Origin": "https://sum.example"}, ck)
				code, body = r.Code, r.Body.String()
				if code != 200 || !strings.Contains(body, "登録を解除し") {
					t.Fatalf("%s: unregister %d %s", c.name, code, body)
				}
			default:
				code, body = pages[name]()
			}
			if code >= 300 && code != http.StatusGone && code != http.StatusUnauthorized {
				t.Errorf("%s %s: %d", c.name, name, code)
			}
			for _, w := range c.want {
				if !strings.Contains(body, w) {
					t.Errorf("%s %s: lacks %s\n%s", c.name, name, w, body)
				}
			}
			for _, w := range c.not {
				if strings.Contains(body, w) {
					t.Errorf("%s %s: has %s", c.name, name, w)
				}
			}
			if !strings.Contains(body, `<a href="/">fedisum</a>`) || !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
				t.Errorf("%s %s: layout foot missing", c.name, name)
			}
		}
	}
}

// The footer links "fedisum" to the top on every page, and shows "source"
// only when web.source_url is set.
func TestSourceFooter(t *testing.T) {
	for _, src := range []string{"", "https://git.example/a?b=1&c=2"} {
		e := newWebEnv(t, &config.Config{Web: config.Web{SourceURL: src}})
		a, ck := e.login("dave")
		_ = e.st.CreateRun(e.ctx, store.Run{ID: "run", AccountID: a.ID, OwnerKey: "k"})
		for _, path := range []string{"/", "/run/run"} {
			body := e.do("GET", path, nil, nil, ck).Body.String()
			if !strings.Contains(body, `<a href="/">fedisum</a>`) {
				t.Errorf("%q %s: no top link in footer", src, path)
			}
			has := strings.Contains(body, ">source</a>")
			if has != (src != "") {
				t.Errorf("%q %s: source link shown=%v", src, path, has)
			}
			if src != "" && !strings.Contains(body, `<a href="https://git.example/a?b=1&amp;c=2" rel="noopener">source</a>`) {
				t.Errorf("%s: source link not escaped as expected", path)
			}
		}
	}
}

// web.rel_me puts hidden <link rel="me"> into every page's head, also for
// visitors who are not logged in (Misskey fetches the page anonymously).
func TestRelMe(t *testing.T) {
	e := newWebEnv(t, &config.Config{Web: config.Web{RelMe: []string{"https://mi.example/@fedisum"}}})
	body := e.do("GET", "/", nil, nil).Body.String()
	if !strings.Contains(body, `<link rel="me" href="https://mi.example/@fedisum">`) {
		t.Errorf("no rel=me: %s", body[:min(len(body), 600)])
	}
	e2 := newWebEnv(t, nil)
	if strings.Contains(e2.do("GET", "/", nil, nil).Body.String(), `rel="me"`) {
		t.Error("rel=me without config")
	}
}
