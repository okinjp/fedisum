package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

const day = int64(24 * 3600 * 1000)

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// intermediate puts one row of every intermediate table for the run.
func intermediate(t *testing.T, s *Store, runID string) error {
	t.Helper()
	ctx := context.Background()
	if err := s.PutNotes(ctx, runID, []RunNote{{NoteID: "n", Kind: "tl", CreatedMs: 1, AuthorID: "a", NormJSON: `{"text":"本文"}`}}); err != nil {
		return err
	}
	if err := s.PutChunks(ctx, runID, []Chunk{{Idx: 0, NoteIDs: `["n"]`}}); err != nil {
		return err
	}
	return s.PutFollowees(ctx, runID, []Followee{{UserID: "f", Acct: "@f", IsLocal: true}})
}

func orphanRows(t *testing.T, s *Store) int {
	t.Helper()
	n := 0
	for _, tb := range []string{"run_notes", "run_chunks", "run_followees"} {
		n += count(t, s, `SELECT COUNT(*) FROM `+tb+` WHERE run_id NOT IN (SELECT id FROM runs)`)
	}
	return n
}

func addAccount(t *testing.T, s *Store, id, host, user string) {
	t.Helper()
	if _, err := s.UpsertAccount(context.Background(), Account{ID: id, Host: host, RemoteUserID: "u-" + id, Username: user, TokenEnc: "enc"}); err != nil {
		t.Fatal(err)
	}
}

// A run's intermediate data goes when it reaches done or failed (Advance,
// Fail), and finished_ms is recorded.
func TestIntermediateDeletedWhenRunEnds(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	addAccount(t, s, "acc", "h.example", "alice")
	for _, id := range []string{"d", "f", "open"} {
		_ = s.CreateRun(ctx, Run{ID: id, AccountID: "acc"})
		if err := intermediate(t, s, id); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Advance(ctx, "d", StateDone, nil, 0)
	if failed, err := s.Fail(ctx, "f", "x", 0, 1); err != nil || !failed {
		t.Fatal(failed, err)
	}
	for _, tb := range []string{"run_notes", "run_chunks", "run_followees"} {
		if n := count(t, s, `SELECT COUNT(*) FROM `+tb+` WHERE run_id IN ('d','f')`); n != 0 {
			t.Errorf("%s of finished runs: %d", tb, n)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM `+tb+` WHERE run_id='open'`); n != 1 {
			t.Errorf("%s of the unfinished run: %d", tb, n)
		}
	}
	for _, id := range []string{"d", "f"} {
		if r, _ := s.GetRun(ctx, id); r.FinishedMs == 0 {
			t.Errorf("%s: finished_ms not set", id)
		}
	}
	if r, _ := s.GetRun(ctx, "open"); r.FinishedMs != 0 {
		t.Error("open run has finished_ms")
	}
	// writes for a finished or deleted run are refused, nothing is stored
	for _, id := range []string{"d", "nosuch"} {
		if err := intermediate(t, s, id); !errors.Is(err, ErrRunGone) {
			t.Errorf("%s: write accepted: %v", id, err)
		}
	}
	if _, _, err := s.PutFolloweesUpTo(ctx, "nosuch", []Followee{{UserID: "g", Acct: "@g"}}, 5); !errors.Is(err, ErrRunGone) {
		t.Errorf("followees: %v", err)
	}
	if n := orphanRows(t, s); n != 0 {
		t.Errorf("orphans: %d", n)
	}
}

// Cleanup: results expire after Result (the run row stays, body-less), run
// rows after RunMeta, passive users with no run left, orphans, sessions.
func TestCleanupRetention(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	addAccount(t, s, "acc", "h.example", "alice")
	pu, _ := s.UpsertPassiveUser(ctx, PassiveUser{ID: "p-old", Host: "h.example", Username: "bob", BotUserID: "b-old"})
	pu2, _ := s.UpsertPassiveUser(ctx, PassiveUser{ID: "p-new", Host: "h.example", Username: "carol", BotUserID: "b-new"})
	now := Now()
	mk := func(id, owner, mode string, finishedAgo int64) {
		_ = s.CreateRun(ctx, Run{ID: id, AccountID: owner, Mode: mode})
		_ = s.Finish(ctx, id, "pub-"+id, `{"fetched":3}`, `{"version":2,"headline":"h"}`)
		_ = s.Advance(ctx, id, StateDone, nil, 0)
		_, _ = s.DB.Exec(`UPDATE runs SET finished_ms=?, error='e' WHERE id=?`, now-finishedAgo, id)
	}
	mk("fresh", "acc", ModeActive, 1*day)
	mk("week", "acc", ModeActive, 8*day)
	mk("month", "acc", ModeActive, 31*day)
	mk("pold", pu.ID, ModePassive, 31*day)
	mk("pnew", pu2.ID, ModePassive, 8*day)
	_, _ = s.DB.Exec(`UPDATE passive_users SET created_ms=? WHERE id IN ('p-old','p-new')`, now-40*day)
	// an unfinished run younger than MaxRun is not touched (however long
	// since its last update)
	_ = s.CreateRun(ctx, Run{ID: "open", AccountID: "acc"})
	_ = intermediate(t, s, "open")
	_, _ = s.DB.Exec(`UPDATE runs SET created_ms=?, updated_ms=1 WHERE id='open'`, now-23*3600*1000)
	// leftovers: intermediate rows without a run, a run without an owner,
	// sessions expired or of a deleted account
	_, _ = s.DB.Exec(`INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES('ghost','n','tl',1,'a','{}')`)
	_, _ = s.DB.Exec(`INSERT INTO run_chunks(run_id,idx,note_ids,state) VALUES('ghost',0,'[]','pending')`)
	_, _ = s.DB.Exec(`INSERT INTO run_followees(run_id,user_id,acct,is_local,state,notes) VALUES('ghost','u','@u',1,'pending',0)`)
	_ = s.CreateRun(ctx, Run{ID: "ownerless", AccountID: "deleted-acc"})
	_ = s.CreateWebSession(ctx, "live", "acc", time.Hour)
	_ = s.CreateWebSession(ctx, "gone-acc", "deleted-acc", time.Hour)
	_, _ = s.DB.Exec(`INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES('expired','acc',1,2)`)
	_, _ = s.DB.Exec(`INSERT INTO bot_seen(note_id,created_ms,done) VALUES('old',1,1),('new',?,1)`, now)
	_, _ = s.DB.Exec(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted) VALUES('q-old','k',1,1),('q-new','k',?,1)`, now)
	_, _ = s.DB.Exec(`INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES('h','old',0,1),('h','new',0,?)`, now)
	_, _ = s.DB.Exec(`INSERT INTO miauth_sessions(session,host,created_ms) VALUES('old','h',1)`)

	cs, err := s.Cleanup(ctx, Retention{Result: 7 * 24 * time.Hour, RunMeta: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// fresh: untouched
	if r, _ := s.GetRun(ctx, "fresh"); !r.ResultJSON.Valid || r.ResultExpired() {
		t.Error("fresh result expired")
	}
	// week / pnew: result and error gone, record (state, period, counts, owner, page id) kept
	for _, id := range []string{"week", "pnew"} {
		r, err := s.GetRun(ctx, id)
		if err != nil || r.ResultJSON.Valid || r.Error.Valid || !r.ResultExpired() || r.StatsJSON.String != `{"fetched":3}` || r.PublicID.String != "pub-"+id {
			t.Errorf("%s: %v %+v", id, err, r)
		}
	}
	// month / pold: deleted; pold's requester has no run left and goes too
	for _, id := range []string{"month", "pold", "ownerless"} {
		if _, err := s.GetRun(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s kept: %v", id, err)
		}
	}
	if _, err := s.GetPassiveUser(ctx, "p-old"); !errors.Is(err, ErrNotFound) {
		t.Error("passive user without runs kept")
	}
	if _, err := s.GetPassiveUser(ctx, "p-new"); err != nil {
		t.Error("passive user with a run deleted")
	}
	if r, err := s.GetRun(ctx, "open"); err != nil || r.State != StateQueued {
		t.Errorf("unfinished run touched: %v", err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM run_notes WHERE run_id='open'`); n != 1 {
		t.Error("unfinished run's notes deleted")
	}
	if n := orphanRows(t, s); n != 0 {
		t.Errorf("orphans left: %d", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM web_sessions`); n != 1 {
		t.Errorf("sessions: %d", n)
	}
	for tb, want := range map[string]int{"bot_seen": 1, "run_quota": 1, "author_cache": 1, "miauth_sessions": 0} {
		if n := count(t, s, `SELECT COUNT(*) FROM `+tb); n != want {
			t.Errorf("%s: %d want %d", tb, n, want)
		}
	}
	if cs.ResultsExpired != 2 || cs.RunsDeleted != 3 || cs.PassiveUsers != 1 || cs.Orphans < 5 {
		t.Errorf("stats %+v", cs)
	}
	// idempotent; zero retention takes the defaults (7 / 30 days)
	cs, err = s.Cleanup(ctx, Retention{})
	if err != nil || cs != (CleanupStats{}) {
		t.Errorf("second cleanup: %+v %v", cs, err)
	}
	if r, _ := s.GetRun(ctx, "fresh"); !r.ResultJSON.Valid {
		t.Error("defaults expired a 1-day-old result")
	}
}

// Unregistering (or a revoked token) deletes the account, its sessions,
// all its runs (unfinished included) with their intermediate data; a
// worker that writes afterwards gets ErrRunGone and leaves nothing behind.
// The daily-cap records stay.
func TestDeleteAccountAndPassiveNoOrphans(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	addAccount(t, s, "acc", "h.example", "Alice")
	addAccount(t, s, "other", "h.example", "zed")
	r, _, err := s.CreateRunOnce(ctx, Run{ID: "running", AccountID: "acc", OwnerKey: "h.example/u-acc"}, 3)
	if err != nil || r == nil {
		t.Fatal(err)
	}
	_ = intermediate(t, s, "running")
	_ = s.CreateRun(ctx, Run{ID: "done", AccountID: "acc"})
	_ = s.Finish(ctx, "done", "pub", "{}", `{"version":2}`)
	_ = s.Advance(ctx, "done", StateDone, nil, 0)
	_ = s.CreateRun(ctx, Run{ID: "others", AccountID: "other"})
	_ = intermediate(t, s, "others")
	_ = s.CreateWebSession(ctx, "s1", "acc", time.Hour)
	_ = s.CreateWebSession(ctx, "s2", "other", time.Hour)

	if err := s.DeleteAccount(ctx, "acc"); err != nil {
		t.Fatal(err)
	}
	// the worker holding "running" writes its next page: refused
	if err := intermediate(t, s, "running"); !errors.Is(err, ErrRunGone) {
		t.Errorf("write after delete: %v", err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM runs WHERE account_id='acc'`); n != 0 {
		t.Errorf("runs left: %d", n)
	}
	if _, err := s.GetAccount(ctx, "acc"); !errors.Is(err, ErrNotFound) {
		t.Error("account kept")
	}
	if _, err := s.WebSession(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Error("session kept")
	}
	if _, err := s.WebSession(ctx, "s2"); err != nil {
		t.Error("other user's session deleted")
	}
	if n := count(t, s, `SELECT COUNT(*) FROM run_notes WHERE run_id='others'`); n != 1 {
		t.Error("other user's notes deleted")
	}
	if n := orphanRows(t, s); n != 0 {
		t.Errorf("orphans: %d", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM run_quota WHERE run_id='running'`); n != 1 {
		t.Error("daily-cap record deleted (the cap must not reset)")
	}

	// passive: by bot id and by host/username (web unregister)
	for i, del := range []func() (bool, error){
		func() (bool, error) { return s.DeletePassiveUser(ctx, "b1") },
		func() (bool, error) { return s.DeletePassiveUserByAcct(ctx, "H.Example", "BOB") },
	} {
		pu, _ := s.UpsertPassiveUser(ctx, PassiveUser{ID: "p1", Host: "h.example", Username: "bob", BotUserID: "b1", FollowingCount: sql.NullInt64{}})
		_ = s.CreateRun(ctx, Run{ID: "prun", AccountID: pu.ID, Mode: ModePassive})
		_ = intermediate(t, s, "prun")
		had, err := del()
		if err != nil || !had {
			t.Fatalf("#%d: %v %v", i, had, err)
		}
		if err := intermediate(t, s, "prun"); !errors.Is(err, ErrRunGone) {
			t.Errorf("#%d: write after delete: %v", i, err)
		}
		if _, err := s.GetRun(ctx, "prun"); !errors.Is(err, ErrNotFound) {
			t.Errorf("#%d: run kept", i)
		}
		if n := orphanRows(t, s); n != 0 {
			t.Errorf("#%d: orphans %d", i, n)
		}
	}
	if had, err := s.DeletePassiveUserByAcct(ctx, "h.example", "nobody"); had || err != nil {
		t.Errorf("unknown passive user: %v %v", had, err)
	}
	if err := s.DeleteRun(ctx, "others"); err != nil {
		t.Fatal(err)
	}
	if n := orphanRows(t, s); n != 0 {
		t.Errorf("DeleteRun orphans %d", n)
	}
}

// Results / ReplaceResult (format migration helpers).
func TestResultsReplace(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	_ = s.CreateRun(ctx, Run{ID: "a", AccountID: "x"})
	_ = s.CreateRun(ctx, Run{ID: "b", AccountID: "x"})
	_ = s.Finish(ctx, "a", "pa", "{}", `{"old":1}`)
	rs, err := s.Results(ctx)
	if err != nil || len(rs) != 1 || rs[0].RunID != "a" {
		t.Fatalf("%v %+v", err, rs)
	}
	_ = s.ReplaceResult(ctx, "a", "")
	if r, _ := s.GetRun(ctx, "a"); r.ResultJSON.Valid {
		t.Error("not deleted")
	}
}

// A run unfinished MaxRun after it was created is cancelled: failed with
// ErrExpired, intermediate data deleted, active_key freed (a new run can
// be created), not counted toward the daily cap. Younger runs and runs
// already delivering are left alone. A worker holding the cancelled run
// cannot write to it any more (ErrRunGone) nor overwrite its error.
func TestExpireRuns(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	addAccount(t, s, "acc", "h.example", "alice")
	now := Now()
	mk := func(id, owner string, createdAgo int64) {
		t.Helper()
		if _, created, err := s.CreateRunOnce(ctx, Run{ID: id, AccountID: "acc", OwnerKey: owner}, 1); err != nil || !created {
			t.Fatalf("%s: %v %v", id, created, err)
		}
		if err := intermediate(t, s, id); err != nil {
			t.Fatal(err)
		}
		_, _ = s.DB.Exec(`UPDATE runs SET created_ms=?, state='mapping' WHERE id=?`, now-createdAgo, id)
	}
	hour := int64(3600 * 1000)
	mk("old", "k-old", 25*hour)
	mk("young", "k-young", 23*hour)
	mk("deliv", "k-deliv", 30*hour)
	_, _ = s.DB.Exec(`UPDATE runs SET state='delivering' WHERE id='deliv'`)
	// while it runs, the owner gets the same run back
	if r, created, err := s.CreateRunOnce(ctx, Run{ID: "again0", AccountID: "acc", OwnerKey: "k-old"}, 1); err != nil || created || r.ID != "old" {
		t.Fatalf("before expiry: %v %v %v", r, created, err)
	}
	held, _ := s.GetRun(ctx, "old")

	cs, err := s.Cleanup(ctx, Retention{MaxRun: 24 * time.Hour})
	if err != nil || cs.RunsExpired != 1 {
		t.Fatalf("%+v %v", cs, err)
	}
	r, _ := s.GetRun(ctx, "old")
	if r.State != StateFailed || r.Error.String != ErrExpired || !r.Expired() || r.FinishedMs == 0 || r.DMState != "" {
		t.Errorf("old: %+v", r)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM runs WHERE id='old' AND active_key IS NULL`); n != 1 {
		t.Error("active_key kept")
	}
	for _, tb := range []string{"run_notes", "run_chunks", "run_followees"} {
		if n := count(t, s, `SELECT COUNT(*) FROM `+tb+` WHERE run_id='old'`); n != 0 {
			t.Errorf("%s kept %d rows", tb, n)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM `+tb+` WHERE run_id IN ('young','deliv')`); n != 2 {
			t.Errorf("%s of other runs: %d", tb, n)
		}
	}
	if n := count(t, s, `SELECT COUNT(*) FROM run_quota WHERE run_id='old' AND counted=0`); n != 1 {
		t.Error("cancelled run still counts toward the daily cap")
	}
	for id, st := range map[string]string{"young": StateMapping, "deliv": StateDelivering} {
		if r, _ := s.GetRun(ctx, id); r.State != st || r.Expired() {
			t.Errorf("%s touched: %+v", id, r)
		}
	}
	// the worker that held it: every write is refused, nothing is revived
	if err := s.Advance(ctx, held.ID, StateReducing, nil, 0); !errors.Is(err, ErrRunGone) {
		t.Errorf("Advance: %v", err)
	}
	if _, err := s.Fail(ctx, held.ID, "boom", now, 5); !errors.Is(err, ErrRunGone) {
		t.Errorf("Fail: %v", err)
	}
	if err := s.Finish(ctx, held.ID, "pub", "{}", `{"version":2}`); !errors.Is(err, ErrRunGone) {
		t.Errorf("Finish: %v", err)
	}
	if err := s.PutNotes(ctx, held.ID, []RunNote{{NoteID: "n2", Kind: "tl", CreatedMs: 1, AuthorID: "a", NormJSON: "{}"}}); !errors.Is(err, ErrRunGone) {
		t.Errorf("PutNotes: %v", err)
	}
	if err := s.Defer(ctx, held.ID, now+1000, "waiting for LLM budget"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, "old"); r.State != StateFailed || r.Error.String != ErrExpired || r.ResultJSON.Valid || r.PublicID.Valid {
		t.Errorf("after the worker's writes: %+v", r)
	}
	// the slot is free and the cap (1) does not count the cancelled run
	if r, created, err := s.CreateRunOnce(ctx, Run{ID: "again", AccountID: "acc", OwnerKey: "k-old"}, 1); err != nil || !created || r.ID != "again" {
		t.Fatalf("new run after expiry: %v %v %v", r, created, err)
	}
	// no DM slot is taken for the cancellation
	if r, _ := s.GetRun(ctx, "old"); r.DMState != "" {
		t.Errorf("dm_state %q", r.DMState)
	}
	// idempotent
	if ids, err := s.ExpireRuns(ctx, 24*time.Hour); err != nil || len(ids) != 0 {
		t.Errorf("second pass: %v %v", ids, err)
	}
}

// The dry run counts, per rule, what Cleanup then removes, and writes
// nothing itself.
func TestCleanupPlanMatchesCleanup(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	now := Now()
	day := int64(24 * 3600 * 1000)
	for _, q := range []string{
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,finished_ms,result_json) VALUES('old','a',0,1,'done',0,0,0,0,?, 'x')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,finished_ms,result_json) VALUES('mid','a',0,1,'done',0,0,0,0,?, 'x')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('stuck','a',0,1,'mapping',0,0,?,?)`,
	} {
		var args []any
		switch {
		case strings.Contains(q, "'old'"):
			args = []any{now - 40*day}
		case strings.Contains(q, "'mid'"):
			args = []any{now - 10*day}
		default:
			args = []any{now - 2*day, now - 2*day}
		}
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a','h','u','n','t','{}',0)`); err != nil {
		t.Fatal(err)
	}
	keep := Retention{}
	plan, err := s.CleanupPlan(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, it := range plan {
		got[it.Action] += it.Rows
	}
	if got["cancel"] != 1 || got["delete"] != 1 || got["update"] != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	// nothing changed by the plan
	plan2, _ := s.CleanupPlan(ctx, keep)
	if len(plan2) != len(plan) || plan2[0].Rows != 1 {
		t.Fatalf("plan changed the database: %+v", plan2)
	}
	cs, err := s.Cleanup(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}
	if cs.RunsExpired != 1 || cs.RunsDeleted != 1 || cs.ResultsExpired != 1 {
		t.Fatalf("cleanup: %+v", cs)
	}
}
