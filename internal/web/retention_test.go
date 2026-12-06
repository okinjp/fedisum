package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// An expired result (retention deleted it) answers 410 with an explanation;
// a run record that is gone too answers 404. The page says when it expires.
func TestExpiredResult410(t *testing.T) {
	e := newWebEnv(t, &config.Config{Retention: config.Retention{ResultDays: 5}})
	a, ck := e.login("dave")
	e.finishedRun("r1", a.ID, "pub1", pipeline.Result{Version: 2, Headline: "h", Topics: []pipeline.Topic{{Title: "t", Notes: []pipeline.NoteRef{{URL: "https://x/notes/1", Excerpt: "抜粋の文字列", CW: true, Author: "@a"}}}}})
	_ = e.st.Advance(e.ctx, "r1", store.StateDone, nil, 0)
	rec := e.do("GET", "/s/pub1", nil, nil, ck)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "[CW] 抜粋の文字列") || !strings.Contains(rec.Body.String(), "ごろに削除します") {
		t.Fatalf("live page: %d %s", rec.Code, rec.Body.String())
	}
	_, _ = e.st.DB.Exec(`UPDATE runs SET finished_ms=? WHERE id='r1'`, store.Now()-6*24*3600*1000)
	if _, err := e.st.Cleanup(e.ctx, store.Retention{Result: 5 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if rec := e.do("GET", "/s/pub1", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired anonymous: %d, want gate (expiry is owner-only news)", rec.Code)
	}
	rec = e.do("GET", "/s/pub1", nil, nil, ck)
	if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "保存期間(5日)") || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Errorf("expired: %d %s", rec.Code, rec.Body.String())
	}
	_, _ = e.st.DB.Exec(`UPDATE runs SET finished_ms=1 WHERE id='r1'`)
	_, _ = e.st.Cleanup(e.ctx, store.Retention{})
	if rec := e.do("GET", "/s/pub1", nil, nil, ck); rec.Code != http.StatusNotFound {
		t.Errorf("record gone: %d", rec.Code)
	}
}

// Unregistering on the web: POST with the session-bound token deletes the
// account, its sessions, runs (unfinished included) and the passive runs of
// the same account; a missing / foreign token, a cross-site POST or no login
// deletes nothing.
func TestWebUnregister(t *testing.T) {
	e := newWebEnv(t, nil)
	a, ck := e.login("dave")
	_, ck2 := e.login("erin")
	e.finishedRun("done", a.ID, "pubD", pipeline.Result{Version: 2})
	_ = e.st.Advance(e.ctx, "done", store.StateDone, nil, 0)
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "running", AccountID: a.ID})
	_ = e.st.PutNotes(e.ctx, "running", []store.RunNote{{NoteID: "n", Kind: "tl", CreatedMs: 1, AuthorID: "x", NormJSON: "{}"}})
	pu, _ := e.st.UpsertPassiveUser(e.ctx, store.PassiveUser{ID: "p1", Host: e.host, Username: "Dave", BotUserID: "b1"})
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "prun", AccountID: pu.ID, Mode: store.ModePassive})

	idx := e.do("GET", "/", nil, nil, ck)
	body := idx.Body.String()
	if !strings.Contains(body, `action="/unregister"`) || !strings.Contains(body, "7日で削除") {
		t.Fatalf("index lacks the unregister form: %s", body)
	}
	i := strings.Index(body, `name="csrf" value="`)
	tok := body[i+len(`name="csrf" value="`):]
	tok = tok[:strings.Index(tok, `"`)]
	tok, _ = url.QueryUnescape(strings.ReplaceAll(tok, "&#43;", "+"))

	// refused: no token, another session's token, cross-site, not logged in
	erinTok := e.box.Sign("unregister:sess-erin")
	for name, c := range map[string]struct {
		form url.Values
		hdr  map[string]string
		ck   *http.Cookie
	}{
		"no token":    {url.Values{}, nil, ck},
		"other token": {url.Values{"csrf": {erinTok}}, nil, ck},
		"cross-site":  {url.Values{"csrf": {tok}}, map[string]string{"Origin": "https://evil.example"}, ck},
		"no login":    {url.Values{"csrf": {tok}}, nil, nil},
	} {
		rec := e.do("POST", "/unregister", c.form, c.hdr, c.ck)
		if rec.Code == 200 {
			t.Errorf("%s: accepted", name)
		}
		if _, err := e.st.GetAccount(e.ctx, a.ID); err != nil {
			t.Fatalf("%s: account deleted", name)
		}
	}
	rec := e.do("POST", "/unregister", url.Values{"csrf": {tok}}, map[string]string{"Origin": "https://sum.example"}, ck)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "登録を解除し") || !strings.Contains(rec.Body.String(), "ダイレクト投稿は Misskey 側に残ります") {
		t.Fatalf("unregister: %d %s", rec.Code, rec.Body.String())
	}
	if c := rec.Result().Cookies(); len(c) == 0 || c[0].MaxAge >= 0 {
		t.Error("session cookie not cleared")
	}
	if _, err := e.st.GetAccount(e.ctx, a.ID); err == nil {
		t.Error("account kept")
	}
	for _, id := range []string{"done", "running", "prun"} {
		if _, err := e.st.GetRun(e.ctx, id); err == nil {
			t.Errorf("run %s kept", id)
		}
	}
	var n int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM run_notes`).Scan(&n)
	if n != 0 {
		t.Errorf("notes left: %d", n)
	}
	if _, err := e.st.GetPassiveUser(e.ctx, "p1"); err == nil {
		t.Error("passive user kept")
	}
	if rec := e.do("GET", "/s/pubD", nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("deleted page: %d", rec.Code)
	}
	// the old cookie no longer logs in; the other user is untouched
	if strings.Contains(e.do("GET", "/", nil, nil, ck).Body.String(), "ログイン中") {
		t.Error("old session still logged in")
	}
	if !strings.Contains(e.do("GET", "/", nil, nil, ck2).Body.String(), "@erin@") {
		t.Error("other user logged out")
	}
}

// A passive page whose viewer's token is revoked (401 while reading the
// filters) deletes that registration and asks to log in again; the
// passive result itself (the requester's, not the account's) stays.
func TestRevokedTokenOnPageDeletesAccount(t *testing.T) {
	e := newWebEnv(t, nil)
	a, ck := e.login("dave")
	enc, _ := e.box.Seal("revoked")
	_, _ = e.st.DB.Exec(`UPDATE accounts SET token_enc=? WHERE id=?`, enc, a.ID)
	pu, _ := e.st.UpsertPassiveUser(e.ctx, store.PassiveUser{ID: "p1", Host: e.host, Username: "dave", BotUserID: "b1"})
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "pr", AccountID: pu.ID, Mode: store.ModePassive})
	_ = e.st.Finish(e.ctx, "pr", "pubP", "{}", `{"version":2,"mode":"passive","topics":[]}`)
	e.finishedRun("own", a.ID, "pubO", pipeline.Result{Version: 2})

	rec := e.do("GET", "/s/pubP", nil, nil, ck)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "登録と保存していたデータを削除しました") {
		t.Fatalf("revoked: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.st.GetAccount(e.ctx, a.ID); err == nil {
		t.Error("account kept")
	}
	if _, err := e.st.GetRun(e.ctx, "own"); err == nil {
		t.Error("account's own result kept")
	}
	if _, err := e.st.GetRun(e.ctx, "pr"); err != nil {
		t.Error("passive result deleted")
	}
}
