package pipeline_test

import (
	"database/sql"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A run still unfinished max_run_hours after it was created is cancelled
// by the cleanup: the worker holding it stops (whether its step succeeds,
// fails or is deferred) without reviving it, no DM is sent (the /run page
// says so), the daily cap does not count it, and a new run can be started
// at once.
func TestExpiredRunCancelled(t *testing.T) {
	cases := []struct {
		name, stop string
		inject     func(e *env)
	}{
		{"step succeeds", store.StateMapping, nil},
		{"step fails", store.StateMentions, func(e *env) { e.f.fail("/api/notes/mentions", -1, 500, "INTERNAL_ERROR") }},
		{"step deferred", store.StateMentions, func(e *env) { e.f.fail("/api/notes/mentions", -1, 429, "RATE_LIMIT_EXCEEDED") }},
	}
	for _, c := range cases {
		e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})
		e.f.tl = notes(150, "n")
		owner := store.OwnerKey(e.host, "me")
		r0, created, err := e.st.CreateRunOnce(e.ctx, store.Run{ID: "r1", AccountID: e.accID, SinceMs: base.Add(-5 * time.Hour).UnixMilli(), UntilMs: base.UnixMilli(),
			TriggerKind: "bot", ReplyNoteID: sql.NullString{String: "m-r1", Valid: true}, ReplyUserID: sql.NullString{String: "bot-alice", Valid: true},
			ReplyAcct: sql.NullString{String: "@alice", Valid: true}, OwnerKey: owner, PeriodKind: store.PeriodSinceLast}, 1)
		if err != nil || !created {
			t.Fatalf("%s: create %v %v", c.name, r0, err)
		}
		for i := 0; i < 200; i++ {
			r, _ := e.st.GetRun(e.ctx, "r1")
			if r.State == c.stop {
				break
			}
			if _, err := e.eng.Tick(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		held, _ := e.st.GetRun(e.ctx, "r1")
		if held.State != c.stop {
			t.Fatalf("%s: did not reach %s: %s", c.name, c.stop, held.State)
		}
		if c.inject != nil {
			c.inject(e)
		}
		_, _ = e.st.DB.Exec(`UPDATE runs SET created_ms=? WHERE id='r1'`, store.Now()-25*time.Hour.Milliseconds())
		if cs, err := e.st.Cleanup(e.ctx, store.Retention{MaxRun: 24 * time.Hour}); err != nil || cs.RunsExpired != 1 {
			t.Fatalf("%s: cleanup %+v %v", c.name, cs, err)
		}
		// the worker that held the run finishes its step
		if err := e.eng.Step(e.ctx, held); err != nil {
			t.Errorf("%s: step after cancel: %v", c.name, err)
		}
		if did, err := e.eng.Tick(e.ctx); err != nil || did {
			t.Errorf("%s: tick after cancel: %v %v", c.name, did, err)
		}
		r, _ := e.st.GetRun(e.ctx, "r1")
		if !r.Expired() || r.Error.String != store.ErrExpired || r.ResultJSON.Valid {
			t.Errorf("%s: run %+v", c.name, r)
		}
		for _, tb := range []string{"run_notes", "run_chunks", "run_followees"} {
			var n int
			_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM ` + tb).Scan(&n)
			if n != 0 {
				t.Errorf("%s: %s keeps %d rows", c.name, tb, n)
			}
		}
		// no DM about the cancellation (user decision 2026-11-28 22:31),
		// not even after more work and cleanups
		for i := 0; i < 3; i++ {
			if _, err := e.eng.Tick(e.ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := e.st.Cleanup(e.ctx, store.Retention{MaxRun: 24 * time.Hour}); err != nil {
				t.Fatal(err)
			}
		}
		if e.f.dmCount() != 0 {
			t.Errorf("%s: %d DMs: %v", c.name, e.f.dmCount(), e.f.dms)
		}
		if r, _ := e.st.GetRun(e.ctx, "r1"); r.DMState != "" {
			t.Errorf("%s: dm_state %q", c.name, r.DMState)
		}
		// slot freed, cap (1 a day) not used up by the cancelled run
		r2, created, err := e.st.CreateRunOnce(e.ctx, store.Run{ID: "r2", AccountID: e.accID, OwnerKey: owner, TriggerKind: "bot"}, 1)
		if err != nil || !created || r2.ID != "r2" {
			t.Errorf("%s: new run %v %v %v", c.name, r2, created, err)
		}
	}
}
