package pipeline

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Regression (leak audit 2026-12-08): the usage map lost an entry only
// when the summary was made in this process (logUsage); runs that failed,
// expired, were deleted or were reduced elsewhere stayed for ever (about
// 410 B each). PruneUsage drops them, and anything older than
// usageMaxAge. The clock is injected.
func TestPruneUsage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	e := &Engine{Store: st, now: func() time.Time { return now }}
	mk := func(id string) {
		if err := st.CreateRun(ctx, store.Run{ID: id, AccountID: "acc", OwnerKey: id}); err != nil {
			t.Fatal(err)
		}
		e.recordUsage(id, "p1", &llm.Response{InTok: 1, OutTok: 1})
	}
	mk("running")
	mk("failed")
	mk("expired")
	mk("done-elsewhere")
	mk("deleted")
	e.recordUsage("never-stored", "p1", nil)
	if _, err := st.Fail(ctx, "failed", "boom", store.Now(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE runs SET created_ms=? WHERE id='expired'`, store.Now()-48*3600*1000); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExpireRuns(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(ctx, "done-elsewhere", "pid1", "{}", "{}"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRun(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	if n := e.PruneUsage(ctx); n != 5 || e.usageLen() != 1 {
		t.Fatalf("dropped %d, left %v (want 5 dropped, the running one left)", n, e.usage)
	}
	if _, ok := e.usage["running"]; !ok {
		t.Fatal("the running run's entry was dropped")
	}
	// still running, but not updated for longer than usageMaxAge: dropped
	now = now.Add(usageMaxAge + time.Minute)
	if n := e.PruneUsage(ctx); n != 1 || e.usageLen() != 0 {
		t.Errorf("age: dropped %d, left %d", n, e.usageLen())
	}
}

// 10k runs that never reach a summary here leave nothing once pruned.
func TestUsageMapDoesNotGrow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	e := &Engine{Store: st, now: func() time.Time { return now }}
	for i := 0; i < 10000; i++ {
		e.recordUsage("run"+string(rune('a'+i%26))+time.Duration(i).String(), "p1", nil)
	}
	if e.PruneUsage(ctx); e.usageLen() != 0 { // none of them is in the database
		t.Errorf("left %d", e.usageLen())
	}
}
