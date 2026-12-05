package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// While frozen no run is claimed; freeze's wait sees leased steps and
// mentions in progress until they are released or expire.
func TestMaintenance(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if on, err := s.Maintenance(ctx); err != nil || on {
		t.Fatalf("fresh: %v %v", on, err)
	}
	for _, id := range []string{"r1", "r2"} {
		r := run(id, "o-"+id)
		r.State = StateQueued
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	held, err := s.ClaimDueRun(ctx, ClaimOptions{Owner: "w1", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := s.ClaimMention(ctx, "m1", time.Minute); err != nil || st != MentionClaimed {
		t.Fatalf("claim mention: %v %v", st, err)
	}
	for i := 0; i < 2; i++ { // setting twice is fine
		if err := s.SetMaintenance(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	if on, _ := s.Maintenance(ctx); !on {
		t.Fatal("not frozen")
	}
	if _, err := s.ClaimDueRun(ctx, ClaimOptions{Owner: "w2", Lease: time.Minute}); err != ErrNotFound {
		t.Fatalf("claimed while frozen: %v", err)
	}
	runs, mentions, err := s.WaitIdle(ctx, 30*time.Millisecond, 10*time.Millisecond)
	if err != nil || runs != 1 || mentions != 1 {
		t.Fatalf("busy: %d %d %v", runs, mentions, err)
	}
	if err := s.Release(ctx, held.ID, "w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DoneMention(ctx, "m1"); err != nil {
		t.Fatal(err)
	}
	if runs, mentions, err = s.WaitIdle(ctx, time.Second, 10*time.Millisecond); err != nil || runs+mentions != 0 {
		t.Fatalf("idle: %d %d %v", runs, mentions, err)
	}
	if err := s.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimDueRun(ctx, ClaimOptions{Owner: "w2", Lease: time.Minute}); err != nil {
		t.Errorf("after unfreeze: %v", err)
	}
	// the claim statement itself checks the flag (MySQL text too)
	if !strings.Contains(notFrozen, "bot_state") {
		t.Error(notFrozen)
	}
}
