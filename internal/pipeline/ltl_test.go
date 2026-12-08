package pipeline_test

import (
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A local-timeline run (Misskey notes/local-timeline): notes from
// people the user does not follow, home-visibility notes included,
// bot/#nobot excluded as usual, mentions still shown separately, and
// the home timeline's "since the last summary" mark does not move.
func TestLocalTimelineMisskey(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(3, "h") // must not be read
	e.f.ltl = []map[string]any{
		note("l0005", time.Minute, "carol", "ローカルの話題その1、フォロー外の人の投稿です", "public"),
		note("l0004", 2*time.Minute, "dave", "ローカル限定の話題その2、ホーム可視性です", "home"),
		note("l0003", 3*time.Minute, "quiet", "ローカルの話題その3、#nobot の人の投稿です", "public"),
		note("l0002", 4*time.Minute, "carol", "ローカルの話題その4、もうひとつの投稿です", "public"),
	}
	e.f.desc["quiet"] = "hello #nobot"
	e.f.mentions = []map[string]any{
		note("m0001", time.Minute, "carol", "@alice ローカルの件で聞きたいことがあります", "public"),
	}
	// a "since the last summary" mark the local run must not move
	mark := base.Add(-48 * time.Hour).UnixMilli()
	if err := e.st.SetLastUntil(e.ctx, e.accID, mark); err != nil {
		t.Fatal(err)
	}
	acc, err := e.st.GetAccount(e.ctx, e.accID)
	if err != nil {
		t.Fatal(err)
	}
	run, p, created, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, base.UnixMilli(), store.TargetLTL)
	if err != nil || !created {
		t.Fatalf("start: %v created=%v", err, created)
	}
	if run.Target != store.TargetLTL {
		t.Errorf("target %q", run.Target)
	}
	// no explicit period: the last 24 hours, not "since the last summary"
	if p.Kind != store.PeriodExplicit || p.Until-p.Since != (24*time.Hour).Milliseconds() {
		t.Errorf("period %+v", p)
	}
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Target != store.TargetLTL {
		t.Errorf("result target %q", res.Target)
	}
	if len(res.Sources) != 1 || res.Sources[0].Key != "ltl" || res.Sources[0].Label != "ローカル" ||
		res.Sources[0].Fetched != 4 || res.Sources[0].Summarized != 3 {
		t.Errorf("sources %+v", res.Sources)
	}
	if res.Stats.Fetched != 4 || res.Stats.Summarized != 3 || res.Stats.ExcludedBot != 1 {
		t.Errorf("stats %+v", res.Stats)
	}
	if len(res.Mentions) != 1 {
		t.Errorf("mentions %+v", res.Mentions)
	}
	e.f.mu.Lock()
	ltlCalls, tlCalls := e.f.calls["/api/notes/local-timeline"], e.f.calls["/api/notes/timeline"]
	e.f.mu.Unlock()
	if ltlCalls == 0 || tlCalls != 0 {
		t.Errorf("calls local=%d home=%d", ltlCalls, tlCalls)
	}
	rows, err := e.st.RunSources(e.ctx, run.ID)
	if err != nil || len(rows) != 1 || rows[0].State != store.SourceDone || rows[0].Fetched != 4 {
		t.Errorf("run_sources %+v %v", rows, err)
	}
	acc, _ = e.st.GetAccount(e.ctx, e.accID)
	if !acc.LastUntilMs.Valid || acc.LastUntilMs.Int64 != mark {
		t.Errorf("last_until moved: %v, want %d", acc.LastUntilMs, mark)
	}
}

// both cannot be started until the allocation stage.
func TestBothNotYet(t *testing.T) {
	e := newEnv(t, envOpt{})
	acc, err := e.st.GetAccount(e.ctx, e.accID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, 0, store.TargetBoth); err != pipeline.ErrTargetNotYet {
		t.Errorf("both start: %v", err)
	}
}
