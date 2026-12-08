package mastodon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
)

// Regression (leak audit 2026-12-08): the server's "error" text is cut to
// 200 runes in APIError and OAuthError; the full text (up to MaxDetail)
// is kept for Debug logs only.
func TestHugeErrorTextBounded(t *testing.T) {
	big := strings.Repeat("A", 8<<20)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		if r.URL.Path == "/oauth/token" {
			big = big[:512<<10] // the OAuth endpoints read at most 1 MiB
		}
		w.Write([]byte(`{"error":"` + big + `"}`))
	}))
	defer ts.Close()
	c := New(strings.TrimPrefix(ts.URL, "http://"), "tok")
	c.Scheme = "http"
	_, err := c.VerifyCredentials(context.Background())
	ae, ok := err.(*APIError)
	if !ok {
		t.Fatalf("err %T %v", err, err)
	}
	if n := utf8.RuneCountInString(ae.Msg); n > apierr.MaxSnippet+1 || len(err.Error()) > 1024 {
		t.Errorf("Msg %d runes, error string %d bytes", n, len(err.Error()))
	}
	if d := apierr.DetailOf(err); len(d) == 0 || len(d) > apierr.MaxDetail+len("…") {
		t.Errorf("detail %d bytes", len(d))
	}
	_, err = c.ExchangeCode(context.Background(), ts.URL+"/oauth/token", "cid", "sec", "https://x/cb", "code", "")
	oe, ok := err.(*OAuthError)
	if !ok {
		t.Fatalf("oauth err %T %v", err, err)
	}
	if n := utf8.RuneCountInString(oe.Code); n > apierr.MaxSnippet+1 || len(err.Error()) > 1024 {
		t.Errorf("Code %d runes, error string %d bytes", n, len(err.Error()))
	}
	if d := apierr.DetailOf(err); len(d) == 0 || len(d) > apierr.MaxDetail+len("…") {
		t.Errorf("oauth detail %d bytes", len(d))
	}
}
