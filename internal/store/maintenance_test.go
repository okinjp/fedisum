package store

import (
	"context"
	"errors"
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

// The claim and run-creation statements check the flag themselves: a
// mention or run that passed an earlier check is still refused once the
// flag is set, and nothing is written.
func TestFrozenClaimAndCreate(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	// a mention released after a failed attempt, and one leased by a
	// process that died (lease over): the UPDATE path
	if st, _ := s.ClaimMention(ctx, "old", -time.Second); st != MentionClaimed {
		t.Fatal("setup claim")
	}
	if err := s.SetMaintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ClaimMention(ctx, "new", time.Minute); err != nil || st != MentionFrozen {
		t.Errorf("new mention while frozen: %d %v", st, err)
	}
	if st, err := s.ClaimMention(ctx, "old", time.Minute); err != nil || st != MentionFrozen {
		t.Errorf("expired lease while frozen: %d %v", st, err)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM bot_seen WHERE note_id='new'`).Scan(&n)
	if n != 0 {
		t.Error("frozen claim wrote a row")
	}
	if _, _, err := s.CreateRunOnce(ctx, run("r1", "k1"), 3); !errors.Is(err, ErrFrozen) {
		t.Errorf("CreateRunOnce while frozen: %v", err)
	}
	if err := s.CreateRun(ctx, run("r2", "k2")); !errors.Is(err, ErrFrozen) {
		t.Errorf("CreateRun while frozen: %v", err)
	}
	_ = s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM run_quota)`).Scan(&n)
	if n != 0 {
		t.Errorf("frozen create wrote %d rows", n)
	}
	if err := s.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.ClaimMention(ctx, "new", time.Minute); st != MentionClaimed {
		t.Error("claim after unfreeze")
	}
	if _, created, err := s.CreateRunOnce(ctx, run("r1", "k1"), 3); err != nil || !created {
		t.Errorf("create after unfreeze: %v %v", created, err)
	}
}

// The freeze time stays when freeze runs again; the message is checked,
// kept and removed by unfreeze.
func TestMaintenanceMessage(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if m, err := s.MaintenanceInfo(ctx); err != nil || m.On {
		t.Fatalf("fresh: %+v %v", m, err)
	}
	_ = s.SetKV(ctx, MaintenanceKey, "1700000000000")
	if err := s.SetMaintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMaintenanceMessage(ctx, strings.Repeat("あ", MaxMaintenanceMessage)); err != nil {
		t.Errorf("200 runes: %v", err)
	}
	if err := s.SetMaintenanceMessage(ctx, strings.Repeat("あ", MaxMaintenanceMessage+1)); err == nil {
		t.Error("201 runes accepted")
	}
	if err := s.SetMaintenanceMessage(ctx, "\xff"); err == nil {
		t.Error("invalid UTF-8 accepted")
	}
	m, err := s.MaintenanceInfo(ctx)
	if err != nil || !m.On || m.SinceMs != 1700000000000 || m.Message != strings.Repeat("あ", MaxMaintenanceMessage) {
		t.Errorf("info: %+v %v", m, err)
	}
	if err := s.SetMaintenanceMessage(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.MaintenanceInfo(ctx); m.Message != "" {
		t.Error("empty message did not delete")
	}
	_ = s.SetMaintenanceMessage(ctx, "x")
	if err := s.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.GetKV(ctx, MaintenanceMessageKey); v != "" {
		t.Error("unfreeze kept the message")
	}
}
