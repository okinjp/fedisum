package pipeline_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A device's token rejected (401) while another device's still works: the
// rejected one is dropped with its sessions, the step runs again with the
// other, the run finishes, nobody is told, the account stays.
func TestRejectedTokenFallsBack(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	good, _ := e.box.Seal("tok")
	dead, _ := e.box.Seal("dead")
	if _, _, err := e.st.PutDeviceToken(e.ctx, acc, "dev-good", good, store.TokenHash("tok"), ""); err != nil {
		t.Fatal(err)
	}
	deadID, _, err := e.st.PutDeviceToken(e.ctx, acc, "dev-dead", dead, store.TokenHash("dead"), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.CreateTokenSession(e.ctx, "sess-dead", e.accID, deadID, time.Hour)
	// the dead token is the one that "last worked": chosen first
	e.st.DB.Exec(`UPDATE account_tokens SET last_ok_ms=? WHERE id=?`, store.Now()+1000, deadID)

	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r == nil || r.State != store.StateDone {
		t.Fatalf("run: %+v", r)
	}
	if _, err := e.st.Token(e.ctx, deadID); err == nil {
		t.Error("rejected token kept")
	}
	if _, err := e.st.SessionToken(e.ctx, "sess-dead"); err == nil {
		t.Error("session of the rejected token kept")
	}
	if a, err := e.st.GetAccount(e.ctx, e.accID); err != nil {
		t.Fatalf("account: %v", err)
	} else if tok, _ := e.box.Open(a.TokenEnc); tok != "tok" {
		t.Errorf("accounts.token_enc = %q, want the working token", tok)
	}
	for _, dm := range e.f.dms {
		if s, _ := dm["text"].(string); containsAny(s, "連携が切れた", "再登録") {
			t.Errorf("unexpected notice: %s", s)
		}
	}
}

// RevokeTokens revokes what is due on the user's server, never a token
// still in use, and gives up on a server that refuses (4xx).
func TestRevokeTokens(t *testing.T) {
	e := newEnv(t, envOpt{})
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	enc1, _ := e.box.Seal("tok")
	enc2, _ := e.box.Seal("tok-new")
	// a token replaced on the same device: the old one waits RevokeGrace
	if _, _, err := e.st.PutDeviceToken(e.ctx, acc, "dev", enc1, store.TokenHash("tok"), ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.PutDeviceToken(e.ctx, acc, "dev", enc2, store.TokenHash("tok-new"), ""); err != nil {
		t.Fatal(err)
	}
	if n, err := e.eng.RevokeTokens(e.ctx); err != nil || n != 0 {
		t.Fatalf("before the grace period: %d %v", n, err)
	}
	e.st.DB.Exec(`UPDATE token_revocations SET due_ms=0`)
	if n, err := e.eng.RevokeTokens(e.ctx); err != nil || n != 1 {
		t.Fatalf("due: %d %v", n, err)
	}
	if e.f.calls["/api/i/revoke-token"] != 1 {
		t.Errorf("revoke-token calls: %d", e.f.calls["/api/i/revoke-token"])
	}
	if revs, _ := e.st.DueRevocations(e.ctx, store.Now(), 10); len(revs) != 0 {
		t.Errorf("left: %+v (the fake answers 404: given up)", revs)
	}
	// a queued token that is (again) an account's token is not revoked
	_, _, _ = e.st.PutDeviceToken(e.ctx, acc, "dev", enc1, store.TokenHash("tok"), "") // queues tok-new
	_, _, _ = e.st.PutDeviceToken(e.ctx, acc, "dev2", enc2, store.TokenHash("tok-new"), "")
	e.st.DB.Exec(`UPDATE token_revocations SET due_ms=0`)
	if _, err := e.eng.RevokeTokens(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.f.calls["/api/i/revoke-token"] != 1 {
		t.Error("a token in use was revoked")
	}
	// unregistering: everything goes at once
	if err := e.st.DeleteAccount(e.ctx, e.accID); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.eng.RevokeTokens(e.ctx); n != 2 || e.f.calls["/api/i/revoke-token"] != 3 {
		t.Errorf("after unregistering: %d handled, %d calls", n, e.f.calls["/api/i/revoke-token"])
	}
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// A Mastodon API token is revoked at the registration's revocation
// endpoint with the client credentials.
func TestRevokeMastodonToken(t *testing.T) {
	e := newEnv(t, envOpt{})
	var got url.Values
	ms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/revoke" {
			r.ParseForm()
			got = r.PostForm
			w.Write([]byte("{}"))
			return
		}
		w.WriteHeader(404)
	}))
	defer ms.Close()
	mh := strings.TrimPrefix(ms.URL, "http://")
	e.eng.NewMastodon = func(h, tok string) *mastodon.Client { c := mastodon.New(h, tok); c.Scheme = "http"; return c }
	sec, _ := e.box.Seal("csecret")
	_ = e.st.PutOAuthApp(e.ctx, store.OAuthApp{Host: mh, ClientID: "cid", ClientSecretEnc: sec, RedirectURI: "https://sum.example/oauth/callback",
		Scopes: "read", AuthEndpoint: ms.URL + "/oauth/authorize", TokenEndpoint: ms.URL + "/oauth/token", RevokeEndpoint: ms.URL + "/oauth/revoke"})
	id, _ := e.st.UpsertAccount(e.ctx, store.Account{ID: "macc", Host: mh, RemoteUserID: "109", Username: "okin", TokenEnc: sec, API: store.APIMastodon})
	acc, _ := e.st.GetAccount(e.ctx, id)
	enc, _ := e.box.Seal("mtok")
	_, _, _ = e.st.PutDeviceToken(e.ctx, acc, "d", enc, store.TokenHash("mtok"), "")
	if err := e.st.DeleteAccount(e.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n, err := e.eng.RevokeTokens(e.ctx); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if got.Get("token") != "mtok" || got.Get("client_id") != "cid" || got.Get("client_secret") != "csecret" {
		t.Errorf("revoke form: %v", got)
	}
	if revs, _ := e.st.DueRevocations(e.ctx, store.Now(), 10); len(revs) != 0 {
		t.Errorf("left: %+v", revs)
	}
}
