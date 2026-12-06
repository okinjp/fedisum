package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	return s, path
}

func run(id, owner string) Run {
	return Run{ID: id, AccountID: "acc", SinceMs: 0, UntilMs: 1, OwnerKey: owner}
}

// One unfinished run per owner; the daily cap counts runs that did not fail
// and survives deleting the runs; the limit error says when a slot frees.
func TestCreateRunOnceAndQuota(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	k := OwnerKey("Host.Example", "u1")
	if k != "host.example/u1" {
		t.Fatalf("owner key %q", k)
	}
	r1, created, err := s.CreateRunOnce(ctx, run("r1", k), 2)
	if err != nil || !created || r1.State != StateQueued {
		t.Fatalf("first: %v %v %+v", err, created, r1)
	}
	r, created, err := s.CreateRunOnce(ctx, run("r2", k), 2)
	if err != nil || created || r.ID != "r1" {
		t.Fatalf("second while unfinished must return the first: %v %v %+v", err, created, r)
	}
	if _, _, err := s.CreateRunOnce(ctx, Run{ID: "x"}, 2); err == nil {
		t.Error("a run without owner key must be refused")
	}
	// failing r1 frees the slot and does not count
	if failed, err := s.Fail(ctx, "r1", "boom", Now(), 1); err != nil || !failed {
		t.Fatalf("fail: %v %v", failed, err)
	}
	for i, id := range []string{"r3", "r4"} {
		r, created, err := s.CreateRunOnce(ctx, run(id, k), 2)
		if err != nil || !created {
			t.Fatalf("run %d after a failed one: %v %v", i, err, created)
		}
		if err := s.Advance(ctx, r.ID, StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = s.CreateRunOnce(ctx, run("r5", k), 2)
	var le *LimitError
	if !errors.As(err, &le) || !errors.Is(err, ErrLimit) || le.Limit != 2 {
		t.Fatalf("want LimitError, got %v", err)
	}
	if d := le.NextMs - Now(); d < int64(23*time.Hour/time.Millisecond) || d > int64(QuotaWindow/time.Millisecond) {
		t.Errorf("next slot in %d ms", d)
	}
	// deleting the runs (unregistering) does not reset the count
	if _, err := s.DB.Exec(`DELETE FROM runs`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRunOnce(ctx, run("r6", k), 2); !errors.Is(err, ErrLimit) {
		t.Errorf("quota reset by deleting runs: %v", err)
	}
	// another owner is unaffected; no limit means none
	if _, created, err := s.CreateRunOnce(ctx, run("r7", OwnerKey("host.example", "u2")), 2); err != nil || !created {
		t.Errorf("other owner: %v", err)
	}
	if _, created, err := s.CreateRunOnce(ctx, run("r8", k), 0); err != nil || !created {
		t.Errorf("no cap: %v", err)
	}
	// rows older than the keep period are pruned by the next creation
	_, _ = s.DB.Exec(`UPDATE run_quota SET created_ms=? WHERE run_id='r3'`, Now()-int64(49*time.Hour/time.Millisecond))
	_ = s.Advance(ctx, "r8", StateDone, nil, 0)
	_, _, _ = s.CreateRunOnce(ctx, run("r9", k), 0)
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM run_quota WHERE run_id='r3'`).Scan(&n)
	if n != 0 {
		t.Error("old quota row not pruned")
	}
}

// Two processes (two *Store on one file) asking at once create one run.
func TestCreateRunOnceConcurrent(t *testing.T) {
	ctx := context.Background()
	s1, path := openTest(t)
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.DB.Close()
	k := OwnerKey("h", "u")
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, ids := 0, map[string]bool{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := s1
			if i%2 == 1 {
				s = s2
			}
			r, c, err := s.CreateRunOnce(ctx, run(fmt.Sprintf("c%d", i), k), 5)
			if err != nil {
				t.Errorf("create %d: %v", i, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[r.ID] = true
			if c {
				created++
			}
		}(i)
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 {
		t.Fatalf("created=%d ids=%v", created, ids)
	}
}

// A run is leased to one worker at a time; an expired lease can be taken
// over; passive runs past queued are capped.
func TestClaimDueRun(t *testing.T) {
	ctx := context.Background()
	s1, path := openTest(t)
	s2, _ := Open(path)
	defer s2.DB.Close()
	if err := s1.CreateRun(ctx, Run{ID: "a", AccountID: "x", OwnerKey: "k"}); err != nil {
		t.Fatal(err)
	}
	opt := ClaimOptions{Owner: "w1", Lease: time.Minute}
	r, err := s1.ClaimDueRun(ctx, opt)
	if err != nil || r.ID != "a" {
		t.Fatalf("claim: %v %v", r, err)
	}
	if _, err := s2.ClaimDueRun(ctx, ClaimOptions{Owner: "w2", Lease: time.Minute}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second worker must not get a leased run: %v", err)
	}
	if _, err := s1.DueRun(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("DueRun must skip leased runs: %v", err)
	}
	if err := s2.Release(ctx, "a", "w2"); err != nil { // not w2's lease: no effect
		t.Fatal(err)
	}
	if _, err := s2.ClaimDueRun(ctx, ClaimOptions{Owner: "w2", Lease: time.Minute}); !errors.Is(err, ErrNotFound) {
		t.Fatal("release by a non-owner must not free the run")
	}
	_ = s1.Release(ctx, "a", "w1")
	if r, err := s2.ClaimDueRun(ctx, ClaimOptions{Owner: "w2", Lease: -time.Second}); err != nil || r.ID != "a" {
		t.Fatalf("after release: %v %v", r, err)
	}
	// w2's lease is already expired (negative lease): w1 takes it over
	if r, err := s1.ClaimDueRun(ctx, opt); err != nil || r.ID != "a" {
		t.Fatalf("expired lease: %v %v", r, err)
	}

	// concurrent claims: exactly one winner
	_ = s1.Release(ctx, "a", "w1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := s1
			if i%2 == 1 {
				s = s2
			}
			if _, err := s.ClaimDueRun(ctx, ClaimOptions{Owner: fmt.Sprintf("w%d", i), Lease: time.Minute}); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins=%d", wins)
	}

	// passive cap
	_ = s1.Advance(ctx, "a", StateDone, nil, 0)
	_ = s1.CreateRun(ctx, Run{ID: "p1", AccountID: "x", Mode: ModePassive, OwnerKey: "k1"})
	_ = s1.CreateRun(ctx, Run{ID: "p2", AccountID: "y", Mode: ModePassive, OwnerKey: "k2"})
	_ = s1.Advance(ctx, "p1", StateFollowing, nil, Now()+3600_000) // running, not due
	if _, err := s1.ClaimDueRun(ctx, ClaimOptions{Owner: "w", Lease: time.Minute, MaxPassive: 1}); !errors.Is(err, ErrNotFound) {
		t.Errorf("queued passive run must wait while the cap is reached: %v", err)
	}
	if r, err := s1.ClaimDueRun(ctx, ClaimOptions{Owner: "w", Lease: time.Minute, MaxPassive: 2}); err != nil || r.ID != "p2" {
		t.Errorf("under the cap: %v %v", r, err)
	}
}

func TestDMAndNoticeOnce(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	_ = s.CreateRun(ctx, Run{ID: "a", AccountID: "x"})
	if ok, _ := s.ClaimDM(ctx, "a"); !ok {
		t.Fatal("first claim")
	}
	if ok, _ := s.ClaimDM(ctx, "a"); ok {
		t.Fatal("second claim must fail")
	}
	_ = s.SetDMState(ctx, "a", "") // definitely not sent: claimable again
	if ok, _ := s.ClaimDM(ctx, "a"); !ok {
		t.Fatal("claim after reset")
	}
	_ = s.SetDMState(ctx, "a", DMSent)
	r, _ := s.GetRun(ctx, "a")
	if r.DMState != DMSent {
		t.Errorf("dm state %q", r.DMState)
	}
	if ok, _ := s.ClaimNotice(ctx, "a", "delayed"); !ok {
		t.Fatal("notice")
	}
	if ok, _ := s.ClaimNotice(ctx, "a", "delayed"); ok {
		t.Fatal("notice twice")
	}
	if err := s.SetLang(ctx, "a", "en"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, "a"); r.Lang != "en" || r.Notice != "delayed" {
		t.Errorf("run %+v", r)
	}
}

func TestMentionClaimLease(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if st, _ := s.ClaimMention(ctx, "m", -time.Second); st != MentionClaimed {
		t.Fatal("claim")
	}
	// the holder died (lease expired): another poller takes it
	if st, _ := s.ClaimMention(ctx, "m", time.Minute); st != MentionClaimed {
		t.Fatalf("expired claim must be taken over: %d", st)
	}
	if st, _ := s.ClaimMention(ctx, "m", time.Minute); st != MentionBusy {
		t.Fatalf("busy: %d", st)
	}
	_ = s.ReleaseMention(ctx, "m")
	if st, _ := s.ClaimMention(ctx, "m", time.Minute); st != MentionClaimed {
		t.Fatalf("after release: %d", st)
	}
	_ = s.DoneMention(ctx, "m")
	_ = s.ReleaseMention(ctx, "m") // a done mention is never released
	if st, _ := s.ClaimMention(ctx, "m", time.Minute); st != MentionDone {
		t.Fatalf("done: %d", st)
	}
}

func TestWebSessions(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if err := s.CreateWebSession(ctx, "s1", "acc", time.Hour); err != nil {
		t.Fatal(err)
	}
	if a, err := s.WebSession(ctx, "s1"); err != nil || a != "acc" {
		t.Fatalf("session: %v %v", a, err)
	}
	_ = s.CreateWebSession(ctx, "old", "acc", -time.Second)
	if _, err := s.WebSession(ctx, "old"); !errors.Is(err, ErrNotFound) {
		t.Error("expired session must not count")
	}
	_ = s.CreateWebSession(ctx, "s2", "acc", time.Hour) // prunes "old"
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM web_sessions WHERE id='old'`).Scan(&n)
	if n != 0 {
		t.Error("expired session not pruned")
	}
	_ = s.DeleteWebSession(ctx, "s1")
	if _, err := s.WebSession(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Error("deleted session still valid")
	}
}

func TestSetLastUntilMonotonic(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	id, _ := s.UpsertAccount(ctx, Account{ID: "a", Host: "h", RemoteUserID: "u", Username: "n", TokenEnc: "e"})
	_ = s.SetLastUntil(ctx, id, 200)
	_ = s.SetLastUntil(ctx, id, 100)
	a, _ := s.GetAccount(ctx, id)
	if a.LastUntilMs.Int64 != 200 {
		t.Errorf("last_until moved back: %d", a.LastUntilMs.Int64)
	}
}

// Unfinished runs of a database from before 2026-11-28 get owner keys; only
// one unfinished run per owner holds the slot.
func TestMigrateBackfillsOwnerKeys(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	for _, q := range []string{
		`CREATE TABLE accounts (id VARCHAR(32) PRIMARY KEY, host VARCHAR(255) NOT NULL, remote_user_id VARCHAR(32) NOT NULL, username VARCHAR(128) NOT NULL, token_enc TEXT NOT NULL, settings_json TEXT NOT NULL, last_until_ms BIGINT, filters_json TEXT, filters_ms BIGINT, created_ms BIGINT NOT NULL, UNIQUE (host, remote_user_id))`,
		`CREATE TABLE runs (id VARCHAR(32) PRIMARY KEY, account_id VARCHAR(32) NOT NULL, since_ms BIGINT NOT NULL, until_ms BIGINT NOT NULL, state VARCHAR(16) NOT NULL, cursor VARCHAR(64), next_ms BIGINT NOT NULL, attempts INT NOT NULL, error TEXT, public_id VARCHAR(32) UNIQUE, stats_json TEXT, result_json TEXT, trigger_kind VARCHAR(8) NOT NULL DEFAULT 'web', reply_note_id VARCHAR(32), reply_user_id VARCHAR(32), reply_acct VARCHAR(300), mode VARCHAR(8) NOT NULL DEFAULT 'active', created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL)`,
		`CREATE TABLE passive_users (id VARCHAR(32) PRIMARY KEY, host VARCHAR(255) NOT NULL, username VARCHAR(128) NOT NULL, bot_user_id VARCHAR(32) NOT NULL, following_count INT, created_ms BIGINT NOT NULL, UNIQUE (bot_user_id))`,
		`CREATE TABLE bot_seen (note_id VARCHAR(32) PRIMARY KEY, created_ms BIGINT NOT NULL)`,
		`INSERT INTO bot_seen VALUES('old-mention', 1)`,
		`INSERT INTO accounts VALUES('a1','H.example','u1','alice','enc','{}',NULL,NULL,NULL,1)`,
		`INSERT INTO passive_users VALUES('p1','h.example','bob','b1',NULL,1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r1','a1',0,1,'mapping',0,0,1,1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r2','a1',0,1,'queued',0,0,2,2)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r3','a1',0,1,'done',0,0,3,3)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,mode) VALUES('r4','p1',0,1,'following',0,0,4,4,'passive')`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	active := map[string]sql.NullString{}
	rows, _ := s.DB.Query(`SELECT id, active_key FROM runs`)
	for rows.Next() {
		var id string
		var k sql.NullString
		_ = rows.Scan(&id, &k)
		active[id] = k
	}
	rows.Close()
	if active["r1"].String != "h.example/u1" && active["r2"].String != "h.example/u1" {
		t.Errorf("one unfinished run of a1 must hold the slot: %v", active)
	}
	if active["r1"].Valid && active["r2"].Valid {
		t.Errorf("two unfinished runs hold the slot: %v", active)
	}
	if active["r3"].Valid || active["r4"].String != "h.example/b1" {
		t.Errorf("done / passive: %v", active)
	}
	if st, _ := s.ClaimMention(ctx, "old-mention", time.Minute); st != MentionDone {
		t.Errorf("mentions seen before the upgrade count as done: %d", st)
	}
}

func TestOpenDB(t *testing.T) {
	s, _ := openTest(t)
	o := OpenDB(s.DB.SQLDB(), MySQL)
	if o.Dialect != MySQL || o.DB.SQLDB() != s.DB.SQLDB() {
		t.Error("OpenDB")
	}
}

// Database errors surface as errors (closed handle).
func TestStoreErrorsOnClosedDB(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	s.DB.Close()
	if _, _, err := s.CreateRunOnce(ctx, run("x", "k"), 1); err == nil {
		t.Error("CreateRunOnce")
	}
	if _, err := s.ClaimDueRun(ctx, ClaimOptions{Owner: "w", Lease: time.Minute}); err == nil || errors.Is(err, ErrNotFound) {
		t.Error("ClaimDueRun")
	}
	if _, err := s.Fail(ctx, "x", "m", 0, 1); err == nil {
		t.Error("Fail")
	}
	if err := s.Advance(ctx, "x", StateDone, nil, 0); err == nil {
		t.Error("Advance")
	}
	if _, err := s.ClaimMention(ctx, "m", time.Minute); err == nil {
		t.Error("ClaimMention")
	}
	if _, err := s.ClaimDM(ctx, "x"); err == nil {
		t.Error("ClaimDM")
	}
	if _, err := s.WebSession(ctx, "x"); err == nil || errors.Is(err, ErrNotFound) {
		t.Error("WebSession")
	}
	if err := s.DeleteAccount(ctx, "a"); err == nil {
		t.Error("DeleteAccount")
	}
	if _, err := s.DeletePassiveUser(ctx, "b"); err == nil {
		t.Error("DeletePassiveUser")
	}
	if err := s.DeleteRun(ctx, "r"); err == nil {
		t.Error("DeleteRun")
	}
	if _, err := s.Results(ctx); err == nil {
		t.Error("Results")
	}
	if err := s.PutNotes(ctx, "r", nil); err == nil || errors.Is(err, ErrRunGone) {
		t.Error("PutNotes")
	}
	if _, err := s.Cleanup(ctx, Retention{}); err == nil {
		t.Error("Cleanup")
	}
}

// NthNewest / KeepNewest break ties of the same timeline time by note id.
func TestNthNewestTies(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	var ns []RunNote
	for _, id := range []string{"a", "b", "c", "d"} {
		ns = append(ns, RunNote{NoteID: id, Kind: "tl", CreatedMs: 100, AuthorID: "x", NormJSON: "{}"})
	}
	ns = append(ns, RunNote{NoteID: "z", Kind: "tl", CreatedMs: 50, AuthorID: "x", NormJSON: "{}"})
	_ = s.CreateRun(ctx, Run{ID: "r", AccountID: "acc"})
	_ = s.PutNotes(ctx, "r", ns)
	if ms, ok, _ := s.NthNewest(ctx, "r", "tl", 2); !ok || ms != 100 {
		t.Errorf("2nd newest %d %v", ms, ok)
	}
	if _, ok, _ := s.NthNewest(ctx, "r", "tl", 9); ok {
		t.Error("fewer notes than n")
	}
	if _, ok, _ := s.NthNewest(ctx, "r", "tl", 0); ok {
		t.Error("n=0")
	}
	if n, _ := s.KeepNewest(ctx, "r", "tl", 2); n != 3 {
		t.Errorf("deleted %d", n)
	}
	got, _ := s.Notes(ctx, "r", "tl")
	if len(got) != 2 || got[0].NoteID+got[1].NoteID != "dc" && got[0].NoteID+got[1].NoteID != "cd" {
		t.Errorf("kept %+v", got)
	}
}

func TestRecentResults(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	id, _ := s.UpsertAccount(ctx, Account{ID: "a", Host: "h.example", RemoteUserID: "u", Username: "Alice", TokenEnc: "e"})
	for _, q := range []string{
		`INSERT INTO passive_users(id,host,username,bot_user_id,created_ms) VALUES('p1','H.example','alice','u',1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,public_id,result_json) VALUES('r1','` + id + `',0,1,'done',0,0,1,1,'P1','{}')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,public_id,result_json,mode) VALUES('r2','p1',0,1,'done',0,0,2,2,'P2','{}','passive')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,public_id) VALUES('r3','` + id + `',0,1,'done',0,0,3,3,'P3')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,public_id,result_json) VALUES('r4','other',0,1,'done',0,0,4,4,'P4','{}')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r5','` + id + `',0,1,'mapping',0,0,5,5)`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	a, _ := s.GetAccount(ctx, id)
	rs, err := s.RecentResults(ctx, a, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rs {
		got = append(got, r.ID)
	}
	if strings.Join(got, ",") != "r2,r1" {
		t.Errorf("recent = %v (want the kept results, passive included, newest first)", got)
	}
}
