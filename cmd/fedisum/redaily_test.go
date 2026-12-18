package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/okinjp/fedisum/internal/store"
)

// redaily lists today's failed daily summaries with -dry-run
// (queueing nothing), queues them without it, and -account limits
// the remedy to one account. A successful daily summary and a day
// with no failure are not targets.
func TestRunRedaily(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mkAccount := func(id, user string) {
		t.Helper()
		if _, err := st.UpsertAccount(ctx, store.Account{ID: id, Host: "mi.example", RemoteUserID: "u-" + id, Username: user, TokenEnc: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	mkAccount("acc-a", "alice")
	mkAccount("acc-b", "bob")
	mkAccount("acc-c", "carol")
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	// a failed daily run for alice and bob, a done one for carol
	mkDaily := func(id, accID string, failed bool) {
		t.Helper()
		r := store.Run{ID: id, AccountID: accID, SinceMs: dayStart.Add(7 * time.Hour).UnixMilli(), UntilMs: dayStart.Add(31 * time.Hour).UnixMilli(),
			TriggerKind: "daily", OwnerKey: store.OwnerKey("mi.example", "u-"+accID), PeriodKind: store.PeriodDaily, Target: store.TargetHTL}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		state := store.StateDone
		if failed {
			state = store.StateFailed
		}
		if _, err := st.DB.Exec(`UPDATE runs SET state=?, finished_ms=? WHERE id=?`, state, store.Now(), id); err != nil {
			t.Fatal(err)
		}
	}
	mkDaily("run-a", "acc-a", true)
	mkDaily("run-b", "acc-b", true)
	mkDaily("run-c", "acc-c", false)

	var out bytes.Buffer
	if err := runRedaily(ctx, st, "", true, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"@alice@mi.example", "@bob@mi.example", "would re-queue"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "@carol@") {
		t.Errorf("dry run lists the successful daily:\n%s", out.String())
	}
	if n, err := st.FailedDailyRuns(ctx, dayStart.UnixMilli()); err != nil || len(n) != 2 {
		t.Fatalf("dry run queued something: %d targets (%v)", len(n), err)
	}

	// -account limits the remedy to alice; bob stays a target
	out.Reset()
	if err := runRedaily(ctx, st, "@alice@mi.example", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "@alice@mi.example") || !strings.Contains(out.String(), "re-queued as run") {
		t.Errorf("alice's remedy:\n%s", out.String())
	}
	if strings.Contains(out.String(), "@bob@") {
		t.Errorf("-account touched bob:\n%s", out.String())
	}
	rest, err := st.FailedDailyRuns(ctx, dayStart.UnixMilli())
	if err != nil || len(rest) != 1 || rest[0].AccountID != "acc-b" {
		t.Fatalf("remaining targets %+v (%v), want only bob", rest, err)
	}
	// alice's day was marked at the remedy
	a, err := st.GetAccount(ctx, "acc-a")
	if err != nil {
		t.Fatal(err)
	}
	if !a.DailyLastMs.Valid || a.DailyLastMs.Int64 < dayStart.UnixMilli() {
		t.Errorf("alice daily_last_ms %v, want the remedy time", a.DailyLastMs)
	}
	// and the remedy itself took no slot
	remedy, err := st.UnfinishedRun(ctx, store.OwnerKey("mi.example", "u-acc-a"))
	if err != nil {
		t.Fatal(err)
	}
	var counted, weight int
	if err := st.DB.QueryRow(`SELECT counted, weight FROM run_quota WHERE run_id=?`, remedy.ID).Scan(&counted, &weight); err != nil {
		t.Fatal(err)
	}
	if counted != 0 || weight != 0 {
		t.Errorf("remedy quota counted=%d weight=%d, want 0/0", counted, weight)
	}
	// an unknown account is an error, not an empty remedy
	if err := runRedaily(ctx, st, "@nobody@mi.example", true, &out); err == nil {
		t.Error("unknown account: no error")
	}
}
