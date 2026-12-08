package mdreader

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
)

func client(t *testing.T, h http.HandlerFunc) *mastodon.Client {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := mastodon.New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	return c
}

func st(id, vis, extra string) string {
	return fmt.Sprintf(`{"id":%q,"created_at":%q,"visibility":%q,"content":"<p>本文 %s</p>","uri":"https://m/%s","account":{"id":"a1","username":"u","acct":"u"}%s}`,
		id, time.Now().Format(time.RFC3339), vis, id, id, extra)
}

func TestHomePaging(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/api/v1/timelines/home" || r.URL.Query().Get("limit") != "40" {
			t.Errorf("bad request %s %v", r.URL, r.Header)
		}
		switch r.URL.Query().Get("max_id") {
		case "":
			w.Header().Set("Link", `<http://m/api/v1/timelines/home?limit=40&max_id=9>; rel="next", <http://m/api/v1/timelines/home?limit=40&min_id=11>; rel="prev"`)
			fmt.Fprint(w, "["+st("11", "public", "")+","+st("10", "limited", "")+","+st("9", "public", `,"filtered":[{"filter":{"title":"f","filter_action":"hide"}}]`)+"]")
		case "9":
			fmt.Fprint(w, "["+st("8", "login", "")+"]") // no Link: the end
		}
	})
	r := New(c)
	p, err := r.Timeline(context.Background(), "htl", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Last || p.Next != "9" || len(p.Items) != 3 {
		t.Fatalf("%+v", p)
	}
	if p.Items[0].Note == nil || p.Items[1].Note == nil || p.Items[1].Note.Vis != "limited" || p.Items[2].Note != nil || p.Items[2].CreatedMs == 0 {
		t.Errorf("items %+v %+v %+v", p.Items[0], p.Items[1], p.Items[2])
	}
	p, err = r.Timeline(context.Background(), "htl", "9")
	if err != nil || !p.Last || p.Items[0].Note.Vis != "login" {
		t.Fatalf("%v %+v", err, p)
	}
}

func TestMentionsAndMe(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/notifications":
			if r.URL.Query()["types[]"][0] != "mention" {
				t.Errorf("types: %v", r.URL.Query())
			}
			fmt.Fprintf(w, `[{"id":"n5","type":"mention","created_at":%q,"status":%s}]`, time.Now().Format(time.RFC3339), st("50", "direct", ""))
		case "/api/v1/accounts/verify_credentials":
			fmt.Fprint(w, `{"id":"a1","username":"u","acct":"u","source":{"language":"en"}}`)
		}
	})
	r := New(c)
	p, err := r.Mentions(context.Background(), "")
	if err != nil || !p.Last || p.Items[0].ID != "n5" || p.Items[0].Note.ID != "50" || p.Items[0].Note.Vis != "specified" {
		t.Fatalf("%v %+v", err, p)
	}
	me, err := r.Me(context.Background())
	if err != nil || me.Lang != "en" || me.Username != "u" {
		t.Fatalf("%v %+v", err, me)
	}
}

func TestAuthorsFallback(t *testing.T) {
	batchCalls, oneCalls := 0, 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts":
			batchCalls++
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":"Record not found"}`)
		case r.URL.Path == "/api/v1/accounts/a1":
			oneCalls++
			fmt.Fprint(w, `{"id":"a1","username":"u","acct":"u","note":"<p>#nobot</p>"}`)
		default:
			oneCalls++
			w.WriteHeader(404)
		}
	})
	r := New(c)
	as, err := r.Authors(context.Background(), []string{"a1", "gone"})
	if err != nil || len(as) != 1 || !as[0].NoBot {
		t.Fatalf("%v %+v", err, as)
	}
	if _, err := r.Authors(context.Background(), []string{"a1"}); err != nil || batchCalls != 1 || oneCalls != 3 {
		t.Errorf("batch=%d one=%d (batch endpoint must not be retried)", batchCalls, oneCalls)
	}
}

// Friendica answers 501 for the unimplemented batch endpoint; that
// must fall back to one-by-one lookups just like an old Mastodon 404.
func TestAuthorsFallback501(t *testing.T) {
	batchCalls, oneCalls := 0, 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts":
			batchCalls++
			w.WriteHeader(501)
			fmt.Fprint(w, `{"error":"API endpoint GET api/v1/accounts is not implemented but might be in the future."}`)
		case r.URL.Path == "/api/v1/accounts/a1":
			oneCalls++
			fmt.Fprint(w, `{"id":"a1","username":"u","acct":"u","note":"<p>#nobot</p>"}`)
		default:
			oneCalls++
			w.WriteHeader(404)
		}
	})
	r := New(c)
	as, err := r.Authors(context.Background(), []string{"a1", "gone"})
	if err != nil || len(as) != 1 || !as[0].NoBot {
		t.Fatalf("%v %+v", err, as)
	}
	if _, err := r.Authors(context.Background(), []string{"a1"}); err != nil || batchCalls != 1 || oneCalls != 3 {
		t.Errorf("batch=%d one=%d (batch endpoint must not be retried)", batchCalls, oneCalls)
	}
}

// A 500 is a transient server failure, not a missing endpoint: no
// fallback, the error propagates.
func TestAuthorsNoFallback500(t *testing.T) {
	oneCalls := 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/accounts" {
			oneCalls++
		}
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":"x"}`)
	})
	r := New(c)
	if _, err := r.Authors(context.Background(), []string{"a1"}); err == nil {
		t.Fatal("want error")
	}
	if oneCalls != 0 || r.noBatch {
		t.Errorf("one=%d noBatch=%v (500 must not fall back)", oneCalls, r.noBatch)
	}
}

func TestErrors(t *testing.T) {
	code := 429
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if code == 429 {
			w.Header().Set("X-RateLimit-Reset", time.Now().Add(90*time.Second).UTC().Format(time.RFC3339Nano))
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"error":"x"}`)
	})
	r := New(c)
	_, err := r.Timeline(context.Background(), "htl", "")
	if d, ok := fedi.RetryAfter(err); !ok || d < 80*time.Second || d > 91*time.Second {
		t.Errorf("429: %v %v", d, ok)
	}
	code = 401
	_, err = r.Timeline(context.Background(), "htl", "")
	if !fedi.IsTokenRevoked(err) {
		t.Errorf("401: %v", err)
	}
	code = 403
	_, err = r.Timeline(context.Background(), "htl", "")
	if !fedi.IsAuthError(err) || fedi.IsTokenRevoked(err) {
		t.Errorf("403: %v", err)
	}
}
