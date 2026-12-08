package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// -show prints every report (table and JSON) of the fake database, for
// the README and reviews: go test ./internal/admin -run TestShow -show
var show = flag.Bool("show", false, "print the reports of the fake database")

// secrets that must never appear in any report
const (
	fakeToken     = "TOKEN-SHOULD-NOT-APPEAR"
	fakeSummary   = "SUMMARY-SHOULD-NOT-APPEAR"
	fakeNoteText  = "NOTE-TEXT-SHOULD-NOT-APPEAR"
	fakeBodyQuote = "BODY-EXCERPT-SHOULD-NOT-APPEAR"
	fakeSecret    = "CLIENT-SECRET-SHOULD-NOT-APPEAR"
)

func testCfg() *config.Config {
	return &config.Config{
		DB:         "",
		BaseURL:    "https://sum.example",
		RunsPerDay: 3,
		Retention:  config.Retention{ResultDays: 7, RunMetaDays: 30, MaxRunHours: 24},
		Providers: []llm.ProviderConfig{
			{Name: "mistral", BaseURL: "https://api.mistral.example/v1", Model: "mistral-small-latest", RPM: 2, TPM: 500000, APIKeyEnv: "MISTRAL_API_KEY"},
			{Name: "groq", BaseURL: "https://api.groq.example/openai/v1", Model: "openai/gpt-oss-20b", RPM: 30, TPM: 8000, Stages: []string{"map"}, ReasoningEffort: "low"},
		},
		Bot:          &config.BotConfig{Host: "mi.example", PollSec: 30},
		AllowedHosts: []string{"mi.example", "mstdn.example"},
	}
}

// fakeDB builds a database with a little of everything, relative to now.
func fakeDB(t *testing.T, now time.Time) (string, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "admin.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,api,created_ms,daily_hour) VALUES('acc1','mi.example','u1','alice',?,'{}','misskey',?,7)`, fakeToken, ms(20*24*time.Hour))
	exec(`INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,api,created_ms) VALUES('acc2','mstdn.example','109','bob',?,'{}','mastodon',?)`, fakeToken, ms(3*24*time.Hour))
	exec(`INSERT INTO passive_users(id,host,username,bot_user_id,following_count,created_ms) VALUES('pas1','mi.example','carol','b9',120,?)`, ms(2*time.Hour))
	for _, tk := range []struct {
		id, acc, dev, label string
		used                time.Duration
	}{{"t1", "acc1", "dev-a", "Firefox / Android", time.Hour}, {"t2", "acc1", "dev-b", "Safari / iOS", 30 * time.Hour}, {"t3", "acc2", "dev-c", "Chrome / Windows", 2 * time.Hour}} {
		exec(`INSERT INTO account_tokens(id,account_id,device_id,token_enc,token_hash,label,created_ms,last_used_ms,last_ok_ms,ended) VALUES(?,?,?,?,?,?,?,?,?,0)`,
			tk.id, tk.acc, tk.dev, fakeToken, store.TokenHash(fakeToken+tk.id), tk.label, ms(10*24*time.Hour), ms(tk.used), ms(tk.used))
	}
	exec(`INSERT INTO web_sessions(id,account_id,token_id,created_ms,expires_ms) VALUES('s1','acc1','t1',?,?)`, ms(time.Hour), now.Add(29*24*time.Hour).UnixMilli())
	exec(`INSERT INTO oauth_apps(host,client_id,client_secret_enc,redirect_uri,scopes,auth_endpoint,token_endpoint,revoke_endpoint,created_ms) VALUES('mstdn.example','cid',?,'https://sum.example/oauth/callback','read','a','t','r',?)`, fakeSecret, ms(3*24*time.Hour))

	run := func(id, acc, mode, trig, state, owner string, created, finished time.Duration, errS any, extra string) {
		t.Helper()
		var fin any
		if finished > 0 {
			fin = ms(finished)
		}
		exec(`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,error,stats_json,result_json,trigger_kind,mode,owner_key,created_ms,updated_ms,finished_ms,lang,period_kind)
			VALUES(?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?, 'ja','since_last')`,
			id, acc, ms(created+8*time.Hour), ms(created), state, ms(created), errS, `{"fetched":420,"summarized":380,"excluded_private":12}`, nil, trig, mode, owner, ms(created), ms(created), fin)
		if extra != "" {
			exec(`UPDATE runs SET `+extra+` WHERE id=?`, id)
		}
	}
	run("r-done", "acc1", "active", "web", "done", "mi.example/u1", 3*time.Hour, 170*time.Minute, nil, "public_id='pub1', dm_state='sent'")
	exec(`UPDATE runs SET result_json=? WHERE id='r-done'`, `{"summary":"`+fakeSummary+`"}`)
	run("r-fail", "acc2", "active", "bot", "failed", "mstdn.example/109", 5*time.Hour, 4*time.Hour, "mastodon api 503 GET /api/v1/timelines/home: (body: "+fakeBodyQuote+")", "attempts=5, dm_state='unresolved'")
	run("r-old", "acc1", "active", "web", "failed", "mi.example/u1", 40*24*time.Hour, 40*24*time.Hour, "http 500", "")
	run("r-map", "acc1", "active", "daily", "mapping", "mi.example/u1", 20*time.Minute, 0, nil, "")
	exec(`UPDATE runs SET lease_until=?, lease_owner='w1', active_key='mi.example/u1' WHERE id='r-map'`, now.Add(time.Minute).UnixMilli())
	run("r-pas", "pas1", "passive", "bot", "followee_notes", "mi.example/b9", 90*time.Minute, 0, "waiting for LLM budget", "")
	exec(`UPDATE runs SET next_ms=?, active_key='mi.example/b9' WHERE id='r-pas'`, now.Add(10*time.Minute).UnixMilli())
	exec(`INSERT INTO run_chunks(run_id,idx,note_ids,state,result_json) VALUES('r-map',0,'["n1","n2","n3"]','done','{"t":"` + fakeSummary + `"}')`)
	exec(`INSERT INTO run_chunks(run_id,idx,note_ids,state) VALUES('r-map',1,'["n4","n5"]','pending')`)
	exec(`INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES('r-map','n1','tl',?,'a1',?)`, ms(time.Hour), `{"text":"`+fakeNoteText+`"}`)
	exec(`INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json,excluded) VALUES('r-map','n9','mention',?,'a2',?,'private')`, ms(time.Hour), `{"text":"`+fakeNoteText+`"}`)
	exec(`INSERT INTO run_followees(run_id,user_id,acct,is_local,state,notes) VALUES('r-pas','f1','dave',1,'done',12)`)
	exec(`INSERT INTO run_followees(run_id,user_id,acct,is_local,state,notes) VALUES('r-pas','f2','eve@far.example',0,'pending',0)`)
	for i, q := range []struct {
		run, owner string
		ago        time.Duration
		counted    int
	}{{"r-done", "mi.example/u1", 3 * time.Hour, 1}, {"q2", "mi.example/u1", 6 * time.Hour, 1}, {"r-map", "mi.example/u1", 20 * time.Minute, 1}, {"r-fail", "mstdn.example/109", 5 * time.Hour, 0}} {
		_ = i
		exec(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted) VALUES(?,?,?,?)`, q.run, q.owner, ms(q.ago), q.counted)
	}
	exec(`INSERT INTO llm_state(provider,state) VALUES('mistral',?)`, `{"until":`+jsonNum(float64(now.Add(40*time.Minute).UnixMilli())/1000)+`,"fails":2}`)
	exec(`INSERT INTO token_revocations(id,host,api,token_enc,token_hash,due_ms,attempts,created_ms) VALUES('rv1','mi.example','misskey',?,'h',?,2,?)`, fakeToken, now.Add(3*time.Minute).UnixMilli(), ms(40*time.Minute))
	exec(`INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) VALUES('m1',?,0,?)`, ms(time.Minute), now.Add(4*time.Minute).UnixMilli())
	exec(`INSERT INTO bot_seen(note_id,created_ms,done) VALUES('m0',?,1)`, ms(time.Hour))
	for k, hb := range map[string]store.Heartbeat{
		store.HeartbeatWorkKey:   {Ms: ms(12 * time.Second), Cmd: "serve", Version: "v0.9.0", PID: 4242, CleanMs: ms(4 * time.Minute)},
		store.HeartbeatBotOKKey:  {Ms: ms(25 * time.Second)},
		store.HeartbeatBotErrKey: {Ms: ms(3 * time.Hour), Kind: "rate_limit"},
	} {
		if err := st.SetHeartbeat(ctx, k, hb); err != nil {
			t.Fatal(err)
		}
	}
	st.DB.Close()
	ro, err := store.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.DB.Close() })
	return path, ro
}

func jsonNum(f float64) string { b, _ := json.Marshal(f); return string(b) }

func testEnv(t *testing.T) *Env {
	t.Helper()
	now := time.Date(2026, 12, 8, 4, 30, 0, 0, time.UTC)
	path, st := fakeDB(t, now)
	loc, _ := time.LoadLocation("Asia/Tokyo")
	cfg := testCfg()
	cfg.DB = path
	return &Env{Store: st, Cfg: cfg, DBPath: path, Version: "dev", Now: now, Loc: loc}
}

// render returns the table and the JSON of a report, and fails when either
// carries a secret or a text.
func render(t *testing.T, r Report) (string, string) {
	t.Helper()
	var tb, jb bytes.Buffer
	if err := Write(&tb, r, false); err != nil {
		t.Fatal(err)
	}
	if err := Write(&jb, r, true); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(jb.Bytes()) {
		t.Fatalf("invalid JSON: %s", jb.String())
	}
	for _, out := range []string{tb.String(), jb.String()} {
		for _, bad := range []string{fakeToken, fakeSummary, fakeNoteText, fakeBodyQuote, fakeSecret, "pub1", "cid"} {
			if strings.Contains(out, bad) {
				t.Errorf("report shows %q:\n%s", bad, out)
			}
		}
	}
	if *show {
		os.Stdout.WriteString("---- table\n" + tb.String() + "---- json\n" + jb.String())
	}
	return tb.String(), jb.String()
}

func TestStatus(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	s, err := BuildStatus(ctx, e, DefaultStatusOptions())
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, s)
	// one failed run in the window (the 40-day-old one is outside) -> warn
	if s.Level != Warn || s.ExitCode != 1 {
		t.Errorf("level %s code %d\n%s", s.Level, s.ExitCode, tb)
	}
	if s.Runs.Done != 1 || s.Runs.Failed != 1 || s.Runs.Running != 1 || s.Runs.Deferred != 1 || s.Runs.WaitingLLM != 1 {
		t.Errorf("runs: %+v", s.Runs)
	}
	if len(s.Runs.FailedKinds) != 1 || s.Runs.FailedKinds[0].Kind != "server_5xx" {
		t.Errorf("failed kinds: %+v", s.Runs.FailedKinds)
	}
	if s.Work.PID != 4242 || s.Bot == nil || s.Bot.InProgress != 1 || s.Revocations.Retrying != 1 {
		t.Errorf("work %+v bot %+v rv %+v", s.Work, s.Bot, s.Revocations)
	}
	if !s.Providers[0].Blocked || s.Providers[1].Blocked {
		t.Errorf("providers: %+v", s.Providers)
	}
	if !strings.Contains(tb, "JST +09:00") || !strings.Contains(tb, "13:29:48") {
		t.Errorf("times not in the configured zone:\n%s", tb)
	}

	// thresholds: no failure warning, a stale heartbeat is crit
	o := DefaultStatusOptions()
	o.FailedWarn, o.WorkWarn, o.WorkCrit = 0, 5*time.Second, 10*time.Second
	s, err = BuildStatus(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	if s.ExitCode != 2 {
		t.Errorf("stale heartbeat: %+v", s.Checks)
	}
	// only the LLM (every reduce provider stopped) is left: warn
	o.WorkWarn, o.WorkCrit, o.StuckWarn = 0, 0, 0
	if s, _ = BuildStatus(ctx, e, o); s.ExitCode != 1 || s.Checks[4].Name != "llm" || s.Checks[4].Level != Warn || s.Checks[3].Level != OK {
		t.Errorf("llm only: %+v", s.Checks)
	}
}

// A heartbeat never written is no data, like any other missing key: not a
// warning. Once written, a stale one is judged by the thresholds; a bot that
// only ever failed still warns.
func TestStatusHeartbeatNotRecorded(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	o := DefaultStatusOptions()
	o.FailedWarn, o.StuckWarn, o.StuckCrit = 0, 0, 0
	// only the heartbeats are judged here
	// the env's store is read-only, as status opens it: write beside it
	rw, err := store.Open(e.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rw.DB.Close() })
	level := func(s *Status, name string) Check {
		for _, c := range s.Checks {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("no %s check: %+v", name, s.Checks)
		return Check{}
	}
	if _, err := rw.DB.ExecContext(ctx, `DELETE FROM bot_state WHERE k IN (?,?,?)`, store.HeartbeatWorkKey, store.HeartbeatBotOKKey, store.HeartbeatBotErrKey); err != nil {
		t.Fatal(err)
	}
	s, err := BuildStatus(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, s)
	for _, n := range []string{"work", "bot"} {
		if c := level(s, n); c.Level != OK || !strings.Contains(c.Detail, "not recorded yet") {
			t.Errorf("%s not recorded: %+v", n, c)
		}
	}
	if s.Work.Last != nil || s.Bot.LastOK != nil || !strings.Contains(tb, "work loop: not recorded yet") {
		t.Errorf("work %+v bot %+v\n%s", s.Work, s.Bot, tb)
	}

	// recorded once, then stale: the thresholds judge it as before
	old := e.Now.Add(-20 * time.Minute).UnixMilli()
	if err := rw.SetHeartbeat(ctx, store.HeartbeatWorkKey, store.Heartbeat{Ms: old, Cmd: "serve"}); err != nil {
		t.Fatal(err)
	}
	if err := rw.SetHeartbeat(ctx, store.HeartbeatBotOKKey, store.Heartbeat{Ms: e.Now.Add(-10 * time.Minute).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if s, err = BuildStatus(ctx, e, o); err != nil {
		t.Fatal(err)
	}
	if level(s, "work").Level != Crit || level(s, "bot").Level != Warn {
		t.Errorf("stale: %+v", s.Checks)
	}

	// a bot that only ever failed is recorded: warn
	if _, err := rw.DB.ExecContext(ctx, `DELETE FROM bot_state WHERE k = ?`, store.HeartbeatBotOKKey); err != nil {
		t.Fatal(err)
	}
	if err := rw.SetHeartbeat(ctx, store.HeartbeatBotErrKey, store.Heartbeat{Ms: e.Now.Add(-time.Minute).UnixMilli(), Kind: "server_5xx"}); err != nil {
		t.Fatal(err)
	}
	if s, err = BuildStatus(ctx, e, o); err != nil {
		t.Fatal(err)
	}
	if c := level(s, "bot"); c.Level != Warn || !strings.Contains(c.Detail, "no successful poll") {
		t.Errorf("bot only failed: %+v", c)
	}
}

func TestRedact(t *testing.T) {
	e := testEnv(t)
	if got := e.Acct("mi.example", "alice"); got != "@alice@mi.example" {
		t.Errorf("acct: %s", got)
	}
	e.Redact, e.RedactKey = true, NewRedactKey([]byte("0123456789abcdef0123456789abcdef"))
	a := e.Acct("mi.example", "alice")
	if !strings.HasPrefix(a, "~") || strings.Contains(a, "alice") || a != e.Acct("MI.example", "Alice") {
		t.Errorf("redacted: %s", a)
	}
	if NewRedactKey(nil) == nil || bytes.Equal(NewRedactKey(nil), NewRedactKey(nil)) {
		t.Error("random key")
	}
}

func TestDur(t *testing.T) {
	for d, want := range map[time.Duration]string{
		12 * time.Second: "12s", 90 * time.Second: "1m30s", 5 * time.Minute: "5m",
		24 * time.Hour: "24h", 90 * time.Minute: "1h30m", 72 * time.Hour: "3d", 75 * time.Hour: "3d3h",
	} {
		if got := Dur(d); got != want {
			t.Errorf("Dur(%v) = %s, want %s", d, got, want)
		}
	}
}
