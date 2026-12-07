package mastodon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNextMaxID(t *testing.T) {
	cases := map[string]string{
		`<https://m.example/api/v1/timelines/home?limit=40&max_id=123>; rel="next", <https://m.example/api/v1/timelines/home?min_id=456>; rel="prev"`: "123",
		`<https://m.example/api/v1/timelines/home?min_id=456>; rel="prev"`:                                                                            "",
		`<https://m.example/x?max_id=9>; rel=next`:                                                                                                    "9",
		``: "",
	}
	for in, want := range cases {
		if got := NextMaxID(in); got != want {
			t.Errorf("NextMaxID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAPIErrorContext(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		ctype, body string
		want        []string
	}{
		{"empty 500", 500, "text/html", "", []string{"mastodon api 500", "GET /api/v1/timelines/home?limit=40&max_id=123", "(empty body, content-type text/html)"}},
		{"html 500", 500, "text/html", "<html><title>500 Internal Server Error</title></html>", []string{"mastodon api 500", "GET /api/v1/timelines/home", "(body: <html><title>500 Internal Server Error</title></html>)"}},
		{"json 501", 501, "application/json", `{"error":"not implemented"}`, []string{"mastodon api 501", "GET /api/v1/timelines/home", "not implemented"}},
		{"json 404", 404, "application/json", `{"error":"Record not found"}`, []string{"mastodon api 404", "Record not found"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ctype)
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer s.Close()
			cl := New(strings.TrimPrefix(s.URL, "http://"), "tok")
			cl.Scheme = "http"
			_, _, err := cl.Home(context.Background(), "123", 40)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want substring %q", err, want)
				}
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != c.status {
				t.Errorf("err = %v, want APIError %d", err, c.status)
			}
		})
	}
}
