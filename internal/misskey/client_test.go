package misskey

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	if d := parseRetryAfter("7"); d != 7*time.Second {
		t.Errorf("seconds: %v", d)
	}
	if d := parseRetryAfter(time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)); d < 80*time.Second || d > 91*time.Second {
		t.Errorf("http-date: %v", d)
	}
	for _, v := range []string{"", "soon", "-3", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)} {
		if d := parseRetryAfter(v); d != 60*time.Second {
			t.Errorf("%q: %v", v, d)
		}
	}
}

func TestMiAuthURL(t *testing.T) {
	u, err := url.Parse(MiAuthURL("misskey.example", "sess/1", "fedisum", "https://i/icon.png", "https://sum/callback", []string{"read:account", "read:mutes"}))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "misskey.example" || u.EscapedPath() != "/miauth/sess%2F1" || q.Get("permission") != "read:account,read:mutes" ||
		q.Get("callback") != "https://sum/callback" || q.Get("name") != "fedisum" || q.Get("icon") != "https://i/icon.png" {
		t.Errorf("url %s", u)
	}
	if u2, _ := url.Parse(MiAuthURL("h", "s", "a", "", "c", nil)); u2.Query().Has("icon") {
		t.Error("empty icon sent")
	}
}

func testClient(h http.HandlerFunc) (*Client, func()) {
	s := httptest.NewServer(h)
	c := New(strings.TrimPrefix(s.URL, "http://"), "tok")
	c.Scheme = "http"
	return c, s.Close
}

func TestMiAuthCheckAndErrors(t *testing.T) {
	c, done := testClient(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ok/check"):
			if r.Header.Get("Authorization") != "" {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "token": "t", "user": map[string]any{"id": "u", "username": "a"}})
		case strings.HasSuffix(r.URL.Path, "/check"):
			json.NewEncoder(w).Encode(map[string]any{"ok": false})
		case r.URL.Path == "/api/i":
			json.NewEncoder(w).Encode(map[string]any{"id": "u", "username": "a", "lang": "en-US"})
		case r.URL.Path == "/api/notes/create":
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "NO_SUCH_REPLY_TARGET", "message": "gone"}})
		case r.URL.Path == "/api/notes/timeline":
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
		default:
			w.WriteHeader(502)
		}
	})
	defer done()
	ctx := context.Background()
	if r, err := c.MiAuthCheck(ctx, "ok"); err != nil || r.Token != "t" {
		t.Fatalf("check ok: %v %+v", err, r)
	}
	if _, err := c.MiAuthCheck(ctx, "denied"); err == nil {
		t.Error("ok:false accepted")
	}
	if me, err := c.Me(ctx); err != nil || me.Lang == nil || *me.Lang != "en-US" {
		t.Errorf("me: %v %+v", err, me)
	}
	_, err := c.NotesCreate(ctx, NoteCreate{Text: "x", ReplyID: "r"})
	if !IsReplyTargetGone(err) || !IsClientError(err) || IsAuthError(err) || SendUnknown(err) {
		t.Errorf("reply gone: %v", err)
	}
	_, err = c.Timeline(ctx, "", 100)
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 3*time.Second || SendUnknown(err) || IsClientError(err) {
		t.Errorf("429: %v", err)
	}
	_, err = c.Mentions(ctx, "", 10)
	if !SendUnknown(err) || IsClientError(err) {
		t.Errorf("502 must be unknown: %v", err)
	}
}

func TestSendUnknown(t *testing.T) {
	if SendUnknown(nil) {
		t.Error("nil")
	}
	if SendUnknown(&APIError{Status: 500}) || SendUnknown(&APIError{Status: 400}) || !SendUnknown(&APIError{Status: 504}) {
		t.Error("api errors")
	}
	if SendUnknown(&net.OpError{Op: "dial", Err: errors.New("refused")}) {
		t.Error("dial error means not sent")
	}
	if SendUnknown(&net.DNSError{Err: "nxdomain"}) {
		t.Error("dns error means not sent")
	}
	if !SendUnknown(&net.OpError{Op: "read", Err: errors.New("reset")}) || !SendUnknown(context.DeadlineExceeded) {
		t.Error("read error / timeout is unknown")
	}
	// a real refused connection
	c := New("127.0.0.1:1", "")
	c.Scheme = "http"
	if _, err := c.NotesCreate(context.Background(), NoteCreate{Text: "x"}); err == nil || SendUnknown(err) {
		t.Errorf("connection refused: %v unknown=%v", err, SendUnknown(err))
	}
}

func TestNormalizeHostAndNoteURL(t *testing.T) {
	if h, err := NormalizeHost(" HTTPS://Misskey.IO/ "); err != nil || h != "misskey.io" {
		t.Errorf("%q %v", h, err)
	}
	if _, err := NormalizeHost("evil/path"); err == nil {
		t.Error("bad host accepted")
	}
	c := New("h.example", "")
	u, uri := "https://u/1", "https://uri/1"
	if c.NoteURL(Note{ID: "1", URL: &u}) != u || c.NoteURL(Note{ID: "1", URI: &uri}) != uri || c.NoteURL(Note{ID: "1"}) != "https://h.example/notes/1" {
		t.Error("note url")
	}
}

// TestPageRequestsAllowPartialFalse: pipeline.lastPage treats a page shorter
// than limit as the last page. That is only true with allowPartial:false
// (Misskey 2026.10.1: with true, FanoutTimelineEndpointService may return a
// partial page from Redis), so every request to an endpoint that takes
// allowPartial must carry allowPartial:false explicitly, and endpoints that
// do not take it (notes/mentions, users/following) get nothing.
func TestPageRequestsAllowPartialFalse(t *testing.T) {
	type call struct {
		path string
		body map[string]any
	}
	var calls []call
	c, done := testClient(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		calls = append(calls, call{r.URL.Path, b})
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	})
	defer done()
	ctx := context.Background()
	steps := []func() error{
		func() error { _, err := c.Timeline(ctx, "", 100); return err },
		func() error { _, err := c.Timeline(ctx, "a0", 100); return err },
		func() error { _, err := c.UserNotes(ctx, "u1", 1, 2, "", 100); return err },
		func() error { _, err := c.UserNotes(ctx, "u1", 1, 2, "a0", 100); return err },
		func() error { _, err := c.LatestNoteBefore(ctx, "u1", "a0"); return err },
		func() error { _, err := c.Mentions(ctx, "", 100); return err },
		func() error { _, err := c.Mentions(ctx, "a0", 100); return err },
		func() error { _, err := c.MentionsSince(ctx, "a0", 30); return err },
		func() error { _, err := c.UsersFollowing(ctx, "u1", "a0", 100); return err },
	}
	for i, f := range steps {
		if err := f(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	takes := map[string]bool{"/api/notes/timeline": true, "/api/users/notes": true}
	if len(calls) != len(steps) {
		t.Fatalf("calls %d", len(calls))
	}
	for _, cl := range calls {
		v, has := cl.body["allowPartial"]
		if takes[cl.path] {
			if !has || v != false {
				t.Errorf("%s %v: allowPartial must be explicitly false", cl.path, cl.body)
			}
		} else if has {
			t.Errorf("%s %v: allowPartial sent to an endpoint that does not take it", cl.path, cl.body)
		}
	}
}

// A 3xx from the API is an error, never followed (the token must not be
// sent on to wherever the redirect points).
func TestRedirectNotFollowed(t *testing.T) {
	followed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			w.Write([]byte(`{}`))
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	c := New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	_, err := c.Me(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 302 || ae.Code != "REDIRECT" {
		t.Errorf("err = %v, want APIError 302 REDIRECT", err)
	}
	if followed {
		t.Error("redirect was followed")
	}
}

// The default https client refuses loopback; allowPrivate lifts it.
func TestSSRFGuard(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"1","username":"dave"}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	if _, err := New(host, "tok").Me(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "non-public") {
		t.Errorf("guarded: err = %v, want non-public refusal", err)
	}
	c := NewAllowPrivate(host, "tok", true)
	c.HTTP = srv.Client() // test CA; guard is what is under test above
	if _, err := c.Me(context.Background()); err != nil {
		t.Errorf("allowPrivate: %v", err)
	}
}

func TestAPIErrorContext(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		ctype, body string
		want        []string
	}{
		{"empty 500", 500, "text/html", "", []string{"misskey api 500", "POST /api/meta", "(empty body, content-type text/html)"}},
		{"html 502", 502, "text/html", "<html>bad gateway</html>", []string{"misskey api 502", "POST /api/meta", "(body: <html>bad gateway</html>)"}},
		{"json 400", 400, "application/json", `{"error":{"code":"INVALID_PARAM","message":"bad"}}`, []string{"misskey api 400 INVALID_PARAM", "POST /api/meta", "bad"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl, done := testClient(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ctype)
				w.WriteHeader(c.status)
				w.Write([]byte(c.body))
			})
			defer done()
			err := cl.post(context.Background(), "/api/meta", nil, nil)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want substring %q", err, want)
				}
			}
		})
	}
}
