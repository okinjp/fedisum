package pipeline_test

import (
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// tickUntil ticks the engine until run id reaches state.
func (e *env) tickUntil(id, state string) {
	e.t.Helper()
	for i := 0; i < 200; i++ {
		r, err := e.st.GetRun(e.ctx, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if r.State == state {
			return
		}
		if _, err := e.eng.Tick(e.ctx); err != nil {
			e.t.Fatal(err)
		}
		_, _ = e.st.DB.Exec(`UPDATE runs SET next_ms=0 WHERE id=?`, id)
	}
	e.t.Fatalf("run %s never reached %s", id, state)
}

// Regression (leak audit 2026-12-08): a run that ends without its summary
// made here (failed, or deleted with its owner) drops its usage entry in
// the step that ends it.
func TestUsageDroppedWhenRunEnds(t *testing.T) {
	for _, c := range []struct {
		name  string
		end   func(e *env)
		state string // "" = deleted
	}{
		{"failed", func(e *env) {
			// a token that cannot be decrypted: errSetup, failed at once
			_, _ = e.st.DB.Exec(`UPDATE account_tokens SET token_enc='garbage'`)
			_, _ = e.st.DB.Exec(`UPDATE accounts SET token_enc='garbage'`)
		}, store.StateFailed},
		{"owner deleted", func(e *env) {
			_, _ = e.st.DB.Exec(`DELETE FROM accounts`)
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, envOpt{})
			e.f.tl = notes(30, "n")
			e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
			e.tickUntil("r1", store.StateReducing)
			if e.eng.UsageLen() != 1 {
				t.Fatalf("usage entries after map: %d", e.eng.UsageLen())
			}
			c.end(e)
			if _, err := e.eng.Tick(e.ctx); err != nil {
				t.Fatal(err)
			}
			r, err := e.st.GetRun(e.ctx, "r1")
			if c.state == "" && err == nil || c.state != "" && (err != nil || r.State != c.state) {
				t.Fatalf("run: %v %v", r, err)
			}
			if n := e.eng.UsageLen(); n != 0 {
				t.Errorf("usage entries left: %d", n)
			}
		})
	}
}
