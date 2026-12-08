package pipeline_test

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// groupEnv links a second account (bob, on a second fake server)
// to alice's, with the mute permission recorded for both.
func groupEnv(t *testing.T, o envOpt) (*env, *srv, string) {
	t.Helper()
	e := newEnv(t, o)
	f2 := newSrv()
	ms := httptest.NewServer(f2)
	t.Cleanup(ms.Close)
	host2 := strings.TrimPrefix(ms.URL, "http://")
	tok, _ := e.box.Seal("tok")
	if _, err := e.st.UpsertAccount(e.ctx, store.Account{ID: "acc2", Host: host2, RemoteUserID: "me2", Username: "bob", TokenEnc: tok}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.LinkAccount(e.ctx, "grp1", e.accID, "acc2", 20); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{e.accID, "acc2"} {
		acc, _ := e.st.GetAccount(e.ctx, id)
		if err := pipeline.SetMutesOK(e.ctx, e.st, acc, true); err != nil {
			t.Fatal(err)
		}
	}
	return e, f2, host2
}

func startGroup(t *testing.T, e *env, d time.Duration) *store.Run {
	t.Helper()
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	run, _, created, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 10}, nil, d, base.UnixMilli(), store.TargetGroup)
	if err != nil || !created {
		t.Fatalf("start group: %v created=%v", err, created)
	}
	return run
}

// Two accounts' home timelines merge: the same post by canonical
// URI is one note with both attributions, the same note id on two
// servers stays two notes, a mute on either account removes the
// author everywhere, mentions split by account, the group's own
// mark moves (the members' do not), and the run takes two slots.
func TestGroupRun(t *testing.T) {
	e, f2, host2 := groupEnv(t, envOpt{})
	shared1 := note("s0001", time.Minute, "carol", "両アカウントのホームに出る話題です", "public")
	shared1["uri"] = "https://origin.example/notes/x1"
	shared1["user"] = map[string]any{"id": "carol", "username": "carol", "host": "origin.example"}
	shared2 := note("s0002", time.Minute, "carol", "両アカウントのホームに出る話題です", "public")
	shared2["uri"] = "https://origin.example/notes/x1"
	shared2["user"] = map[string]any{"id": "carol", "username": "carol", "host": "origin.example"}
	muted := note("x0001", 2*time.Minute, "mallory", "ミュートした人の話題は除かれます", "public")
	muted["user"] = map[string]any{"id": "mallory", "username": "mallory", "host": "origin.example"}
	e.f.tl = []map[string]any{shared1, muted,
		note("a0001", 3*time.Minute, "dave", "アリス側だけの話題です", "public")}
	f2.tl = []map[string]any{shared2,
		note("a0001", 2*time.Minute, "erin", "ボブ側で同じIDの別の話題です", "public"),
		note("b0001", 4*time.Minute, "frank", "ボブ側だけの話題です", "public")}
	// alice muted mallory; the union removes her from bob's side too
	e.f.mutes = []map[string]any{{"id": "mallory", "username": "mallory", "host": "origin.example"}}
	e.f.mentions = []map[string]any{note("m0001", time.Minute, "carol", "@alice 聞きたいことがあります", "public")}
	f2.mentions = []map[string]any{note("m0002", time.Minute, "dave", "@bob 聞きたいことがあります", "public")}
	mark := base.Add(-48 * time.Hour).UnixMilli()
	_ = e.st.SetLastUntil(e.ctx, e.accID, mark)

	run := startGroup(t, e, 0)
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	if u, _, _ := e.st.QuotaUsage(e.ctx, store.OwnerKey(e.host, acc.RemoteUserID), 10); u != 2 {
		t.Errorf("used %d, want 2 (one slot per member)", u)
	}
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Target != store.TargetGroup || len(res.Sources) != 2 {
		t.Fatalf("target %q sources %+v", res.Target, res.Sources)
	}
	// 6 sightings: 1 URI overlap merged, 1 muted, 4 summarized
	// (the shared post, a0001 twice as different notes, b0001)
	if res.Stats.Fetched != 6 || res.Stats.Deduped != 1 || res.Stats.ExcludedMuted != 1 || res.Stats.Summarized != 4 {
		t.Errorf("stats %+v", res.Stats)
	}
	for _, ss := range res.Sources {
		if ss.Account == "" || ss.Failed {
			t.Errorf("source %+v", ss)
		}
	}
	if len(res.MentionGroups) != 2 || len(res.Mentions) != 2 {
		t.Errorf("mention groups %+v flat %d", res.MentionGroups, len(res.Mentions))
	} else if !strings.Contains(res.MentionGroups[0].Account, "alice") || !strings.Contains(res.MentionGroups[1].Account, "bob") {
		t.Errorf("mention group order %+v", res.MentionGroups)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings %v", res.Warnings)
	}
	// the group's mark moved; alice's own did not
	g, _, err := e.st.GroupOf(e.ctx, e.accID)
	if err != nil || g.LastUntilMs.Int64 != base.UnixMilli() {
		t.Errorf("group last_until %v err %v", g, err)
	}
	acc, _ = e.st.GetAccount(e.ctx, e.accID)
	if acc.LastUntilMs.Int64 != mark {
		t.Errorf("member last_until moved: %v", acc.LastUntilMs)
	}
	_ = host2
	// the bot DM went to the owner account's server
	if e.f.dmCount() != 1 || f2.dmCount() != 0 {
		t.Errorf("dms owner %d other %d", e.f.dmCount(), f2.dmCount())
	}
}

// A member without the mute re-authorization is warned about by
// name and left out of the union; the run still succeeds.
func TestGroupMuteNotReauthorized(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	acc2, _ := e.st.GetAccount(e.ctx, "acc2")
	if err := pipeline.SetMutesOK(e.ctx, e.st, acc2, false); err != nil {
		t.Fatal(err)
	}
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "erin", "ボブ側の話題です", "public")}
	r := e.drive(startGroup(t, e, 0).ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "bob") && strings.Contains(w, "再認可") {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings %v, want bob's mute re-authorization named", res.Warnings)
	}
}

// One member's server failing is partial success with no refund;
// every member failing fails the run and refunds the slots.
func TestGroupPartialAndTotalFailure(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	f2.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	run := startGroup(t, e, 0)
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("partial: state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	failed := 0
	for _, ss := range res.Sources {
		if ss.Failed {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("sources %+v, want one failed", res.Sources)
	}
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 10); u != 2 {
		t.Errorf("partial used %d, want 2 (no refund)", u)
	}

	e2, f2b, _ := groupEnv(t, envOpt{})
	e2.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	f2b.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	run2 := startGroup(t, e2, 0)
	r2 := e2.drive(run2.ID, true)
	if r2.State != store.StateFailed {
		t.Fatalf("total failure: state %s", r2.State)
	}
	acc2, _ := e2.st.GetAccount(e2.ctx, e2.accID)
	if u, _, _ := e2.st.QuotaUsage(e2.ctx, store.OwnerKey(e2.host, acc2.RemoteUserID), 10); u != 0 {
		t.Errorf("total failure used %d, want 0 (refunded)", u)
	}
}

// The group daily summary fires instead of the members'
// individual ones, spends the reserved N-1 slots, and the
// individual settings return when a member leaves.
func TestGroupDaily(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "erin", "ボブ側の話題です", "public")}
	now := base.Add(20 * time.Minute)
	// both members have individual daily this hour; the group too
	_ = e.st.SetDailyHour(e.ctx, e.accID, now.Hour())
	_ = e.st.SetDailyHour(e.ctx, "acc2", now.Hour())
	_ = e.st.SetGroupDailyHour(e.ctx, "grp1", now.Hour())
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if _, err := e.st.AcquireGroupReserve(e.ctx, "grp1", owner, 3, 1); err != nil {
		t.Fatal(err)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 1 {
		t.Fatalf("reserved used %d, want 1 standing hold", u)
	}
	n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil)
	if err != nil || n != 1 {
		t.Fatalf("queued %d (%v), want only the group daily", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil || r.Target != store.TargetGroup || r.PeriodKind != store.PeriodDaily {
		t.Fatalf("run %+v err %v", r, err)
	}
	if r.UntilMs-r.SinceMs != (24 * time.Hour).Milliseconds() {
		t.Errorf("period %d ms, want 24h", r.UntilMs-r.SinceMs)
	}
	e.drive(r.ID, true)
	// the consumed slot stays counted for the window; no second fire
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 1 {
		t.Errorf("after daily used %d, want 1", u)
	}
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(30*time.Minute), nil, 3, nil); n != 0 {
		t.Errorf("second fire in the hour: %d", n)
	}
	// bob leaves: his individual daily returns the next day
	if err := e.st.LeaveGroup(e.ctx, "acc2"); err != nil {
		t.Fatal(err)
	}
	next := now.AddDate(0, 0, 1)
	n, err = pipeline.ScheduleDaily(e.ctx, e.st, next, nil, 3, nil)
	if err != nil || n != 2 {
		t.Fatalf("next day queued %d (%v), want group (alice alone) + bob individual", n, err)
	}
}

// Per-member targets: alice brings home+local, bob local only.
// Three sources, three slots, each source its own guarantee;
// alice's URI-less post seen through both her timelines is one
// note with both attributions, and mentions stay per account.
func TestGroupMemberTargets(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	if err := e.st.SetGroupMemberTarget(e.ctx, "grp1", e.accID, store.TargetBoth); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetGroupMemberTarget(e.ctx, "grp1", "acc2", store.TargetLTL); err != nil {
		t.Fatal(err)
	}
	shared := note("s0001", time.Minute, "carol", "アリスのホームとローカルに出る話題です", "public")
	e.f.tl = []map[string]any{shared, note("a0001", 2*time.Minute, "dave", "アリスのホームの話題です", "public")}
	e.f.ltl = []map[string]any{shared, note("a0002", 3*time.Minute, "erin", "アリスのローカルの話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "frank", "ボブのホームは対象外の話題です", "public")}
	f2.ltl = []map[string]any{note("b0002", 2*time.Minute, "grace", "ボブのローカルの話題です", "public")}
	e.f.mentions = []map[string]any{note("m0001", time.Minute, "carol", "@alice 聞きたいことがあります", "public")}
	f2.mentions = []map[string]any{note("m0002", time.Minute, "dave", "@bob 聞きたいことがあります", "public")}

	run := startGroup(t, e, 0)
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 10); u != 3 {
		t.Errorf("used %d, want 3 (one slot per source)", u)
	}
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if len(res.Sources) != 3 {
		t.Fatalf("sources %+v, want 3", res.Sources)
	}
	kinds := map[string]string{}
	for _, ss := range res.Sources {
		kinds[ss.Key] = ss.Kind
		if ss.Guarantee <= 0 || ss.Failed {
			t.Errorf("source %+v", ss)
		}
	}
	if kinds["acc:"+e.accID+":htl"] != "htl" || kinds["acc:"+e.accID+":ltl"] != "ltl" || kinds["acc:acc2:ltl"] != "ltl" {
		t.Errorf("source kinds %v", kinds)
	}
	// 5 sightings: alice's shared post merged once, bob's home
	// not read, 4 summarized
	if res.Stats.Fetched != 5 || res.Stats.Deduped != 1 || res.Stats.Summarized != 4 {
		t.Errorf("stats %+v", res.Stats)
	}
	if len(res.MentionGroups) != 2 || len(res.Mentions) != 2 {
		t.Errorf("mention groups %+v flat %d, want one frame per account", res.MentionGroups, len(res.Mentions))
	}
	if f2.calls["/api/notes/timeline"] != 0 || f2.calls["/api/notes/local-timeline"] == 0 {
		t.Errorf("bob calls %v, want local only", f2.calls)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings %v", res.Warnings)
	}
}

// The group daily reservation follows the source count: alice
// both + bob home is three sources, so two slots are reserved
// and spent.
func TestGroupDailySourceWeight(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	if err := e.st.SetGroupMemberTarget(e.ctx, "grp1", e.accID, store.TargetBoth); err != nil {
		t.Fatal(err)
	}
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	e.f.ltl = []map[string]any{note("a0002", 2*time.Minute, "erin", "アリスのローカルの話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "frank", "ボブ側の話題です", "public")}
	now := base.Add(20 * time.Minute)
	_ = e.st.SetGroupDailyHour(e.ctx, "grp1", now.Hour())
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	_, members, err := e.st.GroupOf(e.ctx, e.accID)
	if err != nil || pipeline.GroupSourceCount(members) != 3 {
		t.Fatalf("members %+v err %v", members, err)
	}
	if _, err := e.st.AcquireGroupReserve(e.ctx, "grp1", owner, 5, pipeline.GroupSourceCount(members)-1); err != nil {
		t.Fatal(err)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 5); u != 2 {
		t.Fatalf("reserved used %d, want 2 (sources-1)", u)
	}
	n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 5, nil)
	if err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	e.drive(r.ID, true)
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 5); u != 2 {
		t.Errorf("after daily used %d, want 2", u)
	}
	res := result(t, mustRun(t, e, r.ID))
	if len(res.Sources) != 3 {
		t.Errorf("sources %+v, want 3", res.Sources)
	}
}

func mustRun(t *testing.T, e *env, id string) *store.Run {
	t.Helper()
	r, err := e.st.GetRun(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// With the group feature off, the group daily does not fire,
// its reservation is released, and the members' individual
// daily summaries fire again.
func TestGroupDailyDisabled(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "erin", "ボブ側の話題です", "public")}
	now := base.Add(20 * time.Minute)
	_ = e.st.SetDailyHour(e.ctx, e.accID, now.Hour())
	_ = e.st.SetDailyHour(e.ctx, "acc2", now.Hour())
	_ = e.st.SetGroupDailyHour(e.ctx, "grp1", now.Hour())
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if _, err := e.st.AcquireGroupReserve(e.ctx, "grp1", owner, 3, 1); err != nil {
		t.Fatal(err)
	}
	n, err := pipeline.ScheduleDailyGroups(e.ctx, e.st, now, nil, 3, false, nil)
	if err != nil || n != 2 {
		t.Fatalf("queued %d (%v), want the two individual daily summaries", n, err)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d, want the group reservation released", u)
	}
	// the group setting itself is kept for when it returns
	g, _, err := e.st.GroupOf(e.ctx, e.accID)
	if err != nil || !g.DailyHour.Valid {
		t.Errorf("group daily setting lost: %+v err %v", g, err)
	}
}
