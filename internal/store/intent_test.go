package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Step 6 adds the intent columns to a version 5 database; an intent
// comes back with its sign-in only while its login session is alive
// and the initiator's, and ClearGroupIntents leaves a plain sign-in.
func TestGroupIntentOnSignins(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "i.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE miauth_sessions DROP COLUMN group_initiator`, `ALTER TABLE miauth_sessions DROP COLUMN group_session`,
		`ALTER TABLE oauth_states DROP COLUMN group_initiator`, `ALTER TABLE oauth_states DROP COLUMN group_session`,
		`UPDATE schema_meta SET version=5 WHERE id=1`,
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
	if err := s.CreateWebSession(ctx, "sd", "a-dave", time.Hour); err != nil {
		t.Fatal(err)
	}
	in := GroupIntent{Initiator: "a-dave", Session: "sd"}
	// live session: the intent comes back (MiAuth and OAuth)
	if err := s.PutGroupSession(ctx, "m1", "h.example", in); err != nil {
		t.Fatal(err)
	}
	if h, got, err := s.TakeSessionIntent(ctx, "m1"); err != nil || h != "h.example" || got == nil || *got != in {
		t.Errorf("take m1: %q %+v %v", h, got, err)
	}
	if _, _, err := s.TakeSessionIntent(ctx, "m1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("taken twice: %v", err)
	}
	if err := s.PutGroupOAuthState(ctx, "o1", "h.example", "v", in); err != nil {
		t.Fatal(err)
	}
	if h, v, got, err := s.TakeOAuthStateIntent(ctx, "o1"); err != nil || h != "h.example" || v != "v" || got == nil || *got != in {
		t.Errorf("take o1: %q %q %+v %v", h, v, got, err)
	}
	// a plain sign-in carries none
	_ = s.PutSession(ctx, "m2", "h.example")
	if _, got, err := s.TakeSessionIntent(ctx, "m2"); err != nil || got != nil {
		t.Errorf("plain: %+v %v", got, err)
	}
	// cleared: the sign-in stays, as a plain one
	_ = s.PutGroupSession(ctx, "m3", "h.example", in)
	_ = s.PutGroupOAuthState(ctx, "o3", "h.example", "v", in)
	if err := s.ClearGroupIntents(ctx, "sd"); err != nil {
		t.Fatal(err)
	}
	if h, got, err := s.TakeSessionIntent(ctx, "m3"); err != nil || h != "h.example" || got != nil {
		t.Errorf("cleared m3: %q %+v %v", h, got, err)
	}
	if _, _, got, err := s.TakeOAuthStateIntent(ctx, "o3"); err != nil || got != nil {
		t.Errorf("cleared o3: %+v %v", got, err)
	}
	// the session gone, or another account's: no intent
	_ = s.PutGroupSession(ctx, "m4", "h.example", in)
	_ = s.DeleteWebSession(ctx, "sd")
	if _, got, err := s.TakeSessionIntent(ctx, "m4"); err != nil || got != nil {
		t.Errorf("session gone: %+v %v", got, err)
	}
	_ = s.CreateWebSession(ctx, "sd", "a-eve", time.Hour)
	_ = s.PutGroupSession(ctx, "m5", "h.example", in)
	if _, got, err := s.TakeSessionIntent(ctx, "m5"); err != nil || got != nil {
		t.Errorf("another account's session: %+v %v", got, err)
	}
}
