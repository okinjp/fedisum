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
	// the intent is on the server-side sign-in, not in a cookie
	if cookie(rec, groupIntentCookie) != nil {
		t.Error("linking should not issue an intent cookie")
	}
	state := cookie(rec, stateCookie)
	if state == nil {
		t.Fatalf("state cookie missing")
	}
	e.us.username = "erin"
	cb := e.do("GET", "/callback?session="+e.session, nil, nil, dc, state)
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
	// erin has logged in on this PC (a token of this device)
	pc := &http.Cookie{Name: deviceCookie, Value: e.box.Sign("dev:pc")}
	enc, _ := e.box.Seal("tok-erin-pc")
	if _, _, err := e.st.PutDeviceToken(e.ctx, erin, "pc", enc, store.TokenHash("tok-erin-pc"), "PC"); err != nil {
		t.Fatal(err)
	}
	// outside the group: refused
	if rec := e.do("POST", "/switch/instant", url.Values{"csrf": {csrf}, "account": {eve.ID}}, nil, dc); rec.Code != 403 {
		t.Errorf("instant switch to outsider: %d", rec.Code)
	}
	// no CSRF: refused
	if rec := e.do("POST", "/switch/instant", url.Values{"account": {erin.ID}}, nil, dc); rec.Code != 403 {
		t.Errorf("instant switch without csrf: %d", rec.Code)
	}
	// the switch page lists erin as linked
	if rec := e.do("GET", "/switch", nil, nil, dc, pc); !strings.Contains(rec.Body.String(), "再認可なしに切り替えられます") {
		t.Errorf("switch page lacks the linked section:\n%s", rec.Body)
	}
	// on another device (no token of erin's made there): not listed,
	// and the instant switch goes to authorization instead
	other := &http.Cookie{Name: deviceCookie, Value: e.box.Sign("dev:other")}
	if rec := e.do("GET", "/switch", nil, nil, dc, other); strings.Contains(rec.Body.String(), "再認可なしに切り替えられます") {
		t.Error("a linked account without a token of this device should not be offered for instant switching")
	}
	if rec := e.do("POST", "/switch/instant", url.Values{"csrf": {csrf}, "account": {erin.ID}}, nil, dc, other); rec.Code != 303 || rec.Header().Get("Location") != "/switch" || cookie(rec, cookieName) != nil {
		t.Errorf("instant switch without a device token: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec := e.do("POST", "/switch/instant", url.Values{"csrf": {csrf}, "account": {erin.ID}}, nil, dc, pc)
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
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 2); u != 1 {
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

// Member targets: the owner picks each account's timelines on
// the group page; a non-owner cannot. With the group daily on,
// growing the source count reserves the extra slots first and
// is refused whole without room.
func TestGroupMemberTargets(t *testing.T) {
	e := newWebEnv(t, &config.Config{RunsPerDay: 2})
	dave, dc := e.login("dave")
	erin, _ := e.login("erin")
	g, err := e.st.LinkAccount(e.ctx, "g1", dave.ID, erin.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	csrf := e.box.Sign("unregister:sess-dave")
	form := url.Values{"csrf": {csrf}, "target_" + dave.ID: {"both"}, "target_" + erin.ID: {"ltl"}}
	if rec := e.do("POST", "/group/member-targets", form, nil, dc); rec.Code != 303 {
		t.Fatalf("save targets: %d %s", rec.Code, rec.Body)
	}
	_, members, err := e.st.GroupOf(e.ctx, dave.ID)
	if err != nil || members[0].Target != store.TargetBoth || members[1].Target != store.TargetLTL {
		t.Fatalf("members %+v err %v", members, err)
	}
	if rec := e.do("GET", "/group", nil, nil, dc); !strings.Contains(rec.Body.String(), "合計3回分") {
		t.Errorf("group page lacks the source total:\n%s", rec.Body)
	}
	if rec := e.do("GET", "/?target=group", nil, nil, dc); !strings.Contains(rec.Body.String(), "対象タイムライン3件分") {
		t.Errorf("top page lacks the group source count:\n%s", rec.Body)
	}
	// a non-owner cannot change them
	_ = e.st.CreateWebSession(e.ctx, "sess-erin", erin.ID, time.Hour)
	ec := &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin")}
	ecsrf := e.box.Sign("unregister:sess-erin")
	form.Set("csrf", ecsrf)
	if rec := e.do("POST", "/group/member-targets", form, nil, ec); rec.Code != 403 {
		t.Errorf("non-owner targets: %d", rec.Code)
	}
	// daily on at 3 sources reserves 2 (the whole cap of 2);
	// growing to 4 sources needs one more: refused
	form.Set("csrf", csrf)
	if rec := e.do("POST", "/group/daily", url.Values{"csrf": {csrf}, "hour": {"7"}}, nil, dc); rec.Code != 303 {
		t.Fatalf("group daily set: %d", rec.Code)
	}
	owner := store.OwnerKey(dave.Host, dave.RemoteUserID)
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 2); u != 2 {
		t.Fatalf("used %d, want 2 reserved (sources-1)", u)
	}
	grow := url.Values{"csrf": {csrf}, "target_" + dave.ID: {"both"}, "target_" + erin.ID: {"both"}}
	rec := e.do("POST", "/group/member-targets", grow, nil, dc)
	if rec.Code != 303 || rec.Header().Get("Location") != "/group?error=target_quota" {
		t.Fatalf("grow without room: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	_, members, _ = e.st.GroupOf(e.ctx, dave.ID)
	if members[1].Target != store.TargetLTL {
		t.Errorf("refused change still saved: %+v", members)
	}
	// shrinking always succeeds and gives the hold back
	shrink := url.Values{"csrf": {csrf}, "target_" + dave.ID: {"htl"}, "target_" + erin.ID: {"htl"}}
	if rec := e.do("POST", "/group/member-targets", shrink, nil, dc); rec.Code != 303 {
		t.Fatalf("shrink: %d", rec.Code)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 2); u != 1 {
		t.Errorf("used %d after shrink, want 1 reserved", u)
	}
	_ = g
}

// group_enabled=false: no group page, card, target, linking or
// instant switching is offered or accepted, but an existing
// group's summaries stay readable by its members.
func TestGroupDisabled(t *testing.T) {
	off := false
	e := newWebEnv(t, &config.Config{GroupEnabled: &off})
	dave, dc := e.login("dave")
	erin, _ := e.login("erin")
	g, err := e.st.LinkAccount(e.ctx, "g1", dave.ID, erin.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	e.finishedRun("gr1", dave.ID, "gpub1", pipeline.Result{Headline: "h", Target: store.TargetGroup})
	if _, err := e.st.DB.Exec(`UPDATE runs SET target='group', group_id=? WHERE id='gr1'`, g.ID); err != nil {
		t.Fatal(err)
	}
	csrf := e.box.Sign("unregister:sess-dave")
	if rec := e.do("GET", "/group", nil, nil, dc); rec.Code != 404 {
		t.Errorf("group page while off: %d", rec.Code)
	}
	if rec := e.do("GET", "/", nil, nil, dc); strings.Contains(rec.Body.String(), "グループ画面へ") ||
		strings.Contains(rec.Body.String(), `href="/?target=group"`) {
		t.Errorf("top page still offers the group:\n%s", rec.Body)
	}
	if rec := e.do("GET", "/about", nil, nil, dc); strings.Contains(rec.Body.String(), "グループに紐付けると") ||
		strings.Contains(rec.Body.String(), "グループのまとめはメンバー全員") {
		t.Errorf("about still offers the group:\n%s", rec.Body)
	}
	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/group/link", url.Values{"csrf": {csrf}, "host": {"@erin@" + e.host}}},
		{"/group/leave", url.Values{"csrf": {csrf}}},
		{"/group/daily", url.Values{"csrf": {csrf}, "hour": {"7"}}},
		{"/group/member-targets", url.Values{"csrf": {csrf}, "target_" + dave.ID: {"both"}}},
		{"/switch/instant", url.Values{"csrf": {csrf}, "account": {erin.ID}}},
		{"/run", url.Values{"target": {"group"}}},
	} {
		if rec := e.do("POST", tc.path, tc.form, nil, dc); rec.Code != 404 && rec.Code != 403 {
			t.Errorf("POST %s while off: %d", tc.path, rec.Code)
		}
	}
	if rec := e.do("GET", "/switch", nil, nil, dc); strings.Contains(rec.Body.String(), "再認可なしに切り替えられます") {
		t.Errorf("switch page still offers instant switching:\n%s", rec.Body)
	}
	// the existing summary stays readable by a member
	_ = e.st.CreateWebSession(e.ctx, "sess-erin", erin.ID, time.Hour)
	ec := &http.Cookie{Name: cookieName, Value: e.box.Sign("sess-erin")}
	if rec := e.do("GET", "/s/gpub1", nil, nil, ec); rec.Code != 200 {
		t.Errorf("member reading existing group summary while off: %d", rec.Code)
	}
	// and the group itself is untouched
	if _, members, err := e.st.GroupOf(e.ctx, dave.ID); err != nil || len(members) != 2 {
		t.Errorf("group after off: %d members err %v", len(members), err)
	}
}
