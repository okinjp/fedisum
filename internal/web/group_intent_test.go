package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// startLink presses 連携 as the logged-in browser dc (MiAuth) and returns
// the sign-in's state cookie (e.session is the MiAuth session).
func startLink(t *testing.T, e *webEnv, dc *http.Cookie, csrfSession string) *http.Cookie {
	t.Helper()
	e.s.MiAuthURLPerms = func(h, session string, p []string) string {
		e.session = session
		return "https://" + h + "/miauth/" + session
	}
	rec := e.do("POST", "/group/link", url.Values{"csrf": {e.box.Sign("unregister:" + csrfSession)}, "host": {e.host}}, nil, dc)
	if rec.Code != 303 {
		t.Fatalf("link start: %d %s", rec.Code, rec.Body)
	}
	if cookie(rec, groupIntentCookie) != nil {
		t.Fatal("the intent must not ride in a cookie")
	}
	st := cookie(rec, stateCookie)
	if st == nil {
		t.Fatal("no state cookie")
	}
	return st
}

func groupSize(t *testing.T, e *webEnv, accountID string) int {
	t.Helper()
	_, members, err := e.st.GroupOf(e.ctx, accountID)
	if err != nil {
		return 0
	}
	return len(members)
}

// Review H1: dave presses 連携, abandons the MiAuth page and logs out
// on a shared PC; frank then logs in normally in the same browser.
// frank's login is a plain one: he joins no group, gets his own
// session, and dave cannot instant-switch into him.
func TestGroupIntentAbandonedThenLogoutThenOtherLogin(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	startLink(t, e, dc, "sess-dave")
	daveSession := e.session
	if rec := e.do("POST", "/logout", url.Values{}, nil, dc); rec.Code != 303 {
		t.Fatalf("logout: %d", rec.Code)
	}
	// the sign-in dave started no longer carries the intent
	var ini *string
	if err := e.st.DB.QueryRow(`SELECT group_initiator FROM miauth_sessions WHERE session=?`, daveSession).Scan(&ini); err != nil || ini != nil {
		t.Errorf("intent after logout: %v %v", ini, err)
	}
	e.us.username = "frank"
	rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil)
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, cookie(rec, stateCookie))
	if cb.Code != 303 || cb.Header().Get("Location") != "/?login=1" || cookie(cb, cookieName) == nil {
		t.Fatalf("frank's login should be a plain one: %d %s", cb.Code, cb.Header().Get("Location"))
	}
	if n := groupSize(t, e, dave.ID); n != 0 {
		t.Errorf("dave's group has %d members after frank's login", n)
	}
	var frankID string
	_ = e.st.DB.QueryRow(`SELECT id FROM accounts WHERE username='frank'`).Scan(&frankID)
	if frank, err := e.st.GetAccount(e.ctx, frankID); err != nil || pipeline.MutesOK(frank) {
		t.Errorf("frank's plain token recorded with the mute permission: %v", err)
	}
	// dave back: no instant switch into frank
	_, dc2 := e.login("dave")
	sw := e.do("POST", "/switch/instant", url.Values{"csrf": {e.box.Sign("unregister:sess-dave")}, "account": {frankID}}, nil, dc2)
	if sw.Code == 303 && cookie(sw, cookieName) != nil {
		t.Errorf("dave obtained a session as frank (%d %s)", sw.Code, sw.Header().Get("Location"))
	}
}

// Review H1 without the logout: dave abandons the linking, and frank
// logs in normally while dave's session is still in the browser. A
// plain login clears the intent; even the abandoned sign-in itself,
// finished later, is a plain login.
func TestGroupIntentAbandonedThenOtherLogin(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	daveState := startLink(t, e, dc, "sess-dave")
	daveSession := e.session
	e.us.username = "frank"
	rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil, dc)
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, dc, cookie(rec, stateCookie))
	if cb.Header().Get("Location") != "/?login=1" || groupSize(t, e, dave.ID) != 0 {
		t.Fatalf("frank's plain login linked or failed: %d %s, group %d", cb.Code, cb.Header().Get("Location"), groupSize(t, e, dave.ID))
	}
	// the abandoned linking sign-in, finished in another browser
	// state (dave's state cookie, dave's session): no intent left
	e.us.username = "grace"
	cb = e.do("GET", "/callback?session="+daveSession, nil, nil, dc, daveState)
	if groupSize(t, e, dave.ID) != 0 {
		t.Errorf("the cleared linking sign-in still linked: %s", cb.Header().Get("Location"))
	}
}

// The intent holds only in the browser that holds the initiator's live
// session: finished without it (an expired session, another session),
// the sign-in is a plain login; the old intent cookie is deleted unread.
func TestGroupIntentNeedsInitiatorSession(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	// (a) dave's session expires before the callback
	st := startLink(t, e, dc, "sess-dave")
	if _, err := e.st.DB.Exec(`UPDATE web_sessions SET expires_ms=1 WHERE id='sess-dave'`); err != nil {
		t.Fatal(err)
	}
	e.us.username = "frank"
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, dc, st)
	if groupSize(t, e, dave.ID) != 0 || cb.Header().Get("Location") != "/?login=1" {
		t.Errorf("expired initiator session linked: %d %s", cb.Code, cb.Header().Get("Location"))
	}
	// (b) the callback comes with someone else's session
	_, dc = e.login("dave")
	st = startLink(t, e, dc, "sess-dave")
	_, ec := e.login("eve")
	cb = e.do("GET", "/callback?session="+e.session, nil, nil, ec, st)
	if groupSize(t, e, dave.ID) != 0 {
		t.Errorf("linked from another session: %s", cb.Header().Get("Location"))
	}
	// (c) a leftover intent cookie of an older build is deleted, not read
	old := &http.Cookie{Name: groupIntentCookie, Value: e.box.Sign("group-link:" + dave.ID)}
	e.us.username = "heidi"
	rec := e.do("POST", "/login", url.Values{"host": {e.host}}, nil, old)
	cb = e.do("GET", "/callback?session="+e.session, nil, nil, old, cookie(rec, stateCookie))
	if groupSize(t, e, dave.ID) != 0 || cb.Header().Get("Location") != "/?login=1" {
		t.Errorf("old intent cookie linked: %s", cb.Header().Get("Location"))
	}
	deleted := false
	for _, c := range cb.Result().Cookies() {
		if c.Name == groupIntentCookie && c.MaxAge < 0 {
			deleted = true
		}
	}
	if !deleted {
		t.Error("the old intent cookie should be deleted")
	}
	if lo := e.do("POST", "/logout", url.Values{}, nil, old); !strings.Contains(strings.Join(lo.Header().Values("Set-Cookie"), "\n"), groupIntentCookie+"=;") {
		t.Errorf("logout should delete the old intent cookie: %v", lo.Header().Values("Set-Cookie"))
	}
}

// A completed linking tells the linked account by bot DM (and only
// a real link: a re-authorization of oneself sends nothing).
func TestGroupLinkNotifiesLinkedAccount(t *testing.T) {
	e := newWebEnv(t, nil)
	var mu sync.Mutex
	var got []string
	e.s.Notify = func(_ context.Context, acc *store.Account, text string) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, acc.Username+": "+text)
		return nil
	}
	dave, dc := e.login("dave")
	st := startLink(t, e, dc, "sess-dave")
	cb := e.do("GET", "/callback?session="+e.session, nil, map[string]string{"User-Agent": "Mozilla/5.0 (Windows NT 10.0) Firefox/130.0"}, dc, st)
	if cb.Header().Get("Location") != "/group?notice=reauth" {
		t.Fatalf("re-authorization: %s", cb.Header().Get("Location"))
	}
	st = startLink(t, e, dc, "sess-dave")
	e.us.username = "erin"
	cb = e.do("GET", "/callback?session="+e.session, nil, map[string]string{"User-Agent": "Mozilla/5.0 (Windows NT 10.0) Firefox/130.0"}, dc, st)
	if cb.Header().Get("Location") != "/group?notice=linked" || groupSize(t, e, dave.ID) != 2 {
		t.Fatalf("link: %s", cb.Header().Get("Location"))
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) > 0 })
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !strings.HasPrefix(got[0], "erin: fedisum で、このアカウントが @dave@"+e.host+" のグループに紐付けられました(") ||
		!strings.Contains(got[0], "Firefox / Windows") || !strings.HasSuffix(got[0], "グループ画面から離脱してください: https://sum.example/group") {
		t.Errorf("notices %q", got)
	}
}

// The OAuth (Mastodon API) path: the intent rides on oauth_states, and
// logging out before the callback leaves a plain login.
func TestGroupIntentOAuth(t *testing.T) {
	for _, logout := range []bool{false, true} {
		o := newOAuthEnv(t, true)
		enc, _ := o.box.Seal("tok")
		daveID, err := o.st.UpsertAccount(o.ctx, store.Account{ID: "acc-dave", Host: "a.example", RemoteUserID: "d1", Username: "dave", TokenEnc: enc})
		if err != nil {
			t.Fatal(err)
		}
		_ = o.st.CreateWebSession(o.ctx, "sess-dave", daveID, time.Hour)
		dc := &http.Cookie{Name: cookieName, Value: o.box.Sign("sess-dave")}
		rec := o.do("POST", "/group/link", url.Values{"csrf": {o.box.Sign("unregister:sess-dave")}, "host": {"@okin@" + o.mhost}}, nil, dc)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		state := loc.Query().Get("state")
		if rec.Code != 303 || state == "" || cookie(rec, groupIntentCookie) != nil {
			t.Fatalf("link start: %d %s", rec.Code, rec.Header().Get("Location"))
		}
		var ini, sess string
		if err := o.st.DB.QueryRow(`SELECT group_initiator, group_session FROM oauth_states WHERE state=?`, state).Scan(&ini, &sess); err != nil || ini != daveID || sess != "sess-dave" {
			t.Fatalf("intent on the state: %q %q %v", ini, sess, err)
		}
		o.fm.mu.Lock()
		o.fm.challenge = loc.Query().Get("code_challenge")
		o.fm.code = "code-x"
		o.fm.mu.Unlock()
		if logout {
			o.do("POST", "/logout", url.Values{}, nil, dc)
		}
		cb := o.callback(url.Values{"code": {"code-x"}, "state": {state}}, rec.Result().Cookies(), dc)
		n := 0
		if _, members, err := o.st.GroupOf(o.ctx, daveID); err == nil {
			n = len(members)
		}
		switch {
		case logout && (n != 0 || cb.Header().Get("Location") != "/?login=1"):
			t.Errorf("after logout: group %d, %d %s", n, cb.Code, cb.Header().Get("Location"))
		case !logout && (n != 2 || cb.Header().Get("Location") != "/group?notice=linked"):
			t.Errorf("link: group %d, %d %s", n, cb.Code, cb.Header().Get("Location"))
		}
		if !logout {
			waitFor(t, func() bool {
				o.nmu.Lock()
				defer o.nmu.Unlock()
				for _, s := range o.notified {
					if strings.Contains(s, "グループに紐付けられました") && strings.HasPrefix(s, "@okin@") {
						return true
					}
				}
				return false
			})
		}
	}
}
