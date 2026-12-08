package bot

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// LimitsFunc is read when a run starts (serve reloads it on SIGHUP): a run
// started before a change keeps its period, the next one gets the new cap.
func TestLimitsFuncReload(t *testing.T) {
	ctx := context.Background()
	p := newBotTestEnv(t)
	var maxDays atomic.Int64
	maxDays.Store(7)
	p.b.LimitsFunc = func() pipeline.Limits { return pipeline.Limits{MaxPeriodDays: int(maxDays.Load()), RunsPerDay: 5} }
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	enc, _ := box.Seal("tok")
	for _, u := range []string{"dave", "erin"} {
		if _, err := p.st.UpsertAccount(ctx, store.Account{ID: "acc-" + u, Host: p.b.Host, RemoteUserID: u, Username: u, TokenEnc: enc}); err != nil {
			t.Fatal(err)
		}
	}
	period := func(acc string) time.Duration {
		t.Helper()
		run, err := p.st.ActiveRun(ctx, acc)
		if err != nil {
			t.Fatal(err)
		}
		return time.Duration(run.UntilMs-run.SinceMs) * time.Millisecond
	}
	near := func(got, want time.Duration) bool { d := got - want; return d > -time.Second && d < time.Second }

	p.f.mention("m700", "dave", "dave", "@sum 30日 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	maxDays.Store(2) // "reload"
	p.f.mention("m701", "erin", "erin", "@sum 30日 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := period("acc-dave"); !near(got, 7*24*time.Hour) {
		t.Errorf("run started before the change: %v, want 7d", got)
	}
	if got := period("acc-erin"); !near(got, 2*24*time.Hour) {
		t.Errorf("run started after the change: %v, want 2d", got)
	}
}
