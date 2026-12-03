package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// A database created before passive mode (no runs.mode, no accounts.filters_*)
// is upgraded in place, and existing runs become active runs.
func TestMigrateAddsColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := []string{
		`CREATE TABLE accounts (id VARCHAR(32) PRIMARY KEY, host VARCHAR(255) NOT NULL, remote_user_id VARCHAR(32) NOT NULL, username VARCHAR(128) NOT NULL, token_enc TEXT NOT NULL, settings_json TEXT NOT NULL, last_until_ms BIGINT, created_ms BIGINT NOT NULL, UNIQUE (host, remote_user_id))`,
		`CREATE TABLE runs (id VARCHAR(32) PRIMARY KEY, account_id VARCHAR(32) NOT NULL, since_ms BIGINT NOT NULL, until_ms BIGINT NOT NULL, state VARCHAR(16) NOT NULL, cursor VARCHAR(64), next_ms BIGINT NOT NULL, attempts INT NOT NULL, error TEXT, public_id VARCHAR(32) UNIQUE, stats_json TEXT, result_json TEXT, trigger_kind VARCHAR(8) NOT NULL DEFAULT 'web', reply_note_id VARCHAR(32), reply_user_id VARCHAR(32), reply_acct VARCHAR(300), created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL)`,
		`CREATE TABLE run_followees (run_id VARCHAR(32) NOT NULL, user_id VARCHAR(32) NOT NULL, acct VARCHAR(300) NOT NULL, is_local SMALLINT NOT NULL, skip VARCHAR(16), state VARCHAR(8) NOT NULL, cursor VARCHAR(64), notes INT NOT NULL, PRIMARY KEY (run_id, user_id))`,
		`INSERT INTO accounts VALUES('a1','h.example','u1','alice','enc','{}',NULL,1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r1','a1',0,1,'done',0,0,1,1)`,
	}
	for _, q := range old {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ { // idempotent
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i, err)
		}
	}
	r, err := s.GetRun(ctx, "r1")
	if err != nil || r.Mode != ModeActive {
		t.Fatalf("old run: %v %+v", err, r)
	}
	if err := s.SetFilters(ctx, "a1", `{"users":["x@y"]}`); err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAccount(ctx, "a1")
	if err != nil || !a.FiltersJSON.Valid || !a.FiltersMs.Valid {
		t.Fatalf("filters: %v %+v", err, a)
	}
	// new tables exist
	p, err := s.UpsertPassiveUser(ctx, PassiveUser{ID: "p1", Host: "h.example", Username: "bob", BotUserID: "b1", FollowingCount: sql.NullInt64{Int64: 3, Valid: true}})
	if err != nil || p.ID != "p1" {
		t.Fatal(err)
	}
	p, _ = s.UpsertPassiveUser(ctx, PassiveUser{ID: "p2", Host: "h.example", Username: "Bob", BotUserID: "b1"})
	if p.ID != "p1" || p.Username != "Bob" || p.FollowingCount.Valid {
		t.Errorf("upsert passive: %+v", p)
	}
	if r.FinishedMs != 1 {
		t.Errorf("finished_ms of an old finished run = its updated_ms: %d", r.FinishedMs)
	}
	_ = s.CreateRun(ctx, Run{ID: "r2", AccountID: "p1", Mode: ModePassive})
	fs := []Followee{{UserID: "f1", Acct: "@f1", IsLocal: true}, {UserID: "f2", Acct: "@f2@r", Skip: sql.NullString{String: "bot", Valid: true}}}
	for i := 0; i < 2; i++ { // re-running a page is harmless
		if err := s.PutFollowees(ctx, "r2", fs); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := s.FolloweeStats(ctx, "r2")
	if st.Total != 2 || st.Local != 1 || st.Remote != 1 || st.Skipped != 1 {
		t.Errorf("followee stats: %+v", st)
	}
	f, err := s.NextFollowee(ctx, "r2")
	if err != nil || f.UserID != "f1" || f.FrontierMs.Valid {
		t.Fatalf("next: %v %+v", err, f)
	}
	// frontier_ms (added by migration): unread first pages come first, then
	// the newest frontier
	_ = s.PutFollowees(ctx, "r2", []Followee{{UserID: "f3", Acct: "@f3"}, {UserID: "f4", Acct: "@f4"}})
	c := "c"
	for id, ms := range map[string]int64{"f1": 100, "f3": 300} {
		fr := ms
		if err := s.UpdateFollowee(ctx, "r2", id, FolloweePending, &c, &fr, 1); err != nil {
			t.Fatal(err)
		}
	}
	if f, _ := s.NextFollowee(ctx, "r2"); f.UserID != "f4" {
		t.Errorf("unread first page should come first: %+v", f)
	}
	_ = s.UpdateFollowee(ctx, "r2", "f4", FolloweeDone, nil, nil, 0)
	if f, _ := s.NextFollowee(ctx, "r2"); f.UserID != "f3" || f.FrontierMs.Int64 != 300 {
		t.Errorf("newest frontier next: %+v", f)
	}
	if err := s.CloseFollowees(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextFollowee(ctx, "r2"); err != ErrNotFound {
		t.Errorf("close: %v", err)
	}
}

func TestKeepNewest(t *testing.T) {
	ctx := context.Background()
	s, _ := Open(filepath.Join(t.TempDir(), "k.db"))
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var ns []RunNote
	for i, ms := range []int64{50, 10, 40, 40, 30, 20} {
		ns = append(ns, RunNote{NoteID: string(rune('a' + i)), Kind: "tl", CreatedMs: ms, AuthorID: "x", NormJSON: "{}"})
	}
	_ = s.CreateRun(ctx, Run{ID: "r", AccountID: "acc"})
	_ = s.PutNotes(ctx, "r", ns)
	if ms, ok, _ := s.NthNewest(ctx, "r", "tl", 3); !ok || ms != 40 {
		t.Errorf("3rd newest: %d %v", ms, ok)
	}
	if _, ok, _ := s.NthNewest(ctx, "r", "tl", 7); ok {
		t.Error("7th of 6")
	}
	n, err := s.KeepNewest(ctx, "r", "tl", 3) // a(50), d(40), c(40): tie broken by id
	if err != nil || n != 3 {
		t.Fatalf("deleted %d %v", n, err)
	}
	got, _ := s.NotesByID(ctx, "r", "tl", []string{"a", "b", "c", "d", "e", "f"})
	if len(got) != 3 || got["a"].NoteID == "" || got["c"].NoteID == "" || got["d"].NoteID == "" {
		t.Errorf("kept %v", got)
	}
	if n, _ := s.KeepNewest(ctx, "r", "tl", 3); n != 0 {
		t.Errorf("idempotent: %d", n)
	}
}
