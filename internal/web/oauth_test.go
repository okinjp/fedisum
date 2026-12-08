package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// fakeMastodon is a Mastodon API server's OAuth side: app registration,
// the token endpoint (checking the PKCE verifier), revocation and
// verify_credentials.
type fakeMastodon struct {
	mu          sync.Mutex
	apps        int
	challenge   string // code_challenge seen at /oauth/authorize (set by the test)
	code        string
	tokens      int
	revoked     []string
	invalid     bool // the token endpoint answers invalid_client
	lastScopes  string
	lastVerif   string
	registerErr bool
}

func (f *fakeMastodon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v1/apps":
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if f.registerErr {
			w.WriteHeader(422)
			w.Write([]byte(`{"error":"bad"}`))
			return
		}
		f.apps++
		f.lastScopes = b["scopes"]
		json.NewEncoder(w).Encode(map[string]string{"client_id": "cid", "client_secret": "csecret"})
	case "/oauth/token":
		r.ParseForm()
		if f.invalid {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		v := r.PostForm.Get("code_verifier")
		f.lastVerif = v
		sum := sha256.Sum256([]byte(v))
		if r.PostForm.Get("client_secret") != "csecret" || r.PostForm.Get("code") != f.code ||
			(f.challenge != "" && base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge) {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		f.tokens++
		json.NewEncoder(w).Encode(map[string]string{"access_token": "mtok-" + string(rune('0'+f.tokens)), "token_type": "Bearer"})
	case "/oauth/revoke":
		r.ParseForm()
		f.revoked = append(f.revoked, r.PostForm.Get("token"))
		w.Write([]byte(`{}`))
	case "/api/v1/accounts/verify_credentials":
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer mtok-") {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"The access token is invalid"}`))
			return
		}
		w.Write([]byte(`{"id":"109","username":"okin","acct":"okin","source":{"language":"ja"}}`))
	default:
		w.WriteHeader(404)
		w.Write([]byte(`{"error":"not found"}`))
	}
}

type oauthEnv struct {
	*webEnv
	fm       *fakeMastodon
	mhost    string
	pkce     bool
	notified []string
	nmu      sync.Mutex
}

func newOAuthEnv(t *testing.T, pkce bool) *oauthEnv {
	t.Helper()
	o := &oauthEnv{fm: &fakeMastodon{}, pkce: pkce}
	ms := httptest.NewServer(o.fm)
	t.Cleanup(ms.Close)
	o.mhost = strings.TrimPrefix(ms.URL, "http://")
	e := &webEnv{t: t, ctx: context.Background()}
	e.st, _ = store.Open(filepath.Join(t.TempDir(), "o.db"))
	if err := e.st.Migrate(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.box, _ = secret.New([]byte(strings.Repeat("y", 32)))
	cfg := &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 3, MaxPeriodDays: 7}
	e.s = &Server{Cfg: cfg, Store: e.st, Box: e.box, Log: slog.Default(),
		Detect: func(_ context.Context, host string) (*signin.Result, error) {
			if host != o.mhost {
				return &signin.Result{Host: host}, nil // neither API: unsupported
			}
			base := "http://" + host
			return &signin.Result{Host: host, API: "mastodon", Method: signin.MethodMastodonOAuth, OAuth: &signin.OAuth{
				Source: "metadata", AuthorizationEndpoint: base + "/oauth/authorize", TokenEndpoint: base + "/oauth/token",
				RegistrationEndpoint: base + "/api/v1/apps", RevocationEndpoint: base + "/oauth/revoke", PKCES256: o.pkce}}, nil
		},
		NewMastodon: func(h, tok string) *mastodon.Client { c := mastodon.New(h, tok); c.Scheme = "http"; return c },
		Notify: func(_ context.Context, acc *store.Account, text string) error {
			o.nmu.Lock()
			defer o.nmu.Unlock()
			o.notified = append(o.notified, "@"+acc.Username+"@"+acc.Host+" "+text)
			return nil
		},
	}
	e.h = e.s.Handler()
	o.webEnv = e
	return o
}

// authorize runs POST /login and the server's consent: it returns the
// callback request's query and the cookies the browser holds.
func (o *oauthEnv) authorize(input string, dev *http.Cookie) (url.Values, []*http.Cookie) {
	o.t.Helper()
	rec := o.do("POST", "/login", url.Values{"host": {input}}, map[string]string{"User-Agent": "Mozilla/5.0 (Android 14) Firefox/130.0"}, dev)
	if rec.Code != 303 {
		o.t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc.Host != o.mhost || loc.Path != "/oauth/authorize" {
		o.t.Fatalf("authorize redirect: %s", loc)
	}
	q := loc.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != "cid" || q.Get("redirect_uri") != "https://sum.example/oauth/callback" || q.Get("state") == "" {
		o.t.Fatalf("authorize query: %v", q)
	}
	if strings.Contains(q.Get("scope"), "write") || q.Get("scope") != "read:accounts read:statuses read:notifications read:filters" {
		o.t.Errorf("scope %q", q.Get("scope"))
	}
	if o.pkce != (q.Get("code_challenge") != "") || (o.pkce && q.Get("code_challenge_method") != "S256") {
		o.t.Errorf("pkce %v: %v", o.pkce, q)
	}
	o.fm.mu.Lock()
	o.fm.challenge = q.Get("code_challenge")
	o.fm.code = "code-" + q.Get("state")[:6]
	code := o.fm.code
	o.fm.mu.Unlock()
	return url.Values{"code": {code}, "state": {q.Get("state")}}, rec.Result().Cookies()
}

func (o *oauthEnv) callback(q url.Values, cookies []*http.Cookie, extra ...*http.Cookie) *httptest.ResponseRecorder {
	return o.do("GET", "/oauth/callback?"+q.Encode(), nil, map[string]string{"User-Agent": "Mozilla/5.0 (Android 14) Firefox/130.0"}, append(cookies, extra...)...)
}

func TestOAuthLogin(t *testing.T) {
	for _, pkce := range []bool{true, false} {
		t.Run(map[bool]string{true: "pkce", false: "no-pkce"}[pkce], func(t *testing.T) {
			o := newOAuthEnv(t, pkce)
			q, cookies := o.authorize("@okin@"+o.mhost, nil)
			if c := cookie(o.do("POST", "/login", url.Values{"host": {"@okin@" + o.mhost}}, nil), oauthStateCookie); c == nil || c.Path != "/oauth/callback" || !c.HttpOnly {
				t.Errorf("state cookie: %+v", c)
			}
			// without the state cookie: refused
			if rec := o.callback(q, nil); rec.Code != 400 {
				t.Errorf("callback without cookie: %d", rec.Code)
			}
			rec := o.callback(q, cookies)
			if rec.Code != 303 || rec.Header().Get("Location") != "/?login=1" {
				t.Fatalf("callback: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
			}
			if pkce == (o.fm.lastVerif == "") {
				t.Errorf("code_verifier sent: %q", o.fm.lastVerif)
			}
			sess, dev, hc := cookie(rec, cookieName), cookie(rec, deviceCookie), cookie(rec, hostCookie)
			if sess == nil || dev == nil || dev.MaxAge != deviceDays*86400 || hc == nil || hc.Value != o.mhost {
				t.Fatalf("cookies: %v", rec.Result().Cookies())
			}
			// replaying the callback fails (the state is used once)
			if rec := o.callback(q, cookies); rec.Code != 400 {
				t.Errorf("replay: %d", rec.Code)
			}
			acc, err := o.st.FindAccountByAcct(o.ctx, o.mhost, "okin")
			if err != nil || acc.API != store.APIMastodon || acc.RemoteUserID != "109" {
				t.Fatalf("account: %+v %v", acc, err)
			}
			if tok, _ := o.box.Open(acc.TokenEnc); tok != "mtok-1" {
				t.Errorf("accounts.token_enc holds %q", tok)
			}
			toks, _ := o.st.Tokens(o.ctx, acc.ID)
			if len(toks) != 1 || toks[0].Label != "Firefox / Android" || !toks[0].DeviceID.Valid {
				t.Fatalf("tokens: %+v", toks)
			}
			page := o.do("GET", "/?login=1", nil, nil, sess, dev)
			if !strings.Contains(page.Body.String(), "ログインしました") || !strings.Contains(page.Body.String(), "@okin@"+o.mhost) {
				t.Errorf("after login:\n%s", page.Body)
			}
			if len(o.notified) != 0 {
				t.Errorf("first login must not notify: %v", o.notified)
			}
			// the form remembers the host
			out := o.do("GET", "/", nil, nil, hc)
			if !strings.Contains(out.Body.String(), `value="`+o.mhost+`"`) || !strings.Contains(out.Body.String(), `placeholder="@user@host"`) {
				t.Errorf("initial value:\n%s", out.Body)
			}
			if o.fm.apps != 1 {
				t.Errorf("registered %d times", o.fm.apps)
			}

			// same device again: the token rolls, the app is reused, no notice
			q, cookies = o.authorize(o.mhost, dev)
			if rec := o.callback(q, cookies, dev); rec.Code != 303 {
				t.Fatalf("second login: %d", rec.Code)
			}
			toks, _ = o.st.Tokens(o.ctx, acc.ID)
			if len(toks) != 1 || o.fm.apps != 1 {
				t.Errorf("same device: %d tokens, %d apps", len(toks), o.fm.apps)
			}
			revs, _ := o.st.DueRevocations(o.ctx, store.Now()+store.RevokeGrace.Milliseconds()+1000, 10)
			if len(revs) != 1 || revs[0].API != store.APIMastodon {
				t.Errorf("replaced token queued: %+v", revs)
			}

			// another device: a token is added and the bot tells the user
			q, cookies = o.authorize("https://"+o.mhost+"/@okin", nil)
			rec = o.callback(q, cookies)
			if rec.Code != 303 {
				t.Fatalf("other device: %d", rec.Code)
			}
			toks, _ = o.st.Tokens(o.ctx, acc.ID)
			if len(toks) != 2 {
				t.Errorf("%d tokens", len(toks))
			}
			waitFor(t, func() bool { o.nmu.Lock(); defer o.nmu.Unlock(); return len(o.notified) == 1 })
			if n := o.notified[0]; !strings.Contains(n, "新しい端末からログインがありました") || !strings.Contains(n, "Firefox / Android") ||
				!strings.Contains(n, "https://sum.example/sessions") || !strings.HasPrefix(n, "@okin@"+o.mhost) {
				t.Errorf("notice: %s", n)
			}
		})
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		<-timeAfter()
	}
	t.Fatal("timed out")
}

// The login form's errors: input it cannot read (http:// included) and a
// server it cannot sign in to, each with its one message, the input kept.
func TestLoginFormErrors(t *testing.T) {
	o := newOAuthEnv(t, true)
	for _, c := range []struct{ in, msg string }{
		{"@okin", msgUnknownServer},
		{"http://" + o.mhost + "/@okin", msgUnknownServer},
		{"ftp://x.example", msgUnknownServer},
		{"@u@lemmy.example", msgUnsupported},
	} {
		rec := o.do("POST", "/login", url.Values{"host": {c.in}}, nil)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), c.msg) || !strings.Contains(rec.Body.String(), `value="`+strings.ReplaceAll(c.in, "/", "&#x2f;")) && !strings.Contains(rec.Body.String(), `value="`+c.in) {
			t.Errorf("%q: %d\n%s", c.in, rec.Code, rec.Body)
		}
	}
	// detection failing (network, cut off) reads as "cannot tell"
	o.s.Detect = func(context.Context, string) (*signin.Result, error) { return nil, errors.New("dial") }
	if rec := o.do("POST", "/login", url.Values{"host": {"@u@x.example"}}, nil); rec.Code != 400 || !strings.Contains(rec.Body.String(), msgUnknownServer) {
		t.Errorf("network: %d", rec.Code)
	}
	o.s.Detect = func(_ context.Context, h string) (*signin.Result, error) {
		return &signin.Result{Host: h, API: "mastodon", Undetermined: true, Reason: "rate_limited"}, nil
	}
	if rec := o.do("POST", "/login", url.Values{"host": {"@u@x.example"}}, nil); rec.Code != 400 || !strings.Contains(rec.Body.String(), msgUnknownServer) {
		t.Errorf("undetermined: %d", rec.Code)
	}
}

// The server's refusal and a forgotten registration send the browser back
// to the form with a message; invalid_client drops the registration so the
// next login registers again.
func TestOAuthCallbackErrors(t *testing.T) {
	o := newOAuthEnv(t, true)
	q, cookies := o.authorize("@okin@"+o.mhost, nil)
	rec := o.callback(url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}, cookies)
	if loc := rec.Header().Get("Location"); rec.Code != 303 || !strings.Contains(loc, "login_error=denied") {
		t.Fatalf("denied: %d %s", rec.Code, loc)
	}
	page := o.do("GET", rec.Header().Get("Location"), nil, nil)
	if !strings.Contains(page.Body.String(), loginErrors["denied"]) || !strings.Contains(page.Body.String(), `value="`+o.mhost+`"`) {
		t.Errorf("denied page:\n%s", page.Body)
	}
	q, cookies = o.authorize("@okin@"+o.mhost, nil)
	o.fm.invalid = true
	rec = o.callback(q, cookies)
	if loc := rec.Header().Get("Location"); rec.Code != 303 || !strings.Contains(loc, "login_error=reregist") {
		t.Fatalf("invalid_client: %d %s", rec.Code, loc)
	}
	if _, err := o.st.OAuthAppOf(o.ctx, o.mhost); !errors.Is(err, store.ErrNotFound) {
		t.Error("registration kept after invalid_client")
	}
	o.fm.invalid = false
	o.authorize("@okin@"+o.mhost, nil)
	if o.fm.apps != 2 {
		t.Errorf("registered %d times", o.fm.apps)
	}
	// a failed registration: the server is not supported for now
	o.st.DeleteOAuthApp(o.ctx, o.mhost)
	o.fm.registerErr = true
	if rec := o.do("POST", "/login", url.Values{"host": {"@okin@" + o.mhost}}, nil); rec.Code != 400 || !strings.Contains(rec.Body.String(), msgUnsupported) {
		t.Errorf("registration refused: %d", rec.Code)
	}
}

// /sessions lists the devices; ending another device revokes its token,
// the last one is kept; logging out ends this device the same way.
func TestSessionsPage(t *testing.T) {
	o := newOAuthEnv(t, true)
	q, cookies := o.authorize("@okin@"+o.mhost, nil)
	rec := o.callback(q, cookies)
	sessA, devA := cookie(rec, cookieName), cookie(rec, deviceCookie)
	q, cookies = o.authorize("@okin@"+o.mhost, nil)
	rec = o.callback(q, cookies)
	sessB, devB := cookie(rec, cookieName), cookie(rec, deviceCookie)
	acc, _ := o.st.FindAccountByAcct(o.ctx, o.mhost, "okin")

	page := o.do("GET", "/sessions", nil, nil, sessA, devA)
	body := page.Body.String()
	if page.Code != 200 || strings.Count(body, `action="/sessions/end"`) != 2 || !strings.Contains(body, "この端末") || !strings.Contains(body, "この端末を終了") {
		t.Fatalf("sessions page: %d\n%s", page.Code, body)
	}
	if rec := o.do("GET", "/sessions", nil, nil); rec.Code != 303 {
		t.Errorf("anonymous: %d", rec.Code)
	}
	tokB, _ := o.st.SessionToken(o.ctx, mustVerify(t, o, sessB))
	csrfA := o.s.Box.Sign("unregister:" + mustVerify(t, o, sessA))
	if rec := o.do("POST", "/sessions/end", url.Values{"id": {tokB}, "csrf": {"bad"}}, nil, sessA, devA); rec.Code != 403 {
		t.Errorf("bad csrf: %d", rec.Code)
	}
	rec = o.do("POST", "/sessions/end", url.Values{"id": {tokB}, "csrf": {csrfA}}, nil, sessA, devA)
	if rec.Code != 303 || rec.Header().Get("Location") != "/sessions?ended=revoked" {
		t.Fatalf("end B: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := o.do("GET", "/", nil, nil, sessB, devB); strings.Contains(rec.Body.String(), "でログイン中") {
		t.Error("B still logged in")
	}
	if revs, _ := o.st.DueRevocations(o.ctx, store.Now(), 10); len(revs) != 1 {
		t.Errorf("B's token not queued: %+v", revs)
	}
	// only A left: the page says it is kept
	body = o.do("GET", "/sessions", nil, nil, sessA, devA).Body.String()
	if !strings.Contains(body, "残りが 1 つなので") || !strings.Contains(body, "ログアウト") {
		t.Errorf("last one:\n%s", body)
	}
	rec = o.do("POST", "/logout", url.Values{}, nil, sessA, devA)
	if rec.Code != 303 {
		t.Fatal(rec.Code)
	}
	toks, _ := o.st.Tokens(o.ctx, acc.ID)
	if len(toks) != 1 || !toks[0].Ended {
		t.Errorf("the last token must stay, ended: %+v", toks)
	}
	if revs, _ := o.st.DueRevocations(o.ctx, store.Now(), 10); len(revs) != 1 {
		t.Errorf("the last token must not be revoked: %+v", revs)
	}
}

func mustVerify(t *testing.T, o *oauthEnv, c *http.Cookie) string {
	t.Helper()
	v, ok := o.box.Verify(c.Value)
	if !ok {
		t.Fatal("cookie")
	}
	return v
}

func TestDeviceLabelAndScopes(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Version/17.0 Mobile/15E148 Safari/604.1": "Safari / iOS",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0 Safari/537.36 Edg/130.0":                   "Edge / Windows",
		"Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 Firefox/130.0":                                              "Firefox / Linux",
		"curl/8": "",
	} {
		if got := deviceLabel(ua); got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
	}
	if s := scopesFor(&signin.OAuth{Scopes: []string{"read", "write"}}, false); s != "read" {
		t.Errorf("coarse server: %q", s)
	}
	if s := scopesFor(&signin.OAuth{Scopes: []string{"read", "read:accounts", "read:statuses", "read:notifications", "read:filters"}}, false); s != "read:accounts read:statuses read:notifications read:filters" {
		t.Errorf("granular server: %q", s)
	}
	if s := scopesFor(&signin.OAuth{}, false); s != "read:accounts read:statuses read:notifications read:filters" {
		t.Errorf("no list: %q", s)
	}
	// the group login adds read:mutes; a coarse server's "read" covers it
	if s := scopesFor(&signin.OAuth{}, true); s != "read:accounts read:statuses read:notifications read:filters read:mutes" {
		t.Errorf("group no list: %q", s)
	}
	if s := scopesFor(&signin.OAuth{Scopes: []string{"read", "write"}}, true); s != "read" {
		t.Errorf("group coarse server: %q", s)
	}
}
