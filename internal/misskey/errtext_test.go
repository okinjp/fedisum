package misskey

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
)

// Regression (leak audit 2026-12-08): an 8 MiB error.message used to
// become an 8 MiB error string (runs.error and a Warn line per attempt).
func TestHugeErrorMessageBounded(t *testing.T) {
	big := strings.Repeat("A", 8<<20)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`{"error":{"code":"` + strings.Repeat("C", 1000) + `","message":"` + big + `"}}`))
	}))
	defer ts.Close()
	c := New(strings.TrimPrefix(ts.URL, "http://"), "tok")
	c.Scheme = "http"
	_, err := c.Me(context.Background())
	ae, ok := err.(*APIError)
	if !ok {
		t.Fatalf("err %T %v", err, err)
	}
	if n := utf8.RuneCountInString(ae.Msg); n > apierr.MaxSnippet+1 {
		t.Errorf("Msg %d runes", n)
	}
	if n := utf8.RuneCountInString(ae.Code); n > apierr.MaxSnippet+1 {
		t.Errorf("Code %d runes", n)
	}
	if n := len(err.Error()); n > 1024 {
		t.Errorf("error string %d bytes", n)
	}
	if d := apierr.DetailOf(err); len(d) == 0 || len(d) > apierr.MaxDetail+len("…") {
		t.Errorf("detail %d bytes", len(d))
	}
	// a short message is kept as is, with no separate detail
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":{"code":"NO_SUCH_USER","message":"No such user."}}`))
	}))
	defer ts2.Close()
	c2 := New(strings.TrimPrefix(ts2.URL, "http://"), "tok")
	c2.Scheme = "http"
	_, err = c2.Me(context.Background())
	if ae, ok := err.(*APIError); !ok || ae.Msg != "No such user." || ae.Code != "NO_SUCH_USER" || ae.Detail != "" {
		t.Errorf("short error: %#v", err)
	}
}
