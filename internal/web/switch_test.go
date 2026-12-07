package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// switchEnv: alice logged in on device dev-x, bob also has a token on
// the same device (and another on dev-y).
func switchEnv(t *testing.T) (e *webEnv, alice, bob *store.Account, sess, dev *http.Cookie) {
	t.Helper()
	e = newWebEnv(t, nil)
	mk := func(user, host string) *store.Account {
		enc, _ := e.box.Seal("tok-" + user)
		id, err := e.st.UpsertAccount(e.ctx, store.Account{ID: "acc-" + user, Host: host, RemoteUserID: "id-" + user, Username: user, TokenEnc: enc})
		if err != nil {
			t.Fatal(err)
		}
		a, _ := e.st.GetAccount(e.ctx, id)
		if _, _, err := e.st.PutDeviceToken(e.ctx, a, "dev-x", enc, store.TokenHash("tok-"+user), "Firefox / Linux"); err != nil {
			t.Fatal(err)
		}
		return a
	}
	alice = mk("alice", "alice.example")
	bob = mk("bob", "bob.example")
	enc, _ := e.box.Seal("tok-bob-y")
	if _, _, err := e.st.PutDeviceToken(e.ctx, bob, "dev-y", enc, store.TokenHash("tok-bob-y"), "Safari / iOS"); err != nil {
		t.Fatal(err)
	}
	toks, _ := e.st.Tokens(e.ctx, alice.ID)
	if err := e.st.CreateTokenSession(e.ctx, "sess-alice", alice.ID, toks[0].ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	sess = &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-alice")}
	dev = &http.Cookie{Name: deviceCookie, Value: e.box.Sign("dev:dev-x")}
	return e, alice, bob, sess, dev
}

func TestSwitchPageCandidates(t *testing.T) {
	e, _, _, sess, dev := switchEnv(t)
	rec := e.do("GET", "/switch", nil, nil, sess, dev)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "@bob@bob.example") || !strings.Contains(body, "認可へ進みます") ||
		!strings.Contains(body, "候補から消す") || !strings.Contains(body, "@alice@alice.example でログイン中") {
		t.Errorf("switch page: %d\n%s", rec.Code, body)
	}
	if strings.Count(body, "候補から消す") != 1 {
		t.Errorf("current account must not be a candidate:\n%s", body)
	}
	// anonymous: no candidate list, back to the top
	rec = e.do("GET", "/switch", nil, nil, dev)
	if rec.Code != 303 || rec.Header().Get("Location") != "/" || strings.Contains(rec.Body.String(), "bob") {
		t.Errorf("anonymous switch: %d %s", rec.Code, rec.Body)
	}
	// the top page separates 切り替え from ログアウト, and the login
	// form asks for あなたのFediverseアカウント
	rec = e.do("GET", "/", nil, nil, sess, dev)
	if b := rec.Body.String(); !strings.Contains(b, `action="/switch"`) || !strings.Contains(b, ">切り替え</button>") || !strings.Contains(b, ">ログアウト</button>") {
		t.Errorf("index buttons:\n%s", b)
	}
	rec = e.do("GET", "/", nil, nil)
	if b := rec.Body.String(); !strings.Contains(b, "あなたのFediverseアカウント") || strings.Contains(b, "<span>あなたのアカウント</span>") {
		t.Errorf("login label:\n%s", b)
	}
}

func TestSwitchStartKeepsCurrentSession(t *testing.T) {
	e, alice, _, sess, dev := switchEnv(t)
	// picking bob starts his login (MiAuth redirect)...
	rec := e.do("POST", "/login", url.Values{"host": {"@bob@bob.example"}, "from": {"switch"}}, nil, sess, dev)
	if rec.Code != 303 || !strings.HasPrefix(rec.Header().Get("Location"), "https://bob.example/miauth/") {
		t.Fatalf("switch start: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// ...and alice's session and token are untouched until it succeeds
	if id, err := e.st.WebSession(e.ctx, "sess-alice"); err != nil || id != alice.ID {
		t.Errorf("current session kept: %q %v", id, err)
	}
	if toks, _ := e.st.Tokens(e.ctx, alice.ID); len(toks) != 1 || toks[0].Ended {
		t.Errorf("current token kept: %+v", toks)
	}
	rec = e.do("GET", "/", nil, nil, sess, dev)
	if !strings.Contains(rec.Body.String(), "@alice@alice.example でログイン中") {
		t.Errorf("still alice:\n%s", rec.Body)
	}
	// a failed switch lands back on the switching page, still logged in
	rec = e.do("POST", "/login", url.Values{"host": {"???"}, "from": {"switch"}}, nil, sess, dev)
	if b := rec.Body.String(); rec.Code != 400 || !strings.Contains(b, "アカウントの切り替え") ||
		!strings.Contains(b, msgUnknownServer) || !strings.Contains(b, "@bob@bob.example") {
		t.Errorf("failed switch: %d\n%s", rec.Code, b)
	}
}

func TestSwitchRemoveCandidate(t *testing.T) {
	e, alice, bob, sess, dev := switchEnv(t)
	csrfReq := httptest.NewRequest("GET", "/switch", nil)
	csrfReq.AddCookie(sess)
	csrf := e.s.csrfToken(csrfReq)

	// no csrf: refused, candidate stays
	rec := e.do("POST", "/switch/remove", url.Values{"account": {bob.ID}}, nil, sess, dev)
	if rec.Code != 403 {
		t.Errorf("remove without csrf: %d", rec.Code)
	}
	// the current account cannot be removed here
	rec = e.do("POST", "/switch/remove", url.Values{"account": {alice.ID}, "csrf": {csrf}}, nil, sess, dev)
	if rec.Code != 400 {
		t.Errorf("remove current: %d", rec.Code)
	}
	// anonymous: redirected, nothing removed
	rec = e.do("POST", "/switch/remove", url.Values{"account": {bob.ID}, "csrf": {csrf}}, nil, dev)
	if rec.Code != 303 || rec.Header().Get("Location") != "/" {
		t.Errorf("anonymous remove: %d", rec.Code)
	}
	if cands, _ := e.st.DeviceAccounts(e.ctx, "dev-x", alice.ID, 5); len(cands) != 1 {
		t.Fatalf("candidate kept through refusals: %+v", cands)
	}

	rec = e.do("POST", "/switch/remove", url.Values{"account": {bob.ID}, "csrf": {csrf}}, nil, sess, dev)
	if rec.Code != 303 || rec.Header().Get("Location") != "/switch?removed=1" {
		t.Fatalf("remove: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if cands, _ := e.st.DeviceAccounts(e.ctx, "dev-x", alice.ID, 5); len(cands) != 0 {
		t.Errorf("candidate gone: %+v", cands)
	}
	// bob's account and his other device stay; alice is untouched
	if _, err := e.st.GetAccount(e.ctx, bob.ID); err != nil {
		t.Errorf("bob account kept: %v", err)
	}
	if toks, _ := e.st.Tokens(e.ctx, bob.ID); len(toks) != 1 || !toks[0].DeviceID.Valid || toks[0].DeviceID.String != "dev-y" {
		t.Errorf("bob other device kept: %+v", toks)
	}
	if id, err := e.st.WebSession(e.ctx, "sess-alice"); err != nil || id != alice.ID {
		t.Errorf("alice session kept: %q %v", id, err)
	}
	rec = e.do("GET", "/switch?removed=1", nil, nil, sess, dev)
	if b := rec.Body.String(); strings.Contains(b, "@bob@bob.example") || !strings.Contains(b, "候補から消しました") {
		t.Errorf("switch page after removal:\n%s", b)
	}
}
