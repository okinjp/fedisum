package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func pendingRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// fillPending inserts n rows created at ms into table (miauth_sessions or
// oauth_states) in one transaction.
func fillPending(t *testing.T, s *Store, table string, n int, ms int64) {
	t.Helper()
	tx, err := s.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < n; i++ {
		var err error
		if table == "miauth_sessions" {
			_, err = tx.Exec(`INSERT INTO miauth_sessions(session,host,created_ms) VALUES(?,?,?)`, fmt.Sprintf("s%d-%d", ms, i), "h.example", ms)
		} else {
			_, err = tx.Exec(`INSERT INTO oauth_states(state,host,verifier_enc,created_ms) VALUES(?,?,?,?)`, fmt.Sprintf("s%d-%d", ms, i), "h.example", "v", ms)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Regression (leak audit 2026-12-08): anonymous logins added a pending
// MiAuth session or OAuth state each, without bound until Cleanup (TTL
// plus up to 10 minutes). Now expired ones are deleted before each insert
// and at most MaxPendingSignins of each kind are kept.
func TestPendingSigninsCapped(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		table string
		put   func(s *Store, id string) error
	}{
		{"miauth_sessions", func(s *Store, id string) error { return s.PutSession(ctx, id, "h.example") }},
		{"oauth_states", func(s *Store, id string) error { return s.PutOAuthState(ctx, id, "h.example", "v") }},
	} {
		s, _ := openTest(t)
		fillPending(t, s, c.table, MaxPendingSignins, Now())
		if err := c.put(s, "one-more"); !errors.Is(err, ErrTooManyPending) {
			t.Fatalf("%s: at the cap: err = %v", c.table, err)
		}
		if n := pendingRows(t, s, c.table); n != MaxPendingSignins {
			t.Fatalf("%s: %d rows", c.table, n)
		}
		// the same rows, expired: the insert deletes them first
		if _, err := s.DB.Exec(`UPDATE `+c.table+` SET created_ms=?`, Now()-16*60*1000); err != nil {
			t.Fatal(err)
		}
		if err := c.put(s, "fresh"); err != nil {
			t.Fatalf("%s: after expiry: %v", c.table, err)
		}
		if n := pendingRows(t, s, c.table); n != 1 {
			t.Errorf("%s: %d rows after the expired ones were deleted", c.table, n)
		}
	}
}

// Regression (leak audit 2026-12-08): oauth_apps had no retention rule.
// A registration with no account, sign-in in progress or pending
// revocation on its host goes OAuthAppKeep after it was made; gc
// -dry-run (CleanupPlan) counts it.
func TestOAuthAppsRetention(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	now := Now()
	old := now - OAuthAppKeep.Milliseconds() - 1000
	app := func(host string, created int64) {
		if _, err := s.DB.Exec(`INSERT INTO oauth_apps(host,client_id,client_secret_enc,redirect_uri,scopes,auth_endpoint,token_endpoint,revoke_endpoint,created_ms) VALUES(?,?,?,?,?,?,?,?,?)`,
			host, "cid", "sec", "https://x/cb", "read", "a", "t", "r", created); err != nil {
			t.Fatal(err)
		}
	}
	app("unused.example", old)
	app("fresh.example", now-1000)
	app("account.example", old)
	app("misskey-account.example", old) // a misskey account does not use the registration
	app("signing-in.example", old)
	app("stale-state.example", old)
	app("revoking.example", old)
	if _, err := s.UpsertAccount(ctx, Account{ID: "a1", Host: "account.example", RemoteUserID: "1", Username: "u", TokenEnc: "x", API: APIMastodon}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertAccount(ctx, Account{ID: "a2", Host: "misskey-account.example", RemoteUserID: "2", Username: "u", TokenEnc: "x", API: APIMisskey}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutOAuthState(ctx, "st1", "signing-in.example", "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO oauth_states(state,host,verifier_enc,created_ms) VALUES('st2','stale-state.example','v',?)`, now-OAuthStateTTL.Milliseconds()-1000); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO token_revocations(id,host,api,token_enc,token_hash,due_ms,attempts,created_ms) VALUES('r1','revoking.example','mastodon','x','h',0,0,?)`, now); err != nil {
		t.Fatal(err)
	}
	plan, err := s.CleanupPlanAt(ctx, Retention{}, now)
	if err != nil {
		t.Fatal(err)
	}
	planned := -1
	for _, p := range plan {
		if p.Table == "oauth_apps" {
			planned = p.Rows
		}
	}
	if planned != 3 {
		t.Errorf("gc -dry-run plan: oauth_apps rows %d, want 3 (unused, misskey-account, stale-state)", planned)
	}
	if _, err := s.Cleanup(ctx, Retention{}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(`SELECT host FROM oauth_apps ORDER BY host`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var h string
		rows.Scan(&h)
		left = append(left, h)
	}
	want := "[account.example fresh.example revoking.example signing-in.example]"
	if fmt.Sprint(left) != want {
		t.Errorf("left %v, want %s", left, want)
	}
}
