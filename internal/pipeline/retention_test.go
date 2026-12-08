package pipeline_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The saved result never holds a note's text: only a URL and an excerpt of
// at most excerpt_chars (+ "…"), the CW text for a CW note, with @ # $[
// defused. Long notes, CW notes, followers-only notes (local LLM) and
// mentions alike. The run's intermediate data is gone once it is done.
func TestResultKeepsOnlyExcerpts(t *testing.T) {
	e := newEnv(t, envOpt{
		policy:    norm.Policy{IncludeHome: true, IncludeFollowers: true},
		providers: []llm.ProviderConfig{{Name: "local", Model: "m", MaxInputTokens: 20000, Local: true}},
	})
	long := "長文の書き出し@alice #tag $[x2 big] " + strings.Repeat("あ", 60) + "LONGTAIL" + strings.Repeat("い", 2900)
	cw := note("n00008", 2*time.Minute, "dave", "CWBODY 犯人はこの人でした "+strings.Repeat("う", 100), "public")
	cw["cw"] = "ネタバレ注意"
	cwEmpty := note("n00007", 3*time.Minute, "dave", "CWBODY2 中身", "public")
	cwEmpty["cw"] = ""
	e.f.tl = []map[string]any{
		note("n00009", time.Minute, "carol", long, "public"),
		cw, cwEmpty,
		note("n00006", 4*time.Minute, "erin", "フォロワー限定の書き出し "+strings.Repeat("え", 80)+"FOLLOWTAIL", "followers"),
	}
	mcw := note("m00009", time.Minute, "bob", "MENTIONCWBODY", "public")
	mcw["cw"] = "注意"
	e.f.mentions = []map[string]any{
		mcw,
		note("m00008", 2*time.Minute, "bob", "@alice メンションの書き出し "+strings.Repeat("お", 80)+"MENTIONTAIL", "public"),
	}
	e.eng.Opt.ExcerptChars = 20
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r == nil || r.State != store.StateDone {
		t.Fatalf("run %+v", r)
	}
	raw := r.ResultJSON.String
	for _, secret := range []string{"LONGTAIL", "CWBODY", "犯人", "FOLLOWTAIL", "MENTIONCWBODY", "MENTIONTAIL", "\"match\"", "\"text\"", "#tag", "$["} {
		if strings.Contains(raw, secret) {
			t.Errorf("result holds %q: %s", secret, raw)
		}
	}
	res := result(t, r)
	if res.Version != pipeline.ResultVersion {
		t.Errorf("version %d", res.Version)
	}
	got := map[string]pipeline.NoteRef{}
	for _, tp := range res.Topics {
		for _, n := range tp.Notes {
			got[n.URL[strings.LastIndex(n.URL, "/")+1:]] = n
		}
	}
	for _, m := range res.Mentions {
		got[m.URL[strings.LastIndex(m.URL, "/")+1:]] = m
	}
	want := map[string]struct {
		excerpt string
		cw      bool
	}{
		"n00009": {"長文の書き出し＠alice ＃tag b…", false},
		"n00008": {"ネタバレ注意", true},
		"n00007": {"(CW)", true},
		"n00006": {"フォロワー限定の書き出し えええええええ…", false},
		"m00009": {"注意", true},
		"m00008": {"＠alice メンションの書き出し おお…", false},
	}
	for id, w := range want {
		n, ok := got[id]
		if !ok {
			t.Errorf("%s missing from the result", id)
			continue
		}
		if n.Excerpt != w.excerpt || n.CW != w.cw || n.URL == "" {
			t.Errorf("%s: %+v, want excerpt %q cw %v", id, n, w.excerpt, w.cw)
		}
		if utf8.RuneCountInString(n.Excerpt) > 21 {
			t.Errorf("%s: excerpt too long: %q", id, n.Excerpt)
		}
	}
	for _, tb := range []string{"run_notes", "run_chunks"} {
		var c int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM ` + tb).Scan(&c)
		if c != 0 {
			t.Errorf("%s keeps %d rows after the run", tb, c)
		}
	}
}

// Unregistering while a run is in progress: the run, its intermediate data
// and the account go at once; the worker that holds the run stops at its
// next step without leaving rows behind or sending anything.
func TestDeleteAccountMidRun(t *testing.T) {
	for _, stop := range []string{store.StateMentions, store.StateMapping, store.StateDelivering} {
		e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})
		e.f.tl = notes(150, "n")
		e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
		for i := 0; i < 200; i++ {
			r, _ := e.st.GetRun(e.ctx, "r1")
			if r.State == stop {
				break
			}
			if _, err := e.eng.Tick(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		// the step in flight: a worker loaded the run before the delete
		held, _ := e.st.GetRun(e.ctx, "r1")
		if held.State != stop {
			t.Fatalf("did not reach %s: %s", stop, held.State)
		}
		if err := e.st.DeleteAccount(e.ctx, e.accID); err != nil {
			t.Fatal(err)
		}
		if err := e.eng.Step(e.ctx, held); err != nil {
			t.Errorf("%s: step after delete: %v", stop, err)
		}
		for i := 0; i < 5; i++ {
			if did, err := e.eng.Tick(e.ctx); err != nil || did {
				t.Errorf("%s: tick after delete: %v %v", stop, did, err)
			}
		}
		for _, q := range []string{`SELECT COUNT(*) FROM runs`, `SELECT COUNT(*) FROM run_notes`, `SELECT COUNT(*) FROM run_chunks`, `SELECT COUNT(*) FROM accounts`} {
			var n int
			_ = e.st.DB.QueryRow(q).Scan(&n)
			if n != 0 {
				t.Errorf("%s: %s = %d", stop, q, n)
			}
		}
		if e.f.dmCount() > 0 && stop != store.StateDelivering {
			t.Errorf("%s: DM sent for a deleted run", stop)
		}
	}
}

// Results saved before 2026-11-28 are rewritten without note texts; an
// unreadable one is deleted; current ones are left alone.
func TestMigrateResults(t *testing.T) {
	e := newEnv(t, envOpt{})
	mk := func(id, js string) {
		_ = e.st.CreateRun(e.ctx, store.Run{ID: id, AccountID: e.accID})
		_ = e.st.Finish(e.ctx, id, "p"+id, "{}", js)
		_ = e.st.Advance(e.ctx, id, store.StateDone, nil, 0)
	}
	mk("old", `{"run_id":"old","mode":"passive","headline":"h","topics":[{"title":"t","summary":"s","importance":3,
	  "notes":[{"id":"x1","url":"https://h/notes/x1","author":"@a","acct":"a@h","match":"CWTEXT\nSECRETBODY `+strings.Repeat("z", 500)+`","renoted_by":["b@h"],"channel":"c1"}]}],
	  "notable":[{"note":{"id":"x1","url":"https://h/notes/x1","author":"@a","acct":"a@h","match":"SECRETBODY"},"reason":"r"}],"mentions":[]}`)
	mk("active", `{"run_id":"active","headline":"h","topics":[],"notable":null,
	  "mentions":[{"id":"m1","url":"https://h/notes/m1","author":"@b","text":"@alice こんにちは `+strings.Repeat("y", 150)+`MTAIL"},
	              {"id":"m2","url":"https://h/notes/m2","author":"@c","text":"[CW: ネタバレ]"}]}`)
	mk("broken", `{"topics":"nope"`)
	mk("badshape", `{"topics":[{"notes":[1]}]}`)
	mk("current", `{"version":2,"headline":"keep me","topics":[]}`)

	ms, err := pipeline.MigrateResults(e.ctx, e.st, 10)
	if err != nil || ms.Converted != 2 || ms.Deleted != 2 {
		t.Fatalf("%+v %v", ms, err)
	}
	get := func(id string) *store.Run {
		r, _ := e.st.GetRun(e.ctx, id)
		return r
	}
	for _, id := range []string{"old", "active"} {
		raw := get(id).ResultJSON.String
		for _, s := range []string{"SECRETBODY", "CWTEXT", "MTAIL", `"match"`, `"text"`, `"id":"x1"`, "@alice"} {
			if strings.Contains(raw, s) {
				t.Errorf("%s keeps %q: %s", id, s, raw)
			}
		}
	}
	var p pipeline.Result
	_ = json.Unmarshal([]byte(get("old").ResultJSON.String), &p)
	n := p.Topics[0].Notes[0]
	if p.Version != 2 || n.URL != "https://h/notes/x1" || n.Excerpt != "" || p.Notable[0].Note.URL == "" {
		t.Errorf("old: %+v", p)
	}
	for _, s := range []string{`"mode"`, `"acct"`, `"channel"`, `"renoted_by"`} {
		if strings.Contains(get("old").ResultJSON.String, s) {
			t.Errorf("old keeps %s: %s", s, get("old").ResultJSON.String)
		}
	}
	var a pipeline.Result
	_ = json.Unmarshal([]byte(get("active").ResultJSON.String), &a)
	if len(a.Mentions) != 2 || a.Mentions[0].Excerpt != "＠alice こんに…" || a.Mentions[1].Excerpt != "ネタバレ" || !a.Mentions[1].CW {
		t.Errorf("active: %+v", a.Mentions)
	}
	for _, id := range []string{"broken", "badshape"} {
		if r := get(id); r.ResultJSON.Valid || !r.ResultExpired() {
			t.Errorf("%s not deleted", id)
		}
	}
	if get("current").ResultJSON.String != `{"version":2,"headline":"keep me","topics":[]}` {
		t.Error("current result rewritten")
	}
	// idempotent
	if ms, err := pipeline.MigrateResults(e.ctx, e.st, 0); err != nil || ms.Converted+ms.Deleted != 0 {
		t.Errorf("second run: %+v %v", ms, err)
	}
}
