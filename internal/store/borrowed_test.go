package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Step 8 adds web_sessions.borrowed to a version 7 database (existing
// sessions are not borrowed); a borrowed session reads back as such.
func TestStepBorrowedSessions(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE web_sessions DROP COLUMN borrowed`,
		`INSERT INTO web_sessions(id,account_id,token_id,created_ms,expires_ms) VALUES('old','a1','t1',1,9999999999999)`,
		`UPDATE schema_meta SET version=7 WHERE id=1`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i, err)
		}
	}
	if b, err := s.SessionBorrowed(ctx, "old"); err != nil || b {
		t.Errorf("existing session: %v %v", b, err)
	}
	if err := s.CreateBorrowedSession(ctx, "sw", "a1", "t1", time.Hour); err != nil {
		t.Fatal(err)
	}
	if b, err := s.SessionBorrowed(ctx, "sw"); err != nil || !b {
		t.Errorf("borrowed session: %v %v", b, err)
	}
	if tok, err := s.SessionToken(ctx, "sw"); err != nil || tok != "t1" {
		t.Errorf("borrowed session token %q %v", tok, err)
	}
}
