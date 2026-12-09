package store

import (
	"context"
	"path/filepath"
	"testing"
)

// A database that reached schema version 5 on a build from before
// group member targets has group_members without target, and no
// version 5 database has the sign-in intent columns or
// web_sessions.borrowed. Step 5 does not run there again; the one
// step 6 adds all of them (target default htl, sessions not
// borrowed), keeps the rows, runs twice without change, and is a
// no-op on a current database.
func TestStepGroupReviewFromV5(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "v5.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// the early version 5 shape: no target column, version 5
	for _, q := range []string{
		`INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a1','h.example','u1','alice','enc','{}',1),('a2','h.example','u2','bob','enc','{}',1)`,
		"INSERT INTO `groups`(id,owner_account_id,settings_json,created_ms) VALUES('g1','a1','{}',1)",
		`ALTER TABLE group_members DROP COLUMN target`,
		`ALTER TABLE miauth_sessions DROP COLUMN group_initiator`, `ALTER TABLE miauth_sessions DROP COLUMN group_session`,
		`ALTER TABLE oauth_states DROP COLUMN group_initiator`, `ALTER TABLE oauth_states DROP COLUMN group_session`,
		`ALTER TABLE web_sessions DROP COLUMN borrowed`,
		`INSERT INTO group_members(group_id,account_id,joined_ms) VALUES('g1','a1',1),('g1','a2',2)`,
		`UPDATE schema_meta SET version=5 WHERE id=1`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.GroupMembers(ctx, "g1"); err == nil {
		t.Fatal("setup: the early version 5 shape should lack the column")
	}
	p, err := s.PlanMigration(ctx)
	if err != nil || p.Current != 5 || p.Target != 6 || len(p.Steps) != 1 || p.Steps[0].Version != 6 {
		t.Fatalf("plan %+v %v", p, err)
	}
	for i := 0; i < 2; i++ { // idempotent
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i, err)
		}
	}
	if v, _ := s.DatabaseVersion(ctx); v != SchemaVersion() {
		t.Errorf("version %d, want %d", v, SchemaVersion())
	}
	ms, err := s.GroupMembers(ctx, "g1")
	if err != nil || len(ms) != 2 {
		t.Fatalf("members %+v %v", ms, err)
	}
	for _, m := range ms {
		if m.Target != TargetHTL {
			t.Errorf("member %s target %q, want htl", m.Account.ID, m.Target)
		}
	}
	for _, c := range [][2]string{{"group_members", "target"},
		{"miauth_sessions", "group_initiator"}, {"miauth_sessions", "group_session"},
		{"oauth_states", "group_initiator"}, {"oauth_states", "group_session"},
		{"web_sessions", "borrowed"}} {
		if has, err := columnExists(ctx, s, s.DB, c[0], c[1]); err != nil || !has {
			t.Errorf("%s.%s after step 6: %v %v", c[0], c[1], has, err)
		}
	}
	// the step alone on a database that has every column: nothing
	if err := stepGroupReview(ctx, s, s.DB); err != nil {
		t.Errorf("step on a current database: %v", err)
	}
	if v, _ := s.DatabaseVersion(ctx); v != 6 {
		t.Errorf("version %d after rerun, want 6", v)
	}
}
