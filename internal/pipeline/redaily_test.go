package pipeline_test

import (
	"strings"
	"testing"
	"time"

	"github.com/okinjp/fedisum/internal/pipeline"
	"github.com/okinjp/fedisum/internal/store"
)

// quotaRowOf reads a run's run_quota row.
func quotaRowOf(t *testing.T, e *env, runID string) (counted, weight int) {
	t.Helper()
	if err := e.st.DB.QueryRow(`SELECT counted, weight FROM run_quota WHERE run_id=?`, runID).Scan(&counted, &weight); err != nil {
		t.Fatalf("quota row of %s: %v", runID, err)
	}
	return counted, weight
}

// reserveRowOf reads a reservation row (hold or marker).
func reserveRowOf(t *testing.T, e *env, rowID string) (weight int, createdMs int64, ok bool) {
	t.Helper()
	err := e.st.DB.QueryRow(`SELECT weight, created_ms FROM run_quota WHERE run_id=? AND kind=?`, rowID, store.QuotaReserve).Scan(&weight, &createdMs)
	if err != nil {
		return 0, 0, false
	}
	return weight, createdMs, true
}

func dayStartMs(now time.Time) int64 {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).UnixMilli()
}

// A failed home daily summary is re-queued over the failed run's
// own period, as a daily run, taking no slot; once re-queued it is
// no longer a remedy target, and the re-send delivers like the
// original would have.
func TestRedailyFailedDaily(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	now := time.Now()
	if err := e.st.SetDailyHour(e.ctx, e.accID, now.Hour()); err != nil {
		t.Fatal(err)
	}
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil); err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	r = e.drive(r.ID, true)
	if r.State != store.StateFailed {
		t.Fatalf("state %s", r.State)
	}
	// yesterday's failures are not today's remedy
	if got, err := e.st.FailedDailyRuns(e.ctx, r.UntilMs+1); err != nil || len(got) != 0 {
		t.Fatalf("after the period end: %d (%v)", len(got), err)
	}
	got, err := e.st.FailedDailyRuns(e.ctx, dayStartMs(now))
	if err != nil || len(got) != 1 || got[0].ID != r.ID {
		t.Fatalf("targets %+v (%v), want the failed run", got, err)
	}
	remedy, created, err := pipeline.QueueDailyRemedy(e.ctx, e.st, r)
	if err != nil || !created {
		t.Fatalf("remedy created=%v err=%v", created, err)
	}
	if remedy.SinceMs != r.SinceMs || remedy.UntilMs != r.UntilMs {
		t.Errorf("period %d..%d, want the failed run's %d..%d", remedy.SinceMs, remedy.UntilMs, r.SinceMs, r.UntilMs)
	}
	if remedy.TriggerKind != "redaily" || remedy.PeriodKind != store.PeriodDaily || remedy.Target != store.TargetHTL {
		t.Errorf("remedy %+v", remedy)
	}
	if c, w := quotaRowOf(t, e, remedy.ID); c != 0 || w != 0 {
		t.Errorf("remedy quota counted=%d weight=%d, want 0/0", c, w)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d, want 0 (the remedy takes no slot)", u)
	}
	// already re-sent: no longer a target
	if got, err := e.st.FailedDailyRuns(e.ctx, dayStartMs(now)); err != nil || len(got) != 0 {
		t.Fatalf("after the remedy: %d targets (%v)", len(got), err)
	}
	// the re-send delivers
	e.f.failN["/api/notes/timeline"] = 0
	dms := e.f.dmCount()
	remedy = e.drive(remedy.ID, false)
	if remedy.State != store.StateDone {
		t.Fatalf("remedy state %s err %s", remedy.State, remedy.Error.String)
	}
	if e.f.dmCount() != dms+1 {
		t.Error("no DM for the remedy")
	}
	// the re-send says so in its header
	if text, _ := e.f.dms[len(e.f.dms)-1]["text"].(string); !strings.Contains(text, pipeline.DailyRemedyHeader) {
		t.Errorf("remedy dm %q, want header %q", text, pipeline.DailyRemedyHeader)
	}
}

// A failed daily both run: the remedy takes no slot and the
// reservation row (refunded to a marker by the failure) is left
// exactly as it was — queueing the remedy must not consume it.
func TestRedailyFailedBothLeavesReserve(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(3, "h")
	e.f.ltl = notes(3, "l")
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	e.f.fail("/api/notes/local-timeline", -1, 500, "INTERNAL")
	if err := e.st.SetSettingsJSON(e.ctx, e.accID, `{"daily_target":"both"}`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := e.st.SetDailyHour(e.ctx, e.accID, now.Hour()); err != nil {
		t.Fatal(err)
	}
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if _, err := e.st.AcquireDailyReserve(e.ctx, e.accID, owner, 3); err != nil {
		t.Fatal(err)
	}
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil); err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	r = e.drive(r.ID, true)
	if r.State != store.StateFailed {
		t.Fatalf("state %s", r.State)
	}
	wBefore, msBefore, ok := reserveRowOf(t, e, store.ReserveRunID(e.accID))
	if !ok {
		t.Fatal("no reservation row after the failure")
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Fatalf("used after failure %d, want 0 (refunded)", u)
	}
	remedy, created, err := pipeline.QueueDailyRemedy(e.ctx, e.st, r)
	if err != nil || !created {
		t.Fatalf("remedy created=%v err=%v", created, err)
	}
	if remedy.Target != store.TargetBoth || remedy.SinceMs != r.SinceMs || remedy.UntilMs != r.UntilMs {
		t.Errorf("remedy %+v", remedy)
	}
	if c, w := quotaRowOf(t, e, remedy.ID); c != 0 || w != 0 {
		t.Errorf("remedy quota counted=%d weight=%d, want 0/0", c, w)
	}
	wAfter, msAfter, ok := reserveRowOf(t, e, store.ReserveRunID(e.accID))
	if !ok || wAfter != wBefore || msAfter != msBefore {
		t.Errorf("reservation row changed: (%d, %d) → (%d, %d)", wBefore, msBefore, wAfter, msAfter)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d, want 0 (the remedy takes no slot)", u)
	}
	srcs, err := e.st.RunSources(e.ctx, remedy.ID)
	if err != nil || len(srcs) != 2 {
		t.Errorf("remedy sources %+v (%v), want home+local", srcs, err)
	}
}

// A failed group daily run: the remedy is a group run over the
// failed run's period and sources, takes no slot on the owner's
// cap, and leaves the group reservation row alone.
func TestRedailyFailedGroupDaily(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	e.f.tl = []map[string]any{note("a0001", time.Minute, "dave", "アリス側の話題です", "public")}
	f2.tl = []map[string]any{note("b0001", time.Minute, "erin", "ボブ側の話題です", "public")}
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	f2.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	now := base.Add(20 * time.Minute)
	_ = e.st.SetGroupDailyHour(e.ctx, "grp1", now.Hour())
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if _, err := e.st.AcquireGroupReserve(e.ctx, "grp1", owner, 3, 1); err != nil {
		t.Fatal(err)
	}
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil); err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	failedSrcs, err := e.st.RunSources(e.ctx, r.ID)
	if err != nil || len(failedSrcs) == 0 {
		t.Fatalf("failed run sources %+v (%v)", failedSrcs, err)
	}
	r = e.drive(r.ID, true)
	if r.State != store.StateFailed {
		t.Fatalf("state %s", r.State)
	}
	wBefore, msBefore, ok := reserveRowOf(t, e, store.GroupReserveRunID("grp1"))
	if !ok {
		t.Fatal("no group reservation row after the failure")
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Fatalf("used after failure %d, want 0 (refunded)", u)
	}
	remedy, created, err := pipeline.QueueDailyRemedy(e.ctx, e.st, r)
	if err != nil || !created {
		t.Fatalf("remedy created=%v err=%v", created, err)
	}
	if remedy.GroupID != "grp1" || remedy.Target != store.TargetGroup || remedy.PeriodKind != store.PeriodDaily || remedy.TriggerKind != "redaily" {
		t.Errorf("remedy %+v", remedy)
	}
	if remedy.SinceMs != r.SinceMs || remedy.UntilMs != r.UntilMs {
		t.Errorf("period %d..%d, want the failed run's %d..%d", remedy.SinceMs, remedy.UntilMs, r.SinceMs, r.UntilMs)
	}
	if c, w := quotaRowOf(t, e, remedy.ID); c != 0 || w != 0 {
		t.Errorf("remedy quota counted=%d weight=%d, want 0/0", c, w)
	}
	wAfter, msAfter, ok := reserveRowOf(t, e, store.GroupReserveRunID("grp1"))
	if !ok || wAfter != wBefore || msAfter != msBefore {
		t.Errorf("group reservation row changed: (%d, %d) → (%d, %d)", wBefore, msBefore, wAfter, msAfter)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d, want 0 (the remedy takes no slot)", u)
	}
	srcs, err := e.st.RunSources(e.ctx, remedy.ID)
	if err != nil || len(srcs) != len(failedSrcs) {
		t.Fatalf("remedy sources %+v (%v), want the failed run's %d", srcs, err, len(failedSrcs))
	}
	for i := range srcs {
		if srcs[i].SourceKey != failedSrcs[i].SourceKey || srcs[i].AccountID != failedSrcs[i].AccountID || srcs[i].Kind != failedSrcs[i].Kind {
			t.Errorf("source %d %+v, want %+v", i, srcs[i], failedSrcs[i])
		}
		if srcs[i].State != store.SourcePending {
			t.Errorf("source %d state %q, want pending", i, srcs[i].State)
		}
	}
}

// Remedy targets are only the failed daily summaries: a day whose
// daily summary succeeded, and an account with no daily summary at
// all, produce none. A user with a run still going is skipped by
// the usual one-unfinished-run rule.
func TestRedailyTargets(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	now := time.Now()
	if err := e.st.SetDailyHour(e.ctx, e.accID, now.Hour()); err != nil {
		t.Fatal(err)
	}
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil); err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	r, err := e.st.UnfinishedRun(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	e.drive(r.ID, false)
	if got, err := e.st.FailedDailyRuns(e.ctx, dayStartMs(now)); err != nil || len(got) != 0 {
		t.Fatalf("after a successful daily: %d targets (%v)", len(got), err)
	}

	// a failed daily, but the user is busy with another run: the
	// remedy is not queued and the busy run is returned
	e2 := newEnv(t, envOpt{})
	e2.f.tl = notes(5, "n")
	e2.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	if err := e2.st.SetDailyHour(e2.ctx, e2.accID, now.Hour()); err != nil {
		t.Fatal(err)
	}
	acc2, _ := e2.st.GetAccount(e2.ctx, e2.accID)
	owner2 := store.OwnerKey(e2.host, acc2.RemoteUserID)
	if n, err := pipeline.ScheduleDaily(e2.ctx, e2.st, now, nil, 3, nil); err != nil || n != 1 {
		t.Fatalf("queued %d (%v)", n, err)
	}
	fr, err := e2.st.UnfinishedRun(e2.ctx, owner2)
	if err != nil {
		t.Fatal(err)
	}
	e2.drive(fr.ID, true)
	e2.f.failN["/api/notes/timeline"] = 0
	busy, err := pipeline.StartRun(e2.ctx, e2.st, acc2, pipeline.Limits{RunsPerDay: 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	remedy, created, err := pipeline.QueueDailyRemedy(e2.ctx, e2.st, fr)
	if err != nil || created {
		t.Fatalf("remedy created=%v err=%v, want the busy run back", created, err)
	}
	if remedy == nil || remedy.ID != busy.ID {
		t.Errorf("remedy %+v, want the busy run %s", remedy, busy.ID)
	}
}
