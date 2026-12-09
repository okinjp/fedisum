package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Review M2: logging out of a session borrowed by an instant switch
// ends that session only. erin's token on this PC, her phone's token
// and her phone's session all stay; nothing is queued for revocation.
// A plain ログアウト of erin's own login still ends her device token.
func TestInstantSwitchLogoutEndsOnlyBorrowedSession(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	erin, _ := e.login("erin")
	if _, err := e.st.LinkAccount(e.ctx, "g1", dave.ID, erin.ID, 20); err != nil {
		t.Fatal(err)
	}
	put := func(dev, tok string) string {
		enc, _ := e.box.Seal(tok)
		id, _, err := e.st.PutDeviceToken(e.ctx, erin, dev, enc, store.TokenHash(tok), dev)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	phoneTok := put("phone", "tok-erin-phone")
	pcTok := put("pc", "tok-erin-pc")
	if err := e.st.CreateTokenSession(e.ctx, "sess-erin-phone", erin.ID, phoneTok, 3600e9); err != nil {
		t.Fatal(err)
	}
	phone := &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin-phone")}
	pc := &http.Cookie{Name: deviceCookie, Value: e.box.Sign("dev:pc")}

	sw := e.do("POST", "/switch/instant", url.Values{"csrf": {e.box.Sign("unregister:sess-dave")}, "account": {erin.ID}}, nil, dc, pc)
	borrowed := cookie(sw, cookieName)
	if sw.Code != 303 || borrowed == nil {
		t.Fatalf("instant switch: %d", sw.Code)
	}
	sid, _ := e.box.Verify(borrowed.Value)
	if tok, _ := e.st.SessionToken(e.ctx, sid); tok != pcTok {
		t.Errorf("the switched session should use erin's token of this PC, got %q", tok)
	}
	if b, err := e.st.SessionBorrowed(e.ctx, sid); err != nil || !b {
		t.Errorf("not marked borrowed: %v %v", b, err)
	}
	if r := e.do("GET", "/", nil, nil, borrowed, pc); !strings.Contains(r.Body.String(), "@erin@") {
		t.Fatal("switched session not erin's")
	}
	e.do("POST", "/logout", url.Values{}, nil, borrowed, pc)
	if _, err := e.st.WebSession(e.ctx, sid); err == nil {
		t.Error("the borrowed session should be gone")
	}
	if r := e.do("GET", "/", nil, nil, phone); !strings.Contains(r.Body.String(), "@erin@") {
		t.Error("erin's phone was logged out")
	}
	toks, _ := e.st.Tokens(e.ctx, erin.ID)
	ended := 0
	for _, tk := range toks {
		if tk.Ended {
			ended++
		}
	}
	if len(toks) != 2 || ended != 0 {
		t.Errorf("erin's tokens after the borrowed logout: %d (ended %d), want 2 live", len(toks), ended)
	}
	var queued int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM token_revocations`).Scan(&queued)
	if queued != 0 {
		t.Errorf("%d tokens queued for revocation", queued)
	}
	// dave's own session is untouched
	if r := e.do("GET", "/", nil, nil, dc); !strings.Contains(r.Body.String(), "@dave@") {
		t.Error("dave's session should stay")
	}
	// erin's own (not borrowed) login on the PC: ログアウト still ends the PC token
	if err := e.st.CreateTokenSession(e.ctx, "sess-erin-pc", erin.ID, pcTok, 3600e9); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/logout", url.Values{}, nil, &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin-pc")}, pc)
	if _, err := e.st.DeviceToken(e.ctx, "pc", erin.ID); err == nil {
		t.Error("a plain logout should end the device's token")
	}
	if r := e.do("GET", "/", nil, nil, phone); !strings.Contains(r.Body.String(), "@erin@") {
		t.Error("erin's phone was logged out by the PC's plain logout")
	}
}
