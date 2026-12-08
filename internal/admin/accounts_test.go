package admin

import (
	"context"
	"strings"
	"testing"
)

func TestAccounts(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	a, err := BuildAccounts(ctx, e, AccountsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, a)
	if len(a.Accounts) != 3 {
		t.Fatalf("accounts:\n%s", tb)
	}
	alice, bob, carol := a.Accounts[0], a.Accounts[1], a.Accounts[2]
	if alice.Acct != "@alice@mi.example" || alice.Tokens != 2 || alice.Devices != 2 || alice.Sessions != 1 || alice.DailyHour == nil || *alice.DailyHour != 7 ||
		alice.QuotaUsed != 3 || alice.LastState != "mapping" {
		t.Errorf("alice: %+v", alice)
	}
	if bob.API != "mastodon" || bob.QuotaUsed != 0 || bob.LastState != "failed" {
		t.Errorf("bob: %+v", bob)
	}
	if carol.Kind != "passive" || carol.LastState != "followee_notes" {
		t.Errorf("carol: %+v", carol)
	}
	if a, _ := BuildAccounts(ctx, e, AccountsOptions{Host: "MSTDN.example"}); len(a.Accounts) != 1 {
		t.Errorf("-host: %+v", a.Accounts)
	}
	if a, _ := BuildAccounts(ctx, e, AccountsOptions{Limit: 2}); len(a.Accounts) != 2 || !a.Truncated {
		t.Errorf("-limit: %d %v", len(a.Accounts), a.Truncated)
	}
}

func TestAccountShow(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	d, err := BuildAccountDetail(ctx, e, "@Alice@mi.example")
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, d)
	if len(d.TokenList) != 2 || d.TokenList[0].Label != "Firefox / Android" || len(d.Runs) != 3 || d.QuotaNext == nil {
		t.Errorf("alice:\n%s", tb)
	}
	d, err = BuildAccountDetail(ctx, e, "carol@mi.example")
	if err != nil {
		t.Fatal(err)
	}
	render(t, d)
	if d.Kind != "passive" || len(d.Runs) != 1 || d.TokenList != nil {
		t.Errorf("carol: %+v", d)
	}
	e.Redact, e.RedactKey = true, NewRedactKey(nil)
	if _, err := BuildAccountDetail(ctx, e, "@nobody@mi.example"); err == nil || strings.Contains(err.Error(), "nobody") {
		t.Errorf("unknown account (redacted): %v", err)
	}
	if _, err := BuildAccountDetail(ctx, e, "alice"); err == nil {
		t.Error("bad acct accepted")
	}
	d, _ = BuildAccountDetail(ctx, e, "@alice@mi.example")
	if tb, jb := render(t, d); strings.Contains(tb+jb, "alice") {
		t.Errorf("-redact shows the user:\n%s", tb)
	}
}
