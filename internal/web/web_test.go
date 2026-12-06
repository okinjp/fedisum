package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func TestLoginRunSummary(t *testing.T) {
	ctx := context.Background()
	mk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/check") {
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "token": "tok", "user": map[string]any{"id": "me", "username": "alice"}})
			return
		}
		w.WriteHeader(404)
	}))
	defer mk.Close()
	st, _ := store.Open(filepath.Join(t.TempDir(), "w.db"))
	_ = st.Migrate(ctx)
	box, _ := secret.New([]byte(strings.Repeat("x", 32)))
	cfg := &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 1, MaxPeriodDays: 7}
	var gotSession string
	s := &Server{Cfg: cfg, Store: st, Box: box, Log: slog.Default(),
		Detect:    detectAs(signin.MethodMiAuth),
		NewClient: func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c },
		MiAuthURL: func(host, session string) string {
			gotSession = session
			return "https://" + host + "/miauth/" + session
		},
	}
	h := s.Handler()
	host := strings.TrimPrefix(mk.URL, "http://")

	// cross-site POST is rejected
	req := httptest.NewRequest("POST", "/login", strings.NewReader("host="+host))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("csrf: %d", rec.Code)
	}

	req = httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"host": {host}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 303 || gotSession == "" {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	state := cookieOf(rec, stateCookie)
	// the fake only answers /api/miauth/sess/... paths generically
	rec = httptest.NewRecorder()
	creq := httptest.NewRequest("GET", "/callback?session="+gotSession, nil)
	creq.AddCookie(state)
	h.ServeHTTP(rec, creq)
	if rec.Code != 303 {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	cookie := cookieOf(rec, cookieName)
	if rec = httptest.NewRecorder(); true {
		creq := httptest.NewRequest("GET", "/callback?session="+gotSession, nil)
		creq.AddCookie(state)
		h.ServeHTTP(rec, creq)
		if rec.Code != 400 {
			t.Fatalf("session replay must fail: %d", rec.Code)
		}
	}

	req = httptest.NewRequest("POST", "/run", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 303 || !strings.HasPrefix(rec.Header().Get("Location"), "/run/") {
		t.Fatalf("run: %d", rec.Code)
	}
	runID := strings.TrimPrefix(rec.Header().Get("Location"), "/run/")

	// status page renders
	req = httptest.NewRequest("GET", "/run/"+runID, nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "queued") {
		t.Fatalf("status: %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("status page must not be cached")
	}

	// summary page renders and escapes
	var res pipeline.Result
	res.Account = "@alice@x"
	res.Headline = "<script>alert(1)</script>"
	res.Topics = []pipeline.Topic{{Title: "T", Summary: "**大事** な `<b>`話", Importance: 3, Notes: []pipeline.NoteRef{{URL: "javascript:alert(1)", Author: "@b"}}}}
	rj, _ := json.Marshal(res)
	if err := st.Finish(ctx, runID, "pub123", "{}", string(rj)); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	sreq := httptest.NewRequest("GET", "/s/pub123", nil)
	sreq.AddCookie(cookie)
	h.ServeHTTP(rec, sreq)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != 200 || strings.Contains(string(body), "<script>alert") || strings.Contains(string(body), "javascript:") {
		t.Fatalf("summary: %d\n%s", rec.Code, body)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("summary page must not be cached")
	}
	// LLM Markdown on the page: bold rendered, the rest plain, still escaped
	if !strings.Contains(string(body), "<strong>大事</strong> な &lt;b&gt;話") {
		t.Errorf("markdown rendering:\n%s", body)
	}
}

func cookieOf(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

func TestLimitsFunc(t *testing.T) {
	s := &Server{Cfg: &config.Config{MaxPeriodDays: 7, RunsPerDay: 3}}
	if got := s.Limits(); got != (pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}) {
		t.Errorf("from Cfg: %+v", got)
	}
	n := 7
	s.LimitsFunc = func() pipeline.Limits { return pipeline.Limits{MaxPeriodDays: n, RunsPerDay: 3} }
	n = 14 // a reload after the server was built is seen on the next call
	if got := s.Limits(); got.MaxPeriodDays != 14 {
		t.Errorf("from LimitsFunc: %+v", got)
	}
}
