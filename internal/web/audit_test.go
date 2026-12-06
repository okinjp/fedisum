package web

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

type webEnv struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	box     *secret.Box
	s       *Server
	h       http.Handler
	us      *userServer
	host    string
	session string
}

func newWebEnv(t *testing.T, cfg *config.Config) *webEnv {
	t.Helper()
	e := &webEnv{t: t, ctx: context.Background()}
	e.us = &userServer{token: "tok", username: "dave", calls: map[string]int{}}
	mk := httptest.NewServer(e.us)
	t.Cleanup(mk.Close)
	e.host = strings.TrimPrefix(mk.URL, "http://")
	e.st, _ = store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err := e.st.Migrate(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.box, _ = secret.New([]byte(strings.Repeat("x", 32)))
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.BaseURL, cfg.AppName = "https://sum.example", "fedisum"
	if cfg.RunsPerDay == 0 {
		cfg.RunsPerDay = 3
	}
	cfg.MaxPeriodDays = 7
	e.s = &Server{Cfg: cfg, Store: e.st, Box: e.box, Log: slog.Default(),
		Detect:    detectAs(signin.MethodMiAuth),
		NewClient: func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c },
		MiAuthURL: func(h, session string) string { e.session = session; return "https://" + h + "/miauth/" + session },
	}
	e.h = e.s.Handler()
	return e
}

// login registers user directly and returns a session cookie.
func (e *webEnv) login(user string) (*store.Account, *http.Cookie) {
	e.t.Helper()
	enc, _ := e.box.Seal("tok")
	id, err := e.st.UpsertAccount(e.ctx, store.Account{ID: "acc-" + user, Host: e.host, RemoteUserID: "id-" + user, Username: user, TokenEnc: enc})
	if err != nil {
		e.t.Fatal(err)
	}
	sid := "sess-" + user
	if err := e.st.CreateWebSession(e.ctx, sid, id, time.Hour); err != nil {
		e.t.Fatal(err)
	}
	a, _ := e.st.GetAccount(e.ctx, id)
	return a, &http.Cookie{Name: cookieName, Value: e.box.Sign(sid)}
}

func (e *webEnv) do(method, path string, form url.Values, hdr map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *webEnv) finishedRun(id, owner, pid string, res pipeline.Result) {
	e.t.Helper()
	if err := e.st.CreateRun(e.ctx, store.Run{ID: id, AccountID: owner, OwnerKey: owner}); err != nil {
		e.t.Fatal(err)
	}
	rj, _ := json.Marshal(res)
	if err := e.st.Finish(e.ctx, id, pid, "{}", string(rj)); err != nil {
		e.t.Fatal(err)
	}
}

func TestRunPagesAuthorization(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	_, ec := e.login("eve")
	e.finishedRun("r1", dave.ID, "pub1", pipeline.Result{Headline: "h"})
	if rec := e.do("GET", "/run/r1", nil, nil, ec); rec.Code != 404 {
		t.Errorf("other's run: %d", rec.Code)
	}
	if rec := e.do("GET", "/run/r1", nil, nil); rec.Code != 404 {
		t.Errorf("anonymous: %d", rec.Code)
	}
	if rec := e.do("GET", "/run/r1", nil, nil, dc); rec.Code != 303 || rec.Header().Get("Location") != "/s/pub1" {
		t.Errorf("finished run should redirect to its page: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "r2", AccountID: dave.ID, OwnerKey: "x"})
	_, _ = e.st.Fail(e.ctx, "r2", "map chunk: llm: x: http 500", store.Now(), 1)
	rec := e.do("GET", "/run/r2", nil, nil, dc)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "http 500") || !strings.Contains(rec.Body.String(), "作れませんでした") || strings.Contains(rec.Body.String(), "refresh") {
		t.Errorf("failed run page:\n%s", rec.Body)
	}
}

func TestStartRunRules(t *testing.T) {
	e := newWebEnv(t, &config.Config{RunsPerDay: 1})
	if rec := e.do("POST", "/run", url.Values{}, nil); rec.Code != 303 || rec.Header().Get("Location") != "/" {
		t.Errorf("anonymous run: %d", rec.Code)
	}
	dave, dc := e.login("dave")
	rec := e.do("POST", "/run", url.Values{}, nil, dc)
	if rec.Code != 303 {
		t.Fatalf("run: %d", rec.Code)
	}
	again := e.do("POST", "/run", url.Values{}, nil, dc)
	if again.Header().Get("Location") != rec.Header().Get("Location") {
		t.Errorf("an unfinished run must be reused: %s vs %s", again.Header().Get("Location"), rec.Header().Get("Location"))
	}
	r, _ := e.st.ActiveRun(e.ctx, dave.ID)
	_ = e.st.Advance(e.ctx, r.ID, store.StateDone, nil, 0)
	rec = e.do("POST", "/run", url.Values{}, nil, dc)
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "次は") {
		t.Errorf("limit: %d %s", rec.Code, rec.Body)
	}
	e.s.Cfg.AllowedHosts = []string{"only.example"}
	if rec := e.do("POST", "/run", url.Values{}, nil, dc); rec.Code != 403 {
		t.Errorf("host no longer allowed: %d", rec.Code)
	}
	if rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil); rec.Code != 400 {
		t.Errorf("login from a disallowed host: %d", rec.Code)
	}
	e.s.Cfg.AllowedHosts = []string{strings.ToUpper(e.host)}
	if rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil); rec.Code != 303 {
		t.Errorf("allowed_hosts must compare case-insensitively: %d", rec.Code)
	}
}

func TestSessionLifecycle(t *testing.T) {
	e := newWebEnv(t, nil)
	_, dc := e.login("dave")
	if rec := e.do("GET", "/?next=/s/abc", nil, nil, dc); rec.Code != 303 || rec.Header().Get("Location") != "/s/abc" {
		t.Errorf("logged in + next: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := e.do("GET", "/?next=//evil.example", nil, nil, dc); rec.Code != 200 {
		t.Errorf("bad next must not redirect: %d", rec.Code)
	}
	if rec := e.do("GET", "/", nil, nil, dc); !strings.Contains(rec.Body.String(), "でログイン中") {
		t.Error("index should show the login")
	}
	rec := e.do("POST", "/logout", url.Values{}, nil, dc)
	if rec.Code != 303 {
		t.Fatalf("logout: %d", rec.Code)
	}
	// the old cookie no longer works (revoked on the server)
	if rec := e.do("GET", "/", nil, nil, dc); strings.Contains(rec.Body.String(), "でログイン中") {
		t.Error("session still valid after logout")
	}
	// an expired session does not log in; a forged cookie neither
	_, _ = e.st.DB.Exec(`INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES('old','acc-dave',1,2)`)
	if rec := e.do("GET", "/", nil, nil, &http.Cookie{Name: cookieName, Value: e.box.Sign("old")}); strings.Contains(rec.Body.String(), "でログイン中") {
		t.Error("expired session accepted")
	}
	if rec := e.do("GET", "/", nil, nil, &http.Cookie{Name: cookieName, Value: "sess-eve.forged"}); strings.Contains(rec.Body.String(), "でログイン中") {
		t.Error("forged cookie accepted")
	}
	// the cookie lifetime follows session_days
	e.s.Cfg.SessionDays = 2
	e.do("POST", "/login", url.Values{"host": {e.host}}, nil)
	state := &http.Cookie{Name: stateCookie, Value: e.box.Sign(e.session)}
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, state)
	if c := cookie(cb, cookieName); c == nil || c.MaxAge != 2*86400 {
		t.Errorf("session cookie: %+v", c)
	}
}

// Login CSRF: the callback is accepted only with the state cookie of the
// browser that started that MiAuth session; cross-site POSTs are refused.
func TestLoginCSRF(t *testing.T) {
	e := newWebEnv(t, nil)
	rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil)
	state := cookie(rec, stateCookie)
	if state == nil || state.Path != "/callback" || !state.HttpOnly {
		t.Fatalf("state cookie: %+v", state)
	}
	if rec := e.do("GET", "/callback?session="+e.session, nil, nil); rec.Code != 400 {
		t.Errorf("callback without state: %d", rec.Code)
	}
	other := &http.Cookie{Name: stateCookie, Value: e.box.Sign("someone-elses-session")}
	if rec := e.do("GET", "/callback?session="+e.session, nil, nil, other); rec.Code != 400 {
		t.Errorf("callback with another session's state: %d", rec.Code)
	}
	if rec := e.do("GET", "/callback?session="+e.session, nil, nil, state); rec.Code != 303 {
		t.Errorf("callback with its state: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", "/logout", url.Values{}, map[string]string{"Origin": "https://evil.example"}); rec.Code != 403 {
		t.Errorf("cross-origin POST: %d", rec.Code)
	}
	if rec := e.do("POST", "/run", url.Values{}, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != 403 {
		t.Errorf("cross-site POST: %d", rec.Code)
	}
	if rec := e.do("POST", "/logout", url.Values{}, map[string]string{"Origin": "https://sum.example", "Sec-Fetch-Site": "same-origin"}); rec.Code != 303 {
		t.Errorf("same-origin POST: %d", rec.Code)
	}
	if rec := e.do("GET", "/healthz", nil, nil); rec.Body.String() != "ok" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("healthz / headers")
	}
}

// Every summary needs the owner's login, private or not, legacy or not.
func TestSummaryOwnerOnly(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	_, ec := e.login("eve")
	yes := true
	e.finishedRun("r1", dave.ID, "priv", pipeline.Result{Headline: "FOLLOWERS-SUMMARY", Private: &yes})
	rec := e.do("GET", "/s/priv", nil, nil)
	if rec.Code != 401 || strings.Contains(rec.Body.String(), "FOLLOWERS-SUMMARY") || !strings.Contains(rec.Body.String(), "本人としてログイン") {
		t.Errorf("anonymous: %d\n%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Error("gate must not be cached")
	}
	if rec := e.do("GET", "/s/priv", nil, nil, ec); rec.Code != 403 || strings.Contains(rec.Body.String(), "FOLLOWERS-SUMMARY") {
		t.Errorf("other user: %d", rec.Code)
	}
	if rec := e.do("GET", "/s/priv", nil, nil, dc); rec.Code != 200 || !strings.Contains(rec.Body.String(), "FOLLOWERS-SUMMARY") {
		t.Errorf("owner: %d", rec.Code)
	}
	// legacy result (no flag)
	e.finishedRun("r2", dave.ID, "legacy", pipeline.Result{Headline: "OLD"})
	if rec := e.do("GET", "/s/legacy", nil, nil); rec.Code != 401 || strings.Contains(rec.Body.String(), "OLD") {
		t.Errorf("legacy anonymous: %d", rec.Code)
	}
	if rec := e.do("GET", "/s/legacy", nil, nil, dc); rec.Code != 200 {
		t.Errorf("legacy owner: %d", rec.Code)
	}
	no := false
	e.finishedRun("r3", dave.ID, "pub", pipeline.Result{Headline: "PUBLIC", Private: &no})
	if rec := e.do("GET", "/s/pub", nil, nil); rec.Code != 401 || strings.Contains(rec.Body.String(), "PUBLIC") {
		t.Errorf("public active page anonymous: %d", rec.Code)
	}
	if rec := e.do("GET", "/s/pub", nil, nil, ec); rec.Code != 403 {
		t.Errorf("public active page other user: %d", rec.Code)
	}
	if rec := e.do("GET", "/s/pub", nil, nil, dc); rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("public active page owner: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := e.do("GET", "/s/pub?dl=md", nil, nil); rec.Code != 401 {
		t.Errorf("download anonymous: %d", rec.Code)
	}
	if rec := e.do("GET", "/s/none", nil, nil); rec.Code != 404 {
		t.Errorf("unknown page: %d", rec.Code)
	}
}

// Stored filters are encrypted; a plaintext copy from before is migrated;
// a failed refresh falls back to the stored copy, or 502 without one.
func TestFiltersStorage(t *testing.T) {
	on := true
	e := newWebEnv(t, &config.Config{Bot: &config.BotConfig{Host: "bot.example", Passive: &on}})
	dave, _ := e.login("dave")
	f, err := e.s.filters(e.ctx, dave)
	if err != nil || f == nil {
		t.Fatalf("fetch: %v", err)
	}
	a, _ := e.st.GetAccount(e.ctx, dave.ID)
	if strings.HasPrefix(a.FiltersJSON.String, "{") || strings.Contains(a.FiltersJSON.String, "loud") {
		t.Errorf("filters stored in plaintext: %q", a.FiltersJSON.String)
	}
	// plaintext from an older version: read and re-saved encrypted, fetch time kept
	plain := f.JSON()
	_ = e.st.SetFiltersAt(e.ctx, dave.ID, plain, store.Now())
	a, _ = e.st.GetAccount(e.ctx, dave.ID)
	calls := e.us.calls["/api/mute/list"]
	if _, err := e.s.filters(e.ctx, a); err != nil {
		t.Fatal(err)
	}
	b, _ := e.st.GetAccount(e.ctx, dave.ID)
	if strings.HasPrefix(b.FiltersJSON.String, "{") || b.FiltersMs.Int64 != a.FiltersMs.Int64 || e.us.calls["/api/mute/list"] != calls {
		t.Errorf("migration: %q ms %d→%d calls %d→%d", b.FiltersJSON.String[:10], a.FiltersMs.Int64, b.FiltersMs.Int64, calls, e.us.calls["/api/mute/list"])
	}
	// stale copy + server down: the stored copy is used
	_, _ = e.st.DB.Exec(`UPDATE accounts SET filters_ms=1 WHERE id=?`, dave.ID)
	e.us.token = "down"
	b, _ = e.st.GetAccount(e.ctx, dave.ID)
	down := &failServer{}
	e.s.NewClient = func(h, tok string) *misskey.Client { c := misskey.New(down.host(t), tok); c.Scheme = "http"; return c }
	if _, err := e.s.filters(e.ctx, b); err != nil {
		t.Errorf("stale fallback: %v", err)
	}
	_, _ = e.st.DB.Exec(`UPDATE accounts SET filters_json=NULL WHERE id=?`, dave.ID)
	b, _ = e.st.GetAccount(e.ctx, dave.ID)
	if _, err := e.s.filters(e.ctx, b); err == nil || misskey.IsAuthError(err) {
		t.Errorf("no stored copy: %v", err)
	}
}

// failServer answers 503 to everything.
type failServer struct{ srv *httptest.Server }

func (f *failServer) host(t *testing.T) string {
	if f.srv == nil {
		f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
		t.Cleanup(f.srv.Close)
	}
	return strings.TrimPrefix(f.srv.URL, "http://")
}

func TestErrLabel(t *testing.T) {
	for in, want := range map[string]string{
		"":                                      "",
		"waiting for LLM budget":                "空き",
		"misskey rate limited":                  "混雑",
		"user token rejected by server":         "ログインし直して",
		"bot token rejected by server":          "運営者",
		"following hidden":                      "フォロー一覧",
		"no visible followees":                  "見えるフォロー",
		"map chunk 1: llm: p: http 500 (x) zzz": "一時的なエラー",
	} {
		if got := errLabel(in); !strings.Contains(got, want) || (want == "" && got != "") {
			t.Errorf("%q → %q", in, got)
		}
	}
}
