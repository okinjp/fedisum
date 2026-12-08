package admin

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRuns(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	r, err := BuildRuns(ctx, e, RunsOptions{Since: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, r)
	var ids []string
	for _, x := range r.Runs {
		ids = append(ids, x.ID+":"+x.Phase)
	}
	// newest first; the 40-day-old failure is outside the window
	if got := strings.Join(ids, ","); got != "r-map:running,r-pas:deferred,r-done:done,r-fail:failed" {
		t.Errorf("runs: %s\n%s", got, tb)
	}
	if r.Runs[1].Owner != "@carol@mi.example" || r.Runs[1].Kind != "passive" || r.Runs[3].ErrorKind != "server_5xx" || r.Runs[3].DM != "unresolved" {
		t.Errorf("rows: %+v", r.Runs)
	}
	if r.Runs[2].DurationSec != 600 {
		t.Errorf("took %d", r.Runs[2].DurationSec)
	}
	for state, want := range map[string]int{"failed": 1, "unfinished": 2, "mapping": 1, "done": 1} {
		r, err := BuildRuns(ctx, e, RunsOptions{Since: 24 * time.Hour, State: state})
		if err != nil || len(r.Runs) != want {
			t.Errorf("-state %s: %d runs, %v", state, len(r.Runs), err)
		}
	}
	if r, _ := BuildRuns(ctx, e, RunsOptions{Since: 60 * 24 * time.Hour, Limit: 2}); len(r.Runs) != 2 || !r.Truncated {
		t.Errorf("limit: %d %v", len(r.Runs), r.Truncated)
	}
	e.Redact, e.RedactKey = true, NewRedactKey(nil)
	r, _ = BuildRuns(ctx, e, RunsOptions{Since: 24 * time.Hour})
	if tb, jb := render(t, r); strings.Contains(tb+jb, "alice") || strings.Contains(tb+jb, "carol") {
		t.Errorf("-redact shows a user:\n%s", tb)
	}
}

func TestRunShow(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	d, err := BuildRunDetail(ctx, e, "r-map")
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, d)
	if d.Chunks == nil || d.Chunks.Total != 2 || d.Chunks.Done != 1 || d.Chunks.Notes != 5 || d.Notes["tl"] != 1 || d.Excluded != 1 || d.LeaseUntil == nil {
		t.Errorf("progress: %+v %+v\n%s", d.Chunks, d.Notes, tb)
	}
	if d.Counted == nil || !*d.Counted || d.Stats["fetched"] != float64(420) {
		t.Errorf("counted %v stats %v", d.Counted, d.Stats)
	}
	d, err = BuildRunDetail(ctx, e, "r-fail")
	if err != nil {
		t.Fatal(err)
	}
	render(t, d) // the reply excerpt of the error is left out
	if !strings.HasSuffix(d.Error, "(body omitted)") || d.Chunks != nil || *d.Counted {
		t.Errorf("failed run: %+v", d)
	}
	d, err = BuildRunDetail(ctx, e, "r-pas")
	if err != nil {
		t.Fatal(err)
	}
	render(t, d)
	if d.Followees == nil || d.Followees.Total != 2 || d.Followees.Fetched != 1 || d.ErrorKind != "llm_budget" || d.Next == nil {
		t.Errorf("passive run: %+v", d)
	}
	if _, err := BuildRunDetail(ctx, e, "nope"); err == nil {
		t.Error("unknown run")
	}
}

func TestLLM(t *testing.T) {
	e := testEnv(t)
	l, err := BuildLLM(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, l)
	p := l.Providers
	if !p[0].Blocked || p[0].Fails != 2 || p[1].Blocked || p[1].Reasoning != "low" || p[1].ReasoningPreset || p[0].KeyEnv != "MISTRAL_API_KEY" || p[0].Host != "api.mistral.example" {
		t.Errorf("providers: %+v\n%s", p, tb)
	}
	if strings.Join(l.Order["map"], ",") != "mistral,groq" || strings.Join(l.Order["reduce"], ",") != "mistral" || l.Waiting != 1 || l.Backlog != 2 {
		t.Errorf("order %v waiting %d backlog %d", l.Order, l.Waiting, l.Backlog)
	}
}
