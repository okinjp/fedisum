package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Linking: logged in as dave, authorizing erin (with the mute
// permission asked only on this path) creates the group, keeps
// the browser logged in as dave, and records erin's mute
// permission. Members can read the group's summaries; outsiders
// cannot. Leaving keeps the account and dissolves an empty group.
func TestGroupLinkAndView(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	var perms []string
	e.s.MiAuthURLPerms = func(h, session string, p []string) string {
		e.session, perms = session, p
		return "https://" + h + "/miauth/" + session
	}
	csrf := e.box.Sign("unregister:sess-dave")
	rec := e.do("POST", "/group/link", url.Values{"csrf": {csrf}, "host": {"@erin@" + e.host}}, nil, dc)
	if rec.Code != 303 {
		t.Fatalf("link start: %d %s", rec.Code, rec.Body)
	}
	if len(perms) != 2 || perms[1] != "read:mutes" {
		t.Errorf("linking permissions %v, want read:account + read:mutes", perms)
	}
	intent := cookie(rec, groupIntentCookie)
	state := cookie(rec, stateCookie)
	if intent == nil || state == nil {
		t.Fatalf("intent/state cookies missing")
	}
	e.us.username = "erin"
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, dc, intent, state)
	if cb.Code != 303 || cb.Header().Get("Location") != "/group?notice=linked" {
		t.Fatalf("callback: %d %s", cb.Code, cb.Header().Get("Location"))
	}
	g, members, err := e.st.GroupOf(e.ctx, dave.ID)
	if err != nil || len(members) != 2 || g.OwnerAccountID != dave.ID {
		t.Fatalf("group %+v members %d err %v", g, len(members), err)
	}
	erin := members[1].Account
	if erin.Username != "erin" || !pipeline.MutesOK(erin) {
		t.Errorf("erin %+v mutes_ok %v", erin, pipeline.MutesOK(erin))
	}
	// still logged in as dave
	if rec := e.do("GET", "/", nil, nil, dc); !strings.Contains(rec.Body.String(), "@dave@") {
		t.Error("session should stay dave's after linking")
	}
	// the group page names dave's missing re-authorization
	rec = e.do("GET", "/group", nil, nil, dc)
	if !strings.Contains(rec.Body.String(), "ミュート一覧の権限が未再認可") {
		t.Errorf("group page lacks the re-authorization notice:\n%s", rec.Body)
	}
	// a group summary is readable by every member, not outsiders
	e.finishedRun("gr1", dave.ID, "gpub1", pipeline.Result{Headline: "h", Target: store.TargetGroup})
	if _, err := e.st.DB.Exec(`UPDATE runs SET target='group', group_id=? WHERE id='gr1'`, g.ID); err != nil {
		t.Fatal(err)
	}
	_ = e.st.CreateWebSession(e.ctx, "sess-erin", erin.ID, time.Hour)
	ec := &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin")}
	if rec := e.do("GET", "/s/gpub1", nil, nil, ec); rec.Code != 200 {
		t.Errorf("member reading group summary: %d", rec.Code)
	}
	_, oc := e.login("eve")
	if rec := e.do("GET", "/s/gpub1", nil, nil, oc); rec.Code != 403 {
		t.Errorf("outsider reading group summary: %d", rec.Code)
	}
	// erin leaves; dave's group remains, then dissolves with him
	ecsrf := e.box.Sign("unregister:sess-erin")
	if rec := e.do("POST", "/group/leave", url.Values{"csrf": {ecsrf}}, nil, ec); rec.Code != 303 {
		t.Fatalf("leave: %d", rec.Code)
	}
	if _, members, err := e.st.GroupOf(e.ctx, dave.ID); err != nil || len(members) != 1 {
		t.Errorf("after erin leaves: members %d err %v", len(members), err)
	}
	if rec := e.do("GET", "/s/gpub1", nil, nil, ec); rec.Code != 403 {
		t.Errorf("left member still reading: %d", rec.Code)
	}
	if rec := e.do("POST", "/group/leave", url.Values{"csrf": {csrf}}, nil, dc); rec.Code != 303 {
		t.Fatalf("owner leave: %d", rec.Code)
	}
	if _, _, err := e.st.GroupOf(e.ctx, dave.ID); err == nil {
		t.Error("group should be dissolved")
	}
	if _, err := e.st.GetRun(e.ctx, "gr1"); err == nil {
		t.Error("group runs should be deleted on dissolution")
	}
}

// Instant switching: group-linked accounts switch without
// authorization; anyone else is refused and keeps the
// authorization path. The group daily setting reserves its
// slots at setting time and is refused without room.
func TestGroupInstantSwitchAndDaily(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	erin, _ := e.login("erin")
	eve, _ := e.login("eve")
	g, err := e.st.LinkAccount(e.ctx, "g1", dave.ID, erin.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	csrf := e.box.Sign("unregister:sess-dave")
	// outside the group: refused
	if rec := e.do("POST", "/switch/instant", url.Values{"csrf": {csrf}, "account": {eve.ID}}, nil, dc); rec.Code != 403 {
		t.Errorf("instant switch to outsider: %d", rec.Code)
	}
	// no CSRF: refused
	if rec := e.do("POST", "/switch/instant", url.Values{"account": {erin.ID}}, nil, dc); rec.Code != 403 {
		t.Errorf("instant switch without csrf: %d", rec.Code)
	}
	// the switch page lists erin as linked
	if rec := e.do("GET", "/switch", nil, nil, dc); !strings.Contains(rec.Body.String(), "再認可なしに切り替えられます") {
		t.Errorf("switch page lacks the linked section:\n%s", rec.Body)
	}
	rec := e.do("POST", "/switch/instant", url.Values{"csrf": {csrf}, "account": {erin.ID}}, nil, dc)
	if rec.Code != 303 {
		t.Fatalf("instant switch: %d %s", rec.Code, rec.Body)
	}
	nc := cookie(rec, cookieName)
	if nc == nil {
		t.Fatal("no session cookie after instant switch")
	}
	if rec := e.do("GET", "/", nil, nil, nc); !strings.Contains(rec.Body.String(), "@erin@") {
		t.Error("top page should show erin after instant switch")
	}
	// group daily: setting reserves 1 slot of dave's cap
	if rec := e.do("POST", "/group/daily", url.Values{"csrf": {csrf}, "hour": {"7"}}, nil, dc); rec.Code != 303 {
		t.Fatalf("group daily set: %d", rec.Code)
	}
	owner := store.OwnerKey(dave.Host, dave.RemoteUserID)
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 1 {
		t.Errorf("used %d, want 1 reserved", u)
	}
	// off releases it
	if rec := e.do("POST", "/group/daily", url.Values{"csrf": {csrf}, "hour": {"off"}}, nil, dc); rec.Code != 303 {
		t.Fatalf("group daily off: %d", rec.Code)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d after off, want 0", u)
	}
	_ = g
	// a non-owner cannot change it
	ecsrf := e.box.Sign("unregister:sess-erin")
	_ = e.st.CreateWebSession(e.ctx, "sess-erin", erin.ID, time.Hour)
	ec := &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin")}
	if rec := e.do("POST", "/group/daily", url.Values{"csrf": {ecsrf}, "hour": {"7"}}, nil, ec); rec.Code != 403 {
		t.Errorf("non-owner group daily: %d", rec.Code)
	}
}
