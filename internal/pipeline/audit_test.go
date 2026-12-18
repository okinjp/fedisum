package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/okinjp/fedisum/internal/llm"
	"github.com/okinjp/fedisum/internal/misskey"
	"github.com/okinjp/fedisum/internal/norm"
	"github.com/okinjp/fedisum/internal/pipeline"
	"github.com/okinjp/fedisum/internal/store"
)

// Privacy rules end to end: specified notes are never summarized, home is
// left out with include_home=false, a CW note gives only its label, and a
// chunk with followers-only notes goes to the local provider only; the
// result is then marked private (the page requires login).
func TestPrivacyRules(t *testing.T) {
	e := newEnv(t, envOpt{
		policy: norm.Policy{IncludeHome: false, IncludeFollowers: true},
		providers: []llm.ProviderConfig{
			{Name: "remote", Model: "m", MaxInputTokens: 6000},
			{Name: "local", Model: "m", MaxInputTokens: 6000, Local: true},
		}})
	cw := note("n00007", 7*time.Minute, "carol", "犯人はCWBODYだった", "public")
	cw["cw"] = "ネタバレ"
	e.f.tl = []map[string]any{
		note("n00009", time.Minute, "carol", "公開ノート、エディタの話をしています", "public"),
		note("n00008", 2*time.Minute, "dave", "HOMETEXT ホーム公開のノートです", "home"),
		cw,
		note("n00006", 3*time.Minute, "erin", "FOLLOWERSTEXT フォロワー限定のノート", "followers"),
		note("n00005", 4*time.Minute, "fred", "SPECIFIEDTEXT ダイレクトのノート", "specified"),
		note("n00004", 5*time.Minute, "carol", "もうひとつの公開ノートです", "public"),
	}
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r.State != store.StateDone {
		t.Fatalf("state %s %s", r.State, r.Error.String)
	}
	sawFollowers := false
	for _, c := range e.lm.calls {
		for _, secret := range []string{"HOMETEXT", "SPECIFIEDTEXT", "CWBODY"} {
			if strings.Contains(c.user, secret) {
				t.Errorf("%s reached provider %s", secret, c.provider)
			}
		}
		if c.provider == "remote" {
			t.Errorf("a run with followers-only notes used the non-local provider: %q", c.user)
		}
		if strings.Contains(c.user, "FOLLOWERSTEXT") {
			sawFollowers = true
		}
	}
	if !sawFollowers {
		t.Error("followers note should reach the local provider")
	}
	res := result(t, r)
	if res.Private == nil || !*res.Private || res.Stats.ExcludedPrivate != 2 || res.RunID != "r1" || res.Lang != "ja" {
		t.Errorf("result: private=%v stats=%+v", res.Private, res.Stats)
	}
}

// A revoked user token (401) with no other device's token left fails the
// run at once, tells the user once that the link is gone (with the login
// link), and then deletes the account with all its
// runs, results, intermediate data and login sessions (spec "保持").
func TestUserTokenRevoked(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.fail("/api/i", -1, 401, "AUTHENTICATION_FAILED")
	e.botRun("r0", base.Add(-2*time.Hour), base.Add(-time.Hour), store.PeriodSinceLast)
	_ = e.st.Advance(e.ctx, "r0", store.StateDone, nil, 0)
	_ = e.st.ReplaceResult(e.ctx, "r0", `{"version":2}`)
	_ = e.st.CreateWebSession(e.ctx, "sess", e.accID, time.Hour)
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	if r := e.drive("r1", false); r != nil {
		t.Fatalf("run kept: %s %q", r.State, r.Error.String)
	}
	if len(e.f.dms) != 1 || !strings.Contains(e.f.dms[0]["text"].(string), "連携が切れたため") || !strings.Contains(e.f.dms[0]["text"].(string), "https://sum.example/?host=") {
		t.Errorf("dm: %v", e.f.dms)
	}
	if _, err := e.st.GetAccount(e.ctx, e.accID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("account kept: %v", err)
	}
	for _, q := range []string{`SELECT COUNT(*) FROM runs`, `SELECT COUNT(*) FROM run_notes`, `SELECT COUNT(*) FROM run_chunks`, `SELECT COUNT(*) FROM web_sessions`} {
		var n int
		if err := e.st.DB.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s = %d %v", q, n, err)
		}
	}
}

// A 403 (a missing permission) is not a revoked token: the run fails with
// the re-register notice, but the account stays.
func TestUserToken403KeepsAccount(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.fail("/api/i", -1, 403, "PERMISSION_DENIED")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r == nil || r.State != store.StateFailed || !strings.Contains(r.Error.String, "user token rejected") || r.Attempts != 1 {
		t.Fatalf("run: %+v", r)
	}
	if _, err := e.st.GetAccount(e.ctx, e.accID); err != nil {
		t.Errorf("account deleted on 403: %v", err)
	}
}

// A rejected bot token is recorded as such (not as the user's token) and no
// DM is attempted again.
func TestBotTokenRevoked(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.f.fail("/api/notes/create", -1, 401, "AUTHENTICATION_FAILED")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r.State != store.StateFailed || !strings.Contains(r.Error.String, "bot token rejected") {
		t.Fatalf("run: %s %q", r.State, r.Error.String)
	}
}

// A step that keeps failing gives up after 5 attempts with one generic DM.
func TestFiveFailures(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL_ERROR")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateFailed || r.Attempts != 5 || e.f.calls["/api/notes/timeline"] != 5 {
		t.Fatalf("run %s attempts=%d calls=%d", r.State, r.Attempts, e.f.calls["/api/notes/timeline"])
	}
	if len(e.f.dms) != 1 || !strings.Contains(e.f.dms[0]["text"].(string), "作れませんでした") {
		t.Errorf("dm: %v", e.f.dms)
	}
	// failed runs do not count: a new run is accepted with a cap of 1
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	if _, _, created, err := pipeline.StartActive(e.ctx, e.st, acc, pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 1}, nil, 0, 0, store.TargetHTL); err != nil || !created {
		t.Errorf("after a failed run: %v %v", err, created)
	}
}

// Server errors (5xx) and timeouts are retried, not fatal.
func TestMisskey5xxRetried(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(30, "n")
	e.f.fail("/api/notes/timeline", 2, 503, "")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateDone {
		t.Fatalf("state %s %q", r.State, r.Error.String)
	}
	if res := result(t, r); res.Stats.Fetched != 30 {
		t.Errorf("fetched %d", res.Stats.Fetched)
	}
}

// Runs that can never proceed fail at once (errSetup).
func TestSetupErrors(t *testing.T) {
	e := newEnv(t, envOpt{noBot: true})
	_, _ = e.st.DB.Exec(`UPDATE accounts SET token_enc='garbage' WHERE id=?`, e.accID)
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "badtok", AccountID: e.accID, OwnerKey: "c"})
	for id, want := range map[string]string{"badtok": "decrypt"} {
		r := e.drive(id, false)
		if r.State != store.StateFailed || !strings.Contains(r.Error.String, want) {
			t.Errorf("%s: %s %q", id, r.State, r.Error.String)
		}
	}
	e.eng.Bot = misskey.New(e.host, "bottok")
	e.eng.Bot.Scheme = "http"
	// a run whose owner is gone (deleted while the run was created) is
	// deleted, and nobody is told
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "gone2", AccountID: "no-such-account", TriggerKind: "bot", OwnerKey: "d"})
	for _, id := range []string{"gone2"} {
		if r := e.drive(id, false); r != nil {
			t.Errorf("%s: kept as %s %q", id, r.State, r.Error.String)
		}
	}
	if len(e.f.dms) != 0 {
		t.Errorf("dm for a deleted owner: %v", e.f.dms)
	}
}

// Every provider failing with 5xx fails the step (retried, then the run);
// provider error bodies never reach runs.error.
func TestLLMAllFail(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.lm.status["x"] = 500
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateFailed || r.Attempts != 5 || strings.Contains(r.Error.String, "SECRET") || !strings.Contains(r.Error.String, "http 500") {
		t.Fatalf("run %s attempts=%d err=%q", r.State, r.Attempts, r.Error.String)
	}
}

// A 401 from the LLM provider defers the run (no failure) and tells the
// requester once that the summary is delayed.
func TestLLMKeyRejectedNotice(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.lm.status["x"] = 401
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	for i := 0; i < 30; i++ {
		if _, err := e.eng.Tick(e.ctx); err != nil {
			t.Fatal(err)
		}
		_, _ = e.st.DB.Exec(`UPDATE runs SET next_ms=0`)
		_, _ = e.st.DB.Exec(`UPDATE llm_state SET state='{"until":1,"disabled":true}'`) // keep "disabled" but let it retry
	}
	r, _ := e.st.GetRun(e.ctx, "r1")
	if r.State != store.StateMapping || r.Attempts != 0 || r.Notice != "delayed" {
		t.Fatalf("run: %s attempts=%d notice=%q err=%q", r.State, r.Attempts, r.Notice, r.Error.String)
	}
	n := 0
	for _, d := range e.f.dms {
		if strings.Contains(d["text"].(string), "遅れています") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("delay notices: %d (%v)", n, e.f.dms)
	}
}

// Re-running a step from a stale snapshot (a crash after the step's writes
// but before the next state was recorded) adds no duplicates and sends no
// second DM.
func TestResumeNoDuplicates(t *testing.T) {
	e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})
	e.f.tl = notes(250, "n")
	e.f.mentions = []map[string]any{note("m00002", time.Minute, "bob", "@alice 見た?", "public"), note("m00001", 2*time.Minute, "bob", "@alice ねえ", "public")}
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	for i := 0; i < 300; i++ {
		r, _ := e.st.GetRun(e.ctx, "r1")
		if r.State == store.StateDone || r.State == store.StateFailed {
			break
		}
		snap := *r
		if err := e.eng.Step(e.ctx, &snap); err != nil {
			t.Fatal(err)
		}
		again := *r
		if err := e.eng.Step(e.ctx, &again); err != nil {
			t.Fatal(err)
		}
	}
	r, _ := e.st.GetRun(e.ctx, "r1")
	if r.State != store.StateDone {
		t.Fatalf("state %s %q", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Stats.Fetched != 250 || res.Stats.Mentions != 2 {
		t.Errorf("duplicates: %+v", res.Stats)
	}
	if e.f.dmCount() != 1 {
		t.Errorf("dms: %d", e.f.dmCount())
	}
}

// Two workers (serve and a cron "work", each with its own DB handle) on one
// database run every step once: one DM, one map call per chunk, one reduce.
func TestTwoWorkers(t *testing.T) {
	e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})
	e.f.tl = notes(200, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	st2, err := store.Open(e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.DB.Close()
	engines := []*pipeline.Engine{e.eng, e.engine(st2, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})}
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	for _, eng := range engines {
		wg.Add(1)
		go func(eng *pipeline.Engine) {
			defer wg.Done()
			for ctx.Err() == nil {
				if _, err := eng.Tick(ctx); err != nil && ctx.Err() == nil {
					t.Error(err)
					return
				}
				if r, _ := e.st.GetRun(ctx, "r1"); r != nil && (r.State == store.StateDone || r.State == store.StateFailed) {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}(eng)
	}
	wg.Wait()
	r, _ := e.st.GetRun(e.ctx, "r1")
	if r.State != store.StateDone {
		t.Fatalf("state %s", r.State)
	}
	// chunks are deleted with the finished run: count them in a one-worker run
	one := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2500}}})
	one.f.tl = notes(200, "n")
	one.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	one.drive("r1", false)
	chunks := one.lm.count("map")
	if chunks < 2 {
		t.Fatalf("expected several chunks, got %d", chunks)
	}
	if e.f.dmCount() != 1 || e.lm.count("map") != chunks || e.lm.count("reduce") != 1 || e.f.calls["/api/notes/timeline"] != 3 {
		t.Errorf("dms=%d map=%d chunks=%d reduce=%d timeline=%d", e.f.dmCount(), e.lm.count("map"), chunks, e.lm.count("reduce"), e.f.calls["/api/notes/timeline"])
	}
}

// The period is [since, until): a note at until is left out, one at since
// is kept; the MaxNotes cap keeps the newest and marks the result
// truncated; mentions page and stop at 100.
func TestBoundaries(t *testing.T) {
	e := newEnv(t, envOpt{maxNotes: 3})
	until := base.Add(-time.Minute)
	since := base.Add(-10 * time.Minute)
	at := func(id string, ts time.Time) map[string]any {
		return note(id, base.Sub(ts), "carol", "境界のテストに使うノートです "+id, "public")
	}
	e.f.tl = []map[string]any{
		at("n00009", until),                        // = until: out
		at("n00008", until.Add(-time.Millisecond)), // in
		at("n00007", since.Add(5*time.Minute)),     // in
		at("n00006", since),                        // = since: in
		at("n00005", since.Add(-time.Millisecond)), // before since: stop
	}
	for i := 0; i < 130; i++ {
		e.f.mentions = append(e.f.mentions, note(fmt.Sprintf("m%05d", 99999-i), 2*time.Minute+time.Duration(i)*time.Second, "bob", "@alice やあ", "public"))
	}
	e.botRun("r1", since, until, store.PeriodSinceLast)
	r := e.drive("r1", false)
	res := result(t, r)
	got := map[string]bool{}
	for _, tp := range res.Topics {
		for _, n := range tp.Notes {
			got[path.Base(n.URL)] = true
		}
	}
	if res.Stats.Fetched != 3 || !res.Stats.Truncated || !got["n00008"] || !got["n00006"] || got["n00009"] || got["n00005"] {
		t.Errorf("fetched %+v notes %v", res.Stats, sortedKeys(got))
	}
	if res.Stats.Mentions != 100 || e.f.calls["/api/notes/mentions"] != 2 {
		t.Errorf("mentions %d calls %d", res.Stats.Mentions, e.f.calls["/api/notes/mentions"])
	}

	// MaxNotes 3 with 4 eligible: the 3 newest are kept
	e2 := newEnv(t, envOpt{maxNotes: 3})
	e2.f.tl = notes(10, "n")
	e2.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r2 := e2.drive("r2", false)
	if res := result(t, r2); res.Stats.Fetched != 3 || !res.Stats.Truncated {
		t.Errorf("cap: %+v", res.Stats)
	}
}

// Nothing to summarize: no LLM call; a map with no topics: no reduce call.
func TestEmptyResults(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = []map[string]any{note("n00002", time.Minute, "carol", "ok", "public"), note("n00001", 2*time.Minute, "dave", "秘密", "specified")}
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	quotaRow(e, "r1")
	r := e.drive("r1", false)
	if res := result(t, r); !strings.Contains(res.Headline, "ありませんでした") || len(e.lm.calls) != 0 {
		t.Errorf("empty: %q calls=%d", res.Headline, len(e.lm.calls))
	}
	if c := quotaCounted(e, "r1"); c != 0 {
		t.Errorf("empty run counted in runs_per_day: %d", c)
	}
	e2 := newEnv(t, envOpt{})
	e2.f.tl = notes(5, "n")
	e2.lm.emptyMap = true
	e2.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	quotaRow(e2, "r2")
	r2 := e2.drive("r2", false)
	if res := result(t, r2); !strings.Contains(res.Headline, "見つかりませんでした") || e2.lm.count("reduce") != 0 {
		t.Errorf("no topics: %q reduce=%d", res.Headline, e2.lm.count("reduce"))
	}
	if c := quotaCounted(e2, "r2"); c != 0 {
		t.Errorf("no-topic run counted in runs_per_day: %d", c)
	}
	e3 := newEnv(t, envOpt{})
	e3.f.tl = notes(5, "n")
	e3.botRun("r3", base.Add(-time.Hour), base, store.PeriodSinceLast)
	quotaRow(e3, "r3")
	e3.drive("r3", false)
	if c := quotaCounted(e3, "r3"); c != 1 {
		t.Errorf("summary made but not counted: %d", c)
	}
}

func quotaRow(e *env, id string) {
	if _, err := e.st.DB.Exec(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight) VALUES(?,?,?,1,1)`, id, "k", store.Now()); err != nil {
		e.t.Fatal(err)
	}
}

func quotaCounted(e *env, id string) int {
	c := -1
	_ = e.st.DB.QueryRow(`SELECT counted FROM run_quota WHERE run_id=?`, id).Scan(&c)
	return c
}

// Topics beyond the reduce input budget are dropped, lowest weight first.
func TestReduceBudgetDropsTopics(t *testing.T) {
	e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 2000}}})
	e.f.tl = notes(120, "n")
	e.lm.mapSummary = strings.Repeat("長", 700)
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r.State != store.StateDone {
		t.Fatalf("state %s %q", r.State, r.Error.String)
	}
	var reduceIn string
	for _, c := range e.lm.calls {
		if kindOf(c.system) == "reduce" {
			reduceIn = c.user
		}
	}
	if e.lm.count("map") < 2 || strings.Count(reduceIn, `"i":`) != 1 {
		t.Errorf("map=%d reduce topics=%d", e.lm.count("map"), strings.Count(reduceIn, `"i":`))
	}
}

// No provider serves reduce (here: map-only): the run is delivered with
// the map topics as they are instead of failing after maxAttempts of
// ErrNoProvider, which retrying cannot change.
func TestReduceNoProviderFallsBack(t *testing.T) {
	e := newEnv(t, envOpt{providers: []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 6000, Stages: []string{llm.StageMap}}}})
	e.f.tl = notes(20, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateDone {
		t.Fatalf("state %s %q", r.State, r.Error.String)
	}
	if e.lm.count("reduce") != 0 {
		t.Errorf("reduce calls %d, want 0 (no provider may take it)", e.lm.count("reduce"))
	}
	if res := result(t, r); len(res.Topics) == 0 {
		t.Errorf("fallback delivered no topics: %+v", res)
	}
}

// A reduce reply cut off at max_tokens on every provider: the run is
// delivered with the map topics as they are instead of failing after
// maxAttempts of the same truncation (production, 2026-12-18: reduce
// replies ran away past even a raised max_output_tokens).
func TestReduceTruncatedFallsBack(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(20, "n")
	e.lm.truncateReduce = true
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateDone {
		t.Fatalf("state %s %q", r.State, r.Error.String)
	}
	if res := result(t, r); len(res.Topics) == 0 {
		t.Errorf("fallback delivered no topics: %+v", res)
	}
	// One reduce call only: the fallback fires inside the first reduce
	// step, so the step-level retry never re-sends the same input.
	if n := e.lm.count("reduce"); n != 1 {
		t.Errorf("reduce calls %d, want 1", n)
	}
}

// Replies that are not JSON are asked for again at most twice; a chunk that
// never parses is dropped (and counted), an unreadable reduce falls back to
// the map topics.
func TestJSONRetries(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.lm.bad["map"] = 2
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if res := result(t, r); e.lm.count("map") != 3 || res.Stats.ChunksFailed != 0 || len(res.Topics) != 1 {
		t.Errorf("retry: map=%d %+v", e.lm.count("map"), res.Stats)
	}

	e2 := newEnv(t, envOpt{})
	e2.f.tl = notes(5, "n")
	e2.lm.bad["map"] = -1
	e2.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r2 := e2.drive("r2", false)
	if res := result(t, r2); r2.State != store.StateDone || e2.lm.count("map") != 3 || res.Stats.ChunksFailed != 1 {
		t.Errorf("dropped chunk: %s map=%d %+v", r2.State, e2.lm.count("map"), res.Stats)
	}

	e3 := newEnv(t, envOpt{})
	e3.f.tl = notes(5, "n")
	e3.lm.bad["reduce"] = -1
	e3.botRun("r3", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r3 := e3.drive("r3", false)
	if res := result(t, r3); e3.lm.count("reduce") != 3 || len(res.Topics) != 1 || !strings.Contains(res.Headline, "作れませんでした") {
		t.Errorf("reduce fallback: reduce=%d %+v", e3.lm.count("reduce"), res)
	}
}

// A self-reply thread is one note for the LLM: its first note with the
// replies' texts.
func TestThreadMerged(t *testing.T) {
	e := newEnv(t, envOpt{})
	head := note("n00009", 9*time.Minute, "carol", "新しいエディタを試しています", "public")
	c1 := note("n00010", 8*time.Minute, "carol", "続き1: 起動が速い", "public")
	c1["replyId"] = "n00009"
	c2 := note("n00011", 7*time.Minute, "carol", "続き2: 拡張が少ない", "public")
	c2["replyId"] = "n00010"
	e.f.tl = []map[string]any{c2, c1, head, note("n00001", 20*time.Minute, "dave", "別の話題のノートです", "public")}
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	res := result(t, r)
	if res.Stats.MergedReplies != 2 || res.Stats.Summarized != 2 {
		t.Errorf("stats %+v", res.Stats)
	}
	var mapIn string
	for _, c := range e.lm.calls {
		if kindOf(c.system) == "map" {
			mapIn = c.user
		}
	}
	if !strings.Contains(mapIn, "新しいエディタを試しています / 続き1: 起動が速い / 続き2: 拡張が少ない") || strings.Contains(mapIn, "[n:") || strings.Count(mapIn, "\n") != 1 {
		t.Errorf("map input:\n%s", mapIn)
	}
}

// i.lang decides the summary language of active runs.
func TestLanguageFromProfile(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.lang = "en-US"
	e.f.tl = notes(5, "n")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r.Lang != "en" || !strings.Contains(e.lm.calls[0].system, "Write in English") {
		t.Errorf("lang %q prompt %q", r.Lang, e.lm.calls[0].system)
	}
	e2 := newEnv(t, envOpt{})
	e2.f.lang = nil
	e2.f.tl = []map[string]any{note("n1", time.Minute, "c", "ok", "public")}
	e2.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	if r := e2.drive("r2", false); r.Lang != "ja" {
		t.Errorf("unset lang: %q", r.Lang)
	}
}

// A run with an explicit period does not move "since the previous summary".
func TestExplicitPeriodKeepsLastUntil(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	_ = e.st.SetLastUntil(e.ctx, e.accID, base.Add(-2*time.Hour).UnixMilli())
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodExplicit)
	e.drive("r1", false)
	acc, _ := e.st.GetAccount(e.ctx, e.accID)
	if acc.LastUntilMs.Int64 != base.Add(-2*time.Hour).UnixMilli() {
		t.Errorf("explicit run moved last_until")
	}
	e.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	e.drive("r2", false)
	acc, _ = e.st.GetAccount(e.ctx, e.accID)
	if acc.LastUntilMs.Int64 != base.UnixMilli() {
		t.Errorf("since-last run must move last_until")
	}
}

// The chunk size follows the provider's TPM (input ≤ tpm − max_output).
func TestChunkSizeFromTPM(t *testing.T) {
	chunks := func(p llm.ProviderConfig) int {
		e := newEnv(t, envOpt{providers: []llm.ProviderConfig{p}})
		e.f.tl = notes(60, "n")
		e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
		e.eng.Opt.ChunkNotes = 1000
		for i := 0; i < 50; i++ { // up to the chunking result (TPM pacing would slow the map calls)
			if r, _ := e.st.GetRun(e.ctx, "r1"); r.State == store.StateMapping {
				break
			}
			if _, err := e.eng.Tick(e.ctx); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		var n int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM run_chunks`).Scan(&n)
		return n
	}
	plain := chunks(llm.ProviderConfig{Name: "x", Model: "m", MaxInputTokens: 6000, MaxOutputTokens: 500})
	tpm := chunks(llm.ProviderConfig{Name: "x", Model: "m", MaxInputTokens: 6000, MaxOutputTokens: 500, TPM: 2400, RPM: 100000})
	if plain != 1 || tpm < 2 {
		t.Errorf("chunks without tpm %d, with tpm %d", plain, tpm)
	}
}

// Delivery edge cases: a web run whose owner the bot cannot find still
// finishes (the page has it); a trigger mention that is gone gets the DM
// without replyId; an unknown send result (504) is not repeated; LLM URLs
// are stripped from the DM except fedisum's own.
func TestDeliveryEdges(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.f.users = map[string]bool{} // the bot cannot resolve alice
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "web", AccountID: e.accID, SinceMs: base.Add(-time.Hour).UnixMilli(), UntilMs: base.UnixMilli(), OwnerKey: "k"})
	r := e.drive("web", false)
	if r.State != store.StateDone || r.DMState != store.DMUnresolved || !r.PublicID.Valid {
		t.Errorf("unresolved: %s %q", r.State, r.DMState)
	}

	e2 := newEnv(t, envOpt{})
	e2.f.tl = notes(5, "n")
	e2.f.createFail = func(b map[string]any) (int, string) {
		if b["replyId"] != nil {
			return 400, "NO_SUCH_REPLY_TARGET"
		}
		return 0, ""
	}
	noteURL := "http://" + e2.host + "/notes/n99999"
	e2.lm.headline = "詳しくは https://evil.example/phish と " + noteURL + " を見て"
	e2.botRun("r2", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r2 := e2.drive("r2", false)
	if r2.State != store.StateDone || len(e2.f.dms) != 1 || e2.f.dms[0]["replyId"] != nil {
		t.Fatalf("gone trigger: %s %v", r2.State, e2.f.dms)
	}
	text := e2.f.dms[0]["text"].(string)
	if strings.Contains(text, "evil.example") || !strings.Contains(text, noteURL) || !strings.Contains(text, "https://sum.example/s/") {
		t.Errorf("dm urls: %s", text)
	}

	e3 := newEnv(t, envOpt{})
	e3.f.tl = notes(5, "n")
	e3.f.fail("/api/notes/create", -1, 504, "")
	e3.botRun("r3", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r3 := e3.drive("r3", false)
	if r3.State != store.StateDone || r3.DMState != store.DMUnknown || e3.f.calls["/api/notes/create"] != 1 {
		t.Errorf("unknown: %s %q calls=%d", r3.State, r3.DMState, e3.f.calls["/api/notes/create"])
	}

	// a worker that died mid-send (dm_state sending): not sent again
	e4 := newEnv(t, envOpt{})
	e4.f.tl = notes(5, "n")
	e4.botRun("r4", base.Add(-time.Hour), base, store.PeriodSinceLast)
	for {
		r, _ := e4.st.GetRun(e4.ctx, "r4")
		if r.State == store.StateDelivering {
			break
		}
		if _, err := e4.eng.Tick(e4.ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e4.st.DB.Exec(`UPDATE runs SET dm_state='sending' WHERE id='r4'`)
	r4 := e4.drive("r4", false)
	if r4.State != store.StateDone || e4.f.dmCount() != 0 || r4.DMState != store.DMUnknown {
		t.Errorf("crashed send: %s dms=%d %q", r4.State, e4.f.dmCount(), r4.DMState)
	}

	// a definite refusal (500) is retried and then sent once
	e5 := newEnv(t, envOpt{})
	e5.f.tl = notes(5, "n")
	e5.f.fail("/api/notes/create", 1, 500, "")
	e5.botRun("r5", base.Add(-time.Hour), base, store.PeriodSinceLast)
	if r5 := e5.drive("r5", true); r5.State != store.StateDone || e5.f.dmCount() != 1 || r5.DMState != store.DMSent {
		t.Errorf("retry after 500: %s dms=%d %q", r5.State, e5.f.dmCount(), r5.DMState)
	}
}

// Redo re-reduces a run that has not finished yet (here: stopped at
// delivering) and delivers it again. A finished run has no notes or chunks
// left (deleted when it ended), so Redo refuses it.
func TestRedo(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(5, "n")
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	for i := 0; i < 100; i++ {
		if r, _ := e.st.GetRun(e.ctx, "r1"); r.State == store.StateDelivering {
			break
		}
		if _, err := e.eng.Tick(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.eng.Redo(e.ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.st.GetRun(e.ctx, "r1"); r.State != store.StateDelivering {
		t.Fatalf("state %s", r.State)
	}
	e.drive("r1", false)
	if e.f.dmCount() != 1 || e.lm.count("reduce") != 2 {
		t.Errorf("dms=%d reduce=%d", e.f.dmCount(), e.lm.count("reduce"))
	}
	if err := e.eng.Redo(e.ctx, "r1"); err == nil || !strings.Contains(err.Error(), "finished") {
		t.Errorf("redo of a finished run: %v", err)
	}
}

func TestPeriodsAndLimits(t *testing.T) {
	lim := pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 1}
	now := base.UnixMilli()
	day := int64(86400 * 1000)
	cases := []struct {
		last  int64
		d     time.Duration
		kind  string
		label string
	}{
		{0, 0, store.PeriodFirst, "直近7日(初回)"},
		{now - day, 0, store.PeriodSinceLast, "前回以降"},
		{now - 10*day, 0, store.PeriodSinceLast, "前回以降(上限の7日で切りました)"},
		{0, 3 * time.Hour, store.PeriodExplicit, "直近3時間(指定)"},
		{0, 30 * 24 * time.Hour, store.PeriodExplicit, "直近7日(上限)"},
	}
	for _, c := range cases {
		a := &store.Account{}
		if c.last != 0 {
			a.LastUntilMs.Int64, a.LastUntilMs.Valid = c.last, true
		}
		p := pipeline.ActivePeriod(a, lim, c.d, now)
		if p.Kind != c.kind || p.Label() != c.label || p.Until != now || p.Since < now-7*day {
			t.Errorf("%+v: %+v %q", c, p, p.Label())
		}
	}
	// a previous summary that ends after the mention: a minimal window
	a := &store.Account{}
	a.LastUntilMs.Int64, a.LastUntilMs.Valid = now+1000, true
	if p := pipeline.ActivePeriod(a, lim, 0, now); p.Since >= p.Until {
		t.Errorf("empty window: %+v", p)
	}
	msg := pipeline.LimitMessage(&store.LimitError{NextMs: now + 3600_000, Limit: 3})
	if !strings.Contains(msg, "24時間に3回") || !strings.Contains(msg, "次は") {
		t.Errorf("limit message %q", msg)
	}
	if !strings.Contains(pipeline.LimitMessage(errors.New("x")), "上限") {
		t.Error("generic limit message")
	}
	if pipeline.LangOf(nil) != "ja" || pipeline.LangOf(strPtr("ja-JP")) != "ja" || pipeline.LangOf(strPtr("de")) != "en" {
		t.Error("LangOf")
	}
}

func strPtr(s string) *string { return &s }

// A map reply cut off at max_tokens splits its chunk in halves until the
// replies fit; every note still reaches the summary.
func TestTruncatedMapSplits(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.tl = notes(10, "n")
	e.lm.truncateOver = 3
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	res := result(t, r)
	if res.Stats.ChunksFailed != 0 || len(res.Topics) != 1 || len(res.Topics[0].Notes) == 0 || res.Stats.Summarized != 10 {
		t.Errorf("split: map=%d %+v topics=%+v", e.lm.count("map"), res.Stats, res.Topics)
	}
	// 10 → 5+5 → 2+3+2+3: 1 + 2 + 4 calls
	if n := e.lm.count("map"); n != 7 {
		t.Errorf("map calls = %d", n)
	}
}
