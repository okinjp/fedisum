package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func reserveStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertAccount(ctx, Account{ID: "acc1", Host: "h.example", RemoteUserID: "u1", Username: "alice", TokenEnc: "x"}); err != nil {
		t.Fatal(err)
	}
	return st, ctx
}

func quotaRow(t *testing.T, st *Store, runID string) (weight int, kind string, created int64, ok bool) {
	t.Helper()
	err := st.DB.QueryRow(`SELECT weight, kind, created_ms FROM run_quota WHERE run_id=?`, runID).Scan(&weight, &kind, &created)
	if err != nil {
		return 0, "", 0, false
	}
	return weight, kind, created, true
}

// The daily both reservation: taken at setting time against the cap,
// counted for manual runs, consumed by the daily run (not double
// counted), refunded on failure with no same-day re-reservation,
// re-taken for the next day, and released on mode change.
func TestDailyReserveLifecycle(t *testing.T) {
	st, ctx := reserveStore(t)
	owner := OwnerKey("h.example", "u1")
	used := func() int {
		u, _, err := st.QuotaUsage(ctx, owner, 3)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	manual := func(id string) error {
		_, _, err := st.CreateRunOnce(ctx, Run{ID: id, AccountID: "acc1", OwnerKey: owner, Target: TargetHTL}, 3)
		if err == nil { // finish it so the next can start; it still counts
			err = st.Advance(ctx, id, StateDone, nil, 0)
		}
		return err
	}

	// two manual runs, then the reservation takes the last slot
	if err := manual("m1"); err != nil {
		t.Fatal(err)
	}
	if err := manual("m2"); err != nil {
		t.Fatal(err)
	}
	created, err := st.AcquireDailyReserve(ctx, "acc1", owner, 3)
	if err != nil || !created {
		t.Fatalf("acquire: created=%v err=%v", created, err)
	}
	if used() != 3 {
		t.Fatalf("used %d, want 3 (2 manual + reserve)", used())
	}
	// already held: no double hold
	if created, err := st.AcquireDailyReserve(ctx, "acc1", owner, 3); err != nil || created {
		t.Errorf("re-acquire: created=%v err=%v", created, err)
	}
	// manual runs are now at the cap
	if err := manual("m3"); !errors.Is(err, ErrLimit) {
		t.Errorf("manual over reserve: %v", err)
	}

	// the daily both run consumes the reservation: still 3, not 4
	daily := Run{ID: "d1", AccountID: "acc1", OwnerKey: owner, PeriodKind: PeriodDaily, Target: TargetBoth, Weight: 1}
	if _, created, err := st.CreateRunOnce(ctx, daily, 3); err != nil || !created {
		t.Fatalf("daily both start: created=%v err=%v", created, err)
	}
	if used() != 3 {
		t.Fatalf("used after consume %d, want 3", used())
	}
	if w, kind, _, ok := quotaRow(t, st, "d1"); !ok || w != 1 || kind != QuotaRun {
		t.Errorf("daily quota row w=%d kind=%q ok=%v", w, kind, ok)
	}
	if w, kind, createdMs, ok := quotaRow(t, st, ReserveRunID("acc1")); !ok || w != 0 || kind != QuotaReserve || createdMs <= Now() {
		t.Errorf("marker w=%d kind=%q created=%d ok=%v", w, kind, createdMs, ok)
	}
	// no re-reservation while the consumed slot is this day's
	if held, err := st.EnsureDailyReserve(ctx, "acc1", owner, 3, Now()); err != nil || held {
		t.Errorf("ensure same day: held=%v err=%v", held, err)
	}
	if err := st.Advance(ctx, "d1", StateDone, nil, 0); err != nil {
		t.Fatal(err)
	}
	if used() != 3 {
		t.Errorf("used after daily done %d, want 3 (partial/success: no refund)", used())
	}

	// a day later the consumed row has left the window and the
	// reservation is re-taken (manual rows aged out too)
	if _, err := st.DB.Exec(`UPDATE run_quota SET created_ms=? WHERE kind='run'`, Now()-int64(25*time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE run_quota SET created_ms=? WHERE run_id=?`, Now()-1000, ReserveRunID("acc1")); err != nil {
		t.Fatal(err)
	}
	if held, err := st.EnsureDailyReserve(ctx, "acc1", owner, 3, Now()); err != nil || !held {
		t.Fatalf("ensure next day: held=%v err=%v", held, err)
	}
	if used() != 1 {
		t.Fatalf("used after re-reserve %d, want 1", used())
	}

	// the next daily both fails: the slot is refunded and not
	// re-reserved that day
	if err := st.SetDailyHour(ctx, "acc1", time.Now().Hour()); err != nil {
		t.Fatal(err)
	}
	daily.ID = "d2"
	if _, created, err := st.CreateRunOnce(ctx, daily, 3); err != nil || !created {
		t.Fatalf("daily both 2: created=%v err=%v", created, err)
	}
	if _, err := st.Fail(ctx, "d2", "boom", Now(), 1); err != nil {
		t.Fatal(err)
	}
	if used() != 0 {
		t.Fatalf("used after failure %d, want 0 (refunded)", used())
	}
	if held, err := st.EnsureDailyReserve(ctx, "acc1", owner, 3, Now()); err != nil || held {
		t.Errorf("ensure after failure same day: held=%v err=%v", held, err)
	}
	// the refunded slot is usable by hand
	if err := manual("m4"); err != nil {
		t.Errorf("manual with refunded slot: %v", err)
	}
	// after the next daily slot the reservation can be taken again
	if _, err := st.DB.Exec(`UPDATE run_quota SET created_ms=? WHERE run_id=?`, Now()-1000, ReserveRunID("acc1")); err != nil {
		t.Fatal(err)
	}
	if held, err := st.EnsureDailyReserve(ctx, "acc1", owner, 3, Now()); err != nil || !held {
		t.Fatalf("ensure after marker: held=%v err=%v", held, err)
	}
	// mode change releases it
	if err := st.ReleaseDailyReserve(ctx, "acc1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := quotaRow(t, st, ReserveRunID("acc1")); ok {
		t.Error("reserve row left after release")
	}
}

// With no free slot the reservation is refused (the caller keeps
// the old mode); an old hold still counts however old it is.
func TestDailyReserveRefusedAtCap(t *testing.T) {
	st, ctx := reserveStore(t)
	owner := OwnerKey("h.example", "u1")
	for _, id := range []string{"m1", "m2", "m3"} {
		if _, _, err := st.CreateRunOnce(ctx, Run{ID: id, AccountID: "acc1", OwnerKey: owner}, 3); err != nil {
			t.Fatal(err)
		}
		if err := st.Advance(ctx, id, StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AcquireDailyReserve(ctx, "acc1", owner, 3); !errors.Is(err, ErrLimit) {
		t.Fatalf("acquire at cap: %v", err)
	}
	if _, _, _, ok := quotaRow(t, st, ReserveRunID("acc1")); ok {
		t.Error("refused acquire left a row")
	}
	// a hold taken earlier counts even past the window (standing hold)
	if _, err := st.DB.Exec(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,1,1,'reserve')`,
		ReserveRunID("acc1"), owner, Now()-int64(72*time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if u, _, _ := st.QuotaUsage(ctx, owner, 3); u != 4 {
		t.Errorf("used %d, want 4 (3 runs + old hold)", u)
	}
	// cleanup and the run-creation prune keep the hold
	if _, err := st.Cleanup(ctx, Retention{}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := quotaRow(t, st, ReserveRunID("acc1")); !ok {
		t.Error("cleanup deleted the hold")
	}
}

// Deleting the account drops the reservation (run quota rows stay).
func TestDailyReserveDeletedWithAccount(t *testing.T) {
	st, ctx := reserveStore(t)
	owner := OwnerKey("h.example", "u1")
	if _, err := st.AcquireDailyReserve(ctx, "acc1", owner, 3); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAccount(ctx, "acc1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := quotaRow(t, st, ReserveRunID("acc1")); ok {
		t.Error("reserve row left after account deletion")
	}
	if u, _, _ := st.QuotaUsage(ctx, owner, 3); u != 0 {
		t.Errorf("used %d after deletion, want 0", u)
	}
}
