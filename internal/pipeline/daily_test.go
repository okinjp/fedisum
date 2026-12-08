package pipeline_test

import (
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The daily summary starts once in the chosen hour, covers the last 24
// hours, leaves "since the previous summary" alone, is not counted in
// runs_per_day, and waits for a run that is still going.
func TestDailySummary(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	now := time.Date(2026, 12, 5, 7, 20, 0, 0, time.Local)
	if err := e.st.SetDailyHour(e.ctx, e.accID, 7); err != nil {
		t.Fatal(err)
	}
	// another hour: nothing
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(-time.Hour), nil, 3, nil); err != nil || n != 0 {
		t.Fatalf("06:20 queued %d (%v)", n, err)
	}
	// a run still going: wait, do not mark
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	busy, err := pipeline.StartRun(e.ctx, e.st, acc, pipeline.Limits{RunsPerDay: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil); n != 0 {
		t.Fatalf("queued %d while a run is going", n)
	}
	e.drive(busy.ID, false)
	before, _ := e.st.GetAccount(e.ctx, e.accID)
	if !before.LastUntilMs.Valid {
		t.Fatal("web run did not set last_until")
	}

	// frozen (fedisum freeze): nothing starts
	if err := e.st.SetMaintenance(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if n, err := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(time.Minute), nil, 3, nil); err != nil || n != 0 {
		t.Fatalf("queued %d while frozen (%v)", n, err)
	}
	if err := e.st.SetMaintenance(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	n, err := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(time.Minute), nil, 3, nil)
	if err != nil || n != 1 {
		t.Fatalf("07:21 queued %d (%v)", n, err)
	}
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(30*time.Minute), nil, 3, nil); n != 0 {
		t.Fatalf("second start in the same hour: %d", n)
	}
	r, err := e.st.UnfinishedRun(e.ctx, store.OwnerKey(e.host, before.RemoteUserID))
	if err != nil {
		t.Fatal(err)
	}
	if r.PeriodKind != store.PeriodDaily || r.TriggerKind != "daily" || r.UntilMs-r.SinceMs != (24*time.Hour).Milliseconds() {
		t.Errorf("run %+v", r)
	}
	var counted int
	_ = e.st.DB.QueryRow(`SELECT counted FROM run_quota WHERE run_id=?`, r.ID).Scan(&counted)
	if counted != 0 {
		t.Error("daily run counted in runs_per_day")
	}
	dms := e.f.dmCount()
	e.drive(r.ID, false)
	if e.f.dmCount() != dms+1 {
		t.Fatal("no DM")
	}
	if text, _ := e.f.dms[len(e.f.dms)-1]["text"].(string); !strings.Contains(text, pipeline.DailyHeader) {
		t.Errorf("dm %q", text)
	}
	after, _ := e.st.GetAccount(e.ctx, e.accID)
	if after.LastUntilMs != before.LastUntilMs {
		t.Errorf("last_until moved: %v → %v", before.LastUntilMs, after.LastUntilMs)
	}
	// the next day it runs again; a server no longer allowed is skipped (marked)
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(24*time.Hour), func(string) bool { return false }, 3, nil); n != 0 {
		t.Fatal("not-allowed host queued")
	}
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(24*time.Hour+time.Minute), nil, 3, nil); n != 0 {
		t.Fatal("skipped day queued later")
	}
	// off
	_ = e.st.SetDailyHour(e.ctx, e.accID, -1)
	if n, _ := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(48*time.Hour), nil, 3, nil); n != 0 {
		t.Fatal("queued while off")
	}
}

// The daily target (settings_json daily_target) decides what the
// daily summary reads: local only, or home+local with the reserved
// extra slot consumed. A home/local daily summary stays uncounted.
func TestDailyTargets(t *testing.T) {
	for _, target := range []string{store.TargetLTL, store.TargetBoth} {
		e := newEnv(t, envOpt{})
		e.f.tl = notes(3, "h")
		e.f.ltl = notes(3, "l")
		if err := e.st.SetSettingsJSON(e.ctx, e.accID, `{"daily_target":"`+target+`"}`); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := e.st.SetDailyHour(e.ctx, e.accID, now.Hour()); err != nil {
			t.Fatal(err)
		}
		acc, _ := e.st.GetAccount(e.ctx, e.accID)
		owner := store.OwnerKey(e.host, acc.RemoteUserID)
		if target == store.TargetBoth {
			if _, err := e.st.AcquireDailyReserve(e.ctx, e.accID, owner, 3); err != nil {
				t.Fatal(err)
			}
			if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 1 {
				t.Fatalf("used with reserve %d, want 1", u)
			}
		}
		n, err := pipeline.ScheduleDaily(e.ctx, e.st, now, nil, 3, nil)
		if err != nil || n != 1 {
			t.Fatalf("%s: queued %d (%v)", target, n, err)
		}
		r, err := e.st.UnfinishedRun(e.ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if r.Target != target || r.PeriodKind != store.PeriodDaily {
			t.Errorf("%s: run target %q kind %q", target, r.Target, r.PeriodKind)
		}
		r = e.drive(r.ID, true)
		if r.State != store.StateDone {
			t.Fatalf("%s: state %s err %s", target, r.State, r.Error.String)
		}
		res := result(t, r)
		if res.Target != target {
			t.Errorf("%s: result target %q", target, res.Target)
		}
		wantSources := 1
		wantUsed := 0
		if target == store.TargetBoth {
			wantSources, wantUsed = 2, 1
		}
		if len(res.Sources) != wantSources {
			t.Errorf("%s: sources %+v", target, res.Sources)
		}
		if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != wantUsed {
			t.Errorf("%s: used %d, want %d", target, u, wantUsed)
		}
	}
}

// A daily both run that fails gives the reserved slot back and is
// not re-reserved that day.
func TestDailyBothFailureRefunds(t *testing.T) {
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
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used after failure %d, want 0 (refunded)", u)
	}
	// the scheduler does not re-reserve that day
	if _, err := pipeline.ScheduleDaily(e.ctx, e.st, now.Add(time.Minute), nil, 3, nil); err != nil {
		t.Fatal(err)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used after same-day tick %d, want 0 (no re-reserve)", u)
	}
}
