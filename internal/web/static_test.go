package web

import (
	"strings"
	"testing"
)

// The logo and icons are served with their types and a cache header, and the
// CSP allows same-origin images so the pages can show them.
func TestStaticIcons(t *testing.T) {
	e := newWebEnv(t, nil)
	for path, want := range map[string]string{
		"/favicon.ico":          "image/x-icon",
		"/logo.svg":             "image/svg+xml",
		"/apple-touch-icon.png": "image/png",
		"/icon.png":             "image/png",
	} {
		rec := e.do("GET", path, nil, nil)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != want || rec.Body.Len() == 0 {
			t.Errorf("%s: %d %q %d bytes", path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age") {
			t.Errorf("%s: cache %q", path, rec.Header().Get("Cache-Control"))
		}
	}
	rec := e.do("GET", "/", nil, nil)
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "img-src 'self'") {
		t.Errorf("csp: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(rec.Body.String(), `href="/favicon.ico"`) {
		t.Error("layout lacks favicon link")
	}
}
