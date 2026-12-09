package store

import (
	"context"
	"errors"
	"testing"
)

func groupAccounts(t *testing.T, s *Store, ids ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if _, err := s.UpsertAccount(ctx, Account{ID: id, Host: id + ".example", RemoteUserID: "u-" + id, Username: id, TokenEnc: "x"}); err != nil {
			t.Fatal(err)
		}
	}
}

// Linking creates the group with the initiator as owner, refuses
// a second group and a full group, and leaving hands ownership
// (and the group's runs) to the longest-standing member.
func TestGroupLinkLeave(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	groupAccounts(t, s, "a", "b", "c", "d")
	g, err := s.LinkAccount(ctx, "g1", "a", "b", 2)
	if err != nil || g.OwnerAccountID != "a" {
		t.Fatalf("link: %+v %v", g, err)
	}
	if _, err := s.LinkAccount(ctx, "g2", "a", "c", 2); !errors.Is(err, ErrGroupFull) {
		t.Errorf("full group: %v", err)
	}
	if _, err := s.LinkAccount(ctx, "g3", "c", "b", 20); !errors.Is(err, ErrInGroup) {
		t.Errorf("already grouped: %v", err)
	}
	if same, _ := s.SameGroup(ctx, "a", "b"); !same {
		t.Error("a and b should be in the same group")
	}
	if same, _ := s.SameGroup(ctx, "a", "c"); same {
		t.Error("a and c should not be in the same group")
	}
	// a group run, then the owner leaves: b inherits both
	if err := s.CreateRun(ctx, Run{ID: "gr", AccountID: "a", OwnerKey: "k", Target: TargetGroup, GroupID: g.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.LeaveGroup(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	g2, members, err := s.GroupOf(ctx, "b")
	if err != nil || g2.OwnerAccountID != "b" || len(members) != 1 {
		t.Fatalf("after owner leaves: %+v %d %v", g2, len(members), err)
	}
	r, err := s.GetRun(ctx, "gr")
	if err != nil || r.AccountID != "b" {
		t.Errorf("group run owner: %+v %v", r, err)
	}
	// the last member leaving dissolves the group and its runs
	if err := s.LeaveGroup(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GroupOf(ctx, "b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("dissolved: %v", err)
	}
	if _, err := s.GetRun(ctx, "gr"); !errors.Is(err, ErrNotFound) {
		t.Errorf("group run after dissolution: %v", err)
	}
	// deleting the owner account hands over the same way
	if _, err := s.LinkAccount(ctx, "g4", "c", "d", 20); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	g3, _, err := s.GroupOf(ctx, "d")
	if err != nil || g3.OwnerAccountID != "d" {
		t.Errorf("after owner deletion: %+v %v", g3, err)
	}
}

// Member targets default to home, save per member, normalize
// unknown values to home, and refuse non-members.
func TestGroupMemberTarget(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	groupAccounts(t, s, "a", "b", "c")
	g, err := s.LinkAccount(ctx, "g1", "a", "b", 20)
	if err != nil {
		t.Fatal(err)
	}
	_, members, err := s.GroupOf(ctx, "a")
	if err != nil || len(members) != 2 || members[0].Target != TargetHTL || members[1].Target != TargetHTL {
		t.Fatalf("default targets %+v err %v", members, err)
	}
	if err := s.SetGroupMemberTarget(ctx, g.ID, "a", TargetBoth); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroupMemberTarget(ctx, g.ID, "b", TargetLTL); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroupMemberTarget(ctx, g.ID, "b", "bogus"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroupMemberTarget(ctx, g.ID, "c", TargetLTL); !errors.Is(err, ErrNotFound) {
		t.Errorf("non-member: %v", err)
	}
	_, members, _ = s.GroupOf(ctx, "a")
	if members[0].Target != TargetBoth || members[1].Target != TargetHTL {
		t.Errorf("targets %q %q, want both/htl (bogus normalized)", members[0].Target, members[1].Target)
	}
	if got := MemberSourceKinds(TargetBoth); len(got) != 2 || got[0] != SourceHTL || got[1] != SourceLTL {
		t.Errorf("both kinds %v", got)
	}
}

// Unregistering (DeleteAccount) keeps the group's summaries that hold
// the account's timeline (user decision 2026-12-09, review M4): they
// belong to the group and stay for the remaining members, while the
// account's own runs go at once. Only the last member leaving takes
// the group's summaries with it.
func TestUnregisterKeepsGroupSummaries(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	groupAccounts(t, s, "a", "b", "c")
	g, err := s.LinkAccount(ctx, "g1", "a", "b", 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkAccount(ctx, "g1x", "a", "c", 20); err != nil {
		t.Fatal(err)
	}
	for _, r := range []Run{
		{ID: "gr", AccountID: "a", OwnerKey: "k", Target: TargetGroup, GroupID: g.ID},
		{ID: "own-b", AccountID: "b", OwnerKey: "kb", Target: TargetHTL},
		{ID: "own-a", AccountID: "a", OwnerKey: "ka", Target: TargetHTL},
	} {
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// a member unregisters: the group's summary stays, b's own goes
	if err := s.DeleteAccount(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRun(ctx, "gr"); err != nil {
		t.Errorf("group summary after a member unregistered: %v", err)
	}
	if _, err := s.GetRun(ctx, "own-b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the member's own run should be deleted: %v", err)
	}
	// the owner unregisters: the summary passes to c with the group
	if err := s.DeleteAccount(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRun(ctx, "gr"); err != nil || r.AccountID != "c" {
		t.Errorf("group summary after the owner unregistered: %+v %v", r, err)
	}
	if _, err := s.GetRun(ctx, "own-a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the owner's own run should be deleted: %v", err)
	}
	// the last member unregisters: the group and its summaries go
	if err := s.DeleteAccount(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRun(ctx, "gr"); !errors.Is(err, ErrNotFound) {
		t.Errorf("group summary after the last member: %v", err)
	}
}
