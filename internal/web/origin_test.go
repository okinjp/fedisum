package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Pages send Referrer-Policy: same-origin (no-referrer makes browsers send
// "Origin: null" on form POSTs); a mismatched Origin is rejected with the
// expected origin in the message; "null" stays rejected.
func TestOriginCheck(t *testing.T) {
	h := secure(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) }), originOf("https://Sum.Example/"))
	do := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/login", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("https://sum.example"); rec.Code != 200 || rec.Header().Get("Referrer-Policy") != "same-origin" {
		t.Errorf("same origin: %d %q", rec.Code, rec.Header().Get("Referrer-Policy"))
	}
	if rec := do(""); rec.Code != 200 {
		t.Errorf("no Origin: %d", rec.Code)
	}
	for _, o := range []string{"null", "http://127.0.0.1:8080", "https://evil.example"} {
		rec := do(o)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `base_url is "https://Sum.Example"`) {
			t.Errorf("%s: %d %s", o, rec.Code, rec.Body.String())
		}
	}
}

// Every page is wrapped in Cloudflare's email_off markers, so acct strings
// (@user@host) are not obfuscated into "[email protected]".
func TestEmailOffMarkers(t *testing.T) {
	e := newWebEnv(t, nil)
	_, ck := e.login("dave")
	body := e.do("GET", "/", nil, nil, ck).Body.String()
	off, at, on := strings.Index(body, "<!--email_off-->"), strings.Index(body, "@dave@"), strings.Index(body, "<!--/email_off-->")
	if off < 0 || at < off || on < at {
		t.Errorf("markers %d %d %d: %s", off, at, on, body)
	}
}
