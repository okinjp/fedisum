package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
)

// The theme is a cookie set by POST /theme (no login, no JavaScript) and
// shows up as <html data-theme>; auto clears the cookie, a bad value is
// refused, and the redirect only goes back to a path on this site.
func TestTheme(t *testing.T) {
	e := newWebEnv(t, &config.Config{})
	page := func(ck *http.Cookie) string { return e.do("GET", "/", nil, nil, ck).Body.String() }
	if b := page(nil); !strings.Contains(b, `<html lang="ja" data-theme="auto">`) || !strings.Contains(b, `action="/theme"`) {
		t.Fatalf("default page: %.300s", b)
	}
	for _, c := range []struct{ t, ref, loc, cookie string }{
		{"dark", "https://example.com/s/abc?x=1", "/s/abc?x=1", "dark"},
		{"light", "", "/", "light"},
		{"auto", "https://example.com//evil.example/", "/", ""},
	} {
		rec := e.do("POST", "/theme", url.Values{"t": {c.t}}, map[string]string{"Referer": c.ref})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != c.loc {
			t.Fatalf("%s: %d %q", c.t, rec.Code, rec.Header().Get("Location"))
		}
		var got *http.Cookie
		for _, k := range rec.Result().Cookies() {
			if k.Name == themeCookie {
				got = k
			}
		}
		if got == nil || got.Value != c.cookie {
			t.Fatalf("%s: cookie %+v", c.t, got)
		}
		if c.cookie != "" && !strings.Contains(page(got), `data-theme="`+c.cookie+`"`) {
			t.Fatalf("%s: not applied", c.t)
		}
	}
	if rec := e.do("POST", "/theme", url.Values{"t": {"x"}}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad theme: %d", rec.Code)
	}
	if b := page(&http.Cookie{Name: themeCookie, Value: `"><script>`}); !strings.Contains(b, `data-theme="auto"`) {
		t.Fatal("cookie value must be whitelisted")
	}
}
