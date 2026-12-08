package pipeline_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A both run reads home and local, merges the overlap (a URI-less
// local post seen through both is one note), counts two slots, and
// does not move the home mark.
func TestBothMisskey(t *testing.T) {
	e := newEnv(t, envOpt{})
	shared := note("s0001", time.Minute, "carol", "両方に出るローカルの話題です、重なります", "public")
	e.f.tl = []map[string]any{shared,
		note("h0001", 2*time.Minute, "dave", "ホームだけの話題です、フォロー先の投稿", "public")}
	e.f.ltl = []map[string]any{shared,
		note("l0001", 3*time.Minute, "erin", "ローカルだけの話題です、フォロー外の投稿", "public")}
	e.f.mentions = []map[string]any{
		note("m0001", time.Minute, "carol", "@alice 両方の件で聞きたいことがあります", "public"),
	}
	mark := base.Add(-48 * time.Hour).UnixMilli()
	if err := e.st.SetLastUntil(e.ctx, e.accID, mark); err != nil {
		t.Fatal(err)
	}
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	run, p, created, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, base.UnixMilli(), store.TargetBoth)
	if err != nil || !created {
		t.Fatalf("start: %v created=%v", err, created)
	}
	if p.Until-p.Since != (24 * time.Hour).Milliseconds() {
		t.Errorf("period %+v, want the last 24 hours", p)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 2 {
		t.Errorf("used %d, want 2 slots secured at start", u)
	}
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Target != store.TargetBoth || len(res.Sources) != 2 {
		t.Fatalf("target %q sources %+v", res.Target, res.Sources)
	}
	// 4 sightings, 1 overlap merged, 3 summarized
	if res.Stats.Fetched != 4 || res.Stats.Deduped != 1 || res.Stats.Summarized != 3 {
		t.Errorf("stats %+v", res.Stats)
	}
	for _, ss := range res.Sources {
		if ss.Fetched != 2 || ss.Summarized != 2 || ss.Failed {
			t.Errorf("source %+v", ss)
		}
	}
	if len(res.Mentions) != 1 {
		t.Errorf("mentions %+v (separate frame, as usual)", res.Mentions)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 2 {
		t.Errorf("used after done %d, want 2", u)
	}
	acc, _ = e.st.GetAccount(e.ctx, e.accID)
	if acc.LastUntilMs.Int64 != mark {
		t.Errorf("last_until moved: %v", acc.LastUntilMs)
	}
	// with one slot left, both cannot start
	run2, _, created, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, base.UnixMilli(), store.TargetBoth)
	if created || run2 != nil || err == nil {
		t.Errorf("both with one slot left: run=%v created=%v err=%v", run2, created, err)
	}
}

// One source failing (a permission refusal, then a server error
// that does not heal) makes a partial summary with a warning in
// the result and the DM, and no quota refund. Every source
// failing fails the run and refunds both slots.
func TestBothPartialSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"forbidden", 403},
		{"server error", 500},
	} {
		e := newEnv(t, envOpt{})
		e.f.tl = notes(3, "h")
		e.f.ltl = notes(3, "l")
		e.f.fail("/api/notes/local-timeline", -1, tc.status, "NO_PERMISSION")
		acc, _ := e.st.GetAccount(e.ctx, e.accID)
		owner := store.OwnerKey(e.host, acc.RemoteUserID)
		run, _, created, err := pipeline.StartActive(e.ctx, e.st, acc,
			pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, base.UnixMilli(), store.TargetBoth)
		if err != nil || !created {
			t.Fatalf("%s: start %v created=%v", tc.name, err, created)
		}
		r := e.drive(run.ID, true)
		if r.State != store.StateDone {
			t.Fatalf("%s: state %s err %s", tc.name, r.State, r.Error.String)
		}
		res := result(t, r)
		var home, local *pipeline.SourceStat
		for i := range res.Sources {
			switch res.Sources[i].Key {
			case "htl":
				home = &res.Sources[i]
			case "ltl":
				local = &res.Sources[i]
			}
		}
		if home == nil || local == nil || home.Failed || !local.Failed || local.Error == "" {
			t.Errorf("%s: sources %+v", tc.name, res.Sources)
		}
		if res.Stats.Summarized != 3 {
			t.Errorf("%s: summarized %d, want the home 3", tc.name, res.Stats.Summarized)
		}
		if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 2 {
			t.Errorf("%s: used %d, want 2 (partial success: no refund)", tc.name, u)
		}
		e.f.mu.Lock()
		dm := ""
		if len(e.f.dms) > 0 {
			dm, _ = e.f.dms[len(e.f.dms)-1]["text"].(string)
		}
		e.f.mu.Unlock()
		if !strings.Contains(dm, "ローカルの取得に失敗したため") {
			t.Errorf("%s: dm %q lacks the partial note", tc.name, dm)
		}
		rows, _ := e.st.RunSources(e.ctx, run.ID)
		for _, row := range rows {
			if row.SourceKey == "ltl" && row.State != store.SourceFailed {
				t.Errorf("%s: ltl row %+v", tc.name, row)
			}
		}
	}

	// every source failing: the run fails and both slots refund
	e := newEnv(t, envOpt{})
	e.f.tl = notes(3, "h")
	e.f.ltl = notes(3, "l")
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL")
	e.f.fail("/api/notes/local-timeline", -1, 500, "INTERNAL")
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	owner := store.OwnerKey(e.host, acc.RemoteUserID)
	run, _, _, err := pipeline.StartActive(e.ctx, e.st, acc,
		pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}, nil, 0, base.UnixMilli(), store.TargetBoth)
	if err != nil {
		t.Fatal(err)
	}
	r := e.drive(run.ID, true)
	if r.State != store.StateFailed {
		t.Fatalf("all failed: state %s", r.State)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, owner, 3); u != 0 {
		t.Errorf("used %d, want 0 (both slots refunded)", u)
	}
}

// An overflowing run is allocated and thinned in screening, and
// the counts land in the result statistics. (The fetch caps make
// this unreachable in normal runs; the notes are planted directly,
// as a lowered max_notes or an import could produce.)
func TestBothAllocationStats(t *testing.T) {
	e := newEnv(t, envOpt{maxNotes: 10}) // total cap 20, guarantee 10 each
	until := base
	since := base.Add(-24 * time.Hour)
	if err := e.st.CreateRun(e.ctx, store.Run{ID: "alloc1", AccountID: e.accID, Target: store.TargetBoth,
		SinceMs: since.UnixMilli(), UntilMs: until.UnixMilli(),
		OwnerKey: store.OwnerKey(e.host, "me"), PeriodKind: store.PeriodExplicit}); err != nil {
		t.Fatal(err)
	}
	var rows []store.RunNote
	for i := 0; i < 30; i++ { // 15 per source over the day
		for _, src := range []string{"htl", "ltl"} {
			id := fmt.Sprintf("%s%03d", src, i)
			nn := norm.NormNote{ID: id, CreatedMs: since.Add(time.Duration(i) * 45 * time.Minute).UnixMilli(),
				AuthorID: "carol", Author: "@carol", Text: "配分の対象になる長めのノートです " + id,
				Vis: "public", URL: "https://h.example/notes/" + id, Sources: []string{src}}
			j, _ := json.Marshal(nn)
			rows = append(rows, store.RunNote{NoteID: id, SourceKey: src, Kind: "tl",
				CreatedMs: nn.CreatedMs, AuthorID: "carol", NormJSON: string(j)})
		}
	}
	if err := e.st.PutNotes(e.ctx, "alloc1", rows); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Advance(e.ctx, "alloc1", store.StateScreening, nil, 0); err != nil {
		t.Fatal(err)
	}
	r := e.drive("alloc1", true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Stats.Summarized != 20 || res.Stats.AllocatedOut != 40 || res.Stats.Thinned != 40 {
		t.Errorf("stats %+v, want summarized 20 allocated_out/thinned 40", res.Stats)
	}
	for _, ss := range res.Sources {
		if ss.Summarized < 10 {
			t.Errorf("source %+v below its guarantee of 10", ss)
		}
	}
}
