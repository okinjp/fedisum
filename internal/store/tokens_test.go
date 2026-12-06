package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func countRows(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func newAccount(t *testing.T, s *Store, api string) *Account {
	t.Helper()
	ctx := context.Background()
	id, err := s.UpsertAccount(ctx, Account{ID: "acc-1", Host: "si.example", RemoteUserID: "u1", Username: "okin", TokenEnc: "enc-first", API: api})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Same device: the token is replaced and the old one queued with the grace
// period. Another device: a token is added and reported as a new device.
// Past MaxDeviceTokens the least recently used goes at once.
func TestDeviceTokens(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	a := newAccount(t, s, APIMastodon)

	id1, nd, err := s.PutDeviceToken(ctx, a, "dev-a", "enc-a1", "h-a1", "Firefox / Linux")
	if err != nil || nd {
		t.Fatalf("first device: %v new=%v", err, nd)
	}
	if err := s.CreateTokenSession(ctx, "sess-a", a.ID, id1, time.Hour); err != nil {
		t.Fatal(err)
	}
	id1b, nd, err := s.PutDeviceToken(ctx, a, "dev-a", "enc-a2", "h-a2", "Firefox / Linux")
	if err != nil || nd || id1b != id1 {
		t.Fatalf("same device again: %v new=%v id %s/%s", err, nd, id1, id1b)
	}
	revs, _ := s.DueRevocations(ctx, Now()+RevokeGrace.Milliseconds()+1000, 10)
	if len(revs) != 1 || revs[0].TokenHash != "h-a1" || revs[0].API != APIMastodon || revs[0].Host != "si.example" {
		t.Fatalf("queued: %+v", revs)
	}
	if now, _ := s.DueRevocations(ctx, Now(), 10); len(now) != 0 {
		t.Error("replaced token must wait for the grace period")
	}
	if tok, _ := s.SessionToken(ctx, "sess-a"); tok != id1 {
		t.Errorf("session of the same device kept: %q", tok)
	}
	if acc, _ := s.GetAccount(ctx, a.ID); acc.TokenEnc != "enc-a2" {
		t.Errorf("accounts.token_enc %q", acc.TokenEnc)
	}

	_, nd, err = s.PutDeviceToken(ctx, a, "dev-b", "enc-b", "h-b", "Safari / iOS")
	if err != nil || !nd {
		t.Fatalf("second device: %v new=%v", err, nd)
	}
	for _, d := range []string{"dev-c", "dev-d", "dev-e"} {
		if _, _, err := s.PutDeviceToken(ctx, a, d, "enc-"+d, "h-"+d, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, a.ID); n != MaxDeviceTokens {
		t.Fatalf("%d tokens", n)
	}
	// make dev-a the least recently used
	s.DB.Exec(`UPDATE account_tokens SET last_used_ms=1 WHERE id=?`, id1)
	if _, _, err := s.PutDeviceToken(ctx, a, "dev-f", "enc-f", "h-f", ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, a.ID); n != MaxDeviceTokens {
		t.Fatalf("after eviction %d tokens", n)
	}
	if _, err := s.Token(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Error("least recently used token kept")
	}
	if _, err := s.SessionToken(ctx, "sess-a"); !errors.Is(err, ErrNotFound) {
		t.Error("evicted device's session kept")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM token_revocations WHERE token_hash='h-a2' AND due_ms<=?`, Now()); n != 1 {
		t.Error("evicted token not revoked at once")
	}
}

// Logging out revokes the device's token, except the account's last one,
// which stays (ended) for the scheduled summaries. A rejected token is
// dropped without revoking; DeleteAccount queues every token.
func TestEndDropDeleteTokens(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	a := newAccount(t, s, APIMisskey)
	ida, _, _ := s.PutDeviceToken(ctx, a, "dev-a", "enc-a", "h-a", "")
	idb, _, _ := s.PutDeviceToken(ctx, a, "dev-b", "enc-b", "h-b", "")
	if n := countRows(t, s, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, a.ID); n != 2 {
		t.Fatalf("%d tokens", n)
	}
	s.CreateTokenSession(ctx, "sess-b", a.ID, idb, time.Hour)
	revoked, err := s.EndToken(ctx, a, idb)
	if err != nil || !revoked {
		t.Fatalf("end dev-b: %v %v", revoked, err)
	}
	if _, err := s.SessionToken(ctx, "sess-b"); !errors.Is(err, ErrNotFound) {
		t.Error("session kept")
	}
	s.CreateTokenSession(ctx, "sess-a", a.ID, ida, time.Hour)
	revoked, err = s.EndToken(ctx, a, ida)
	if err != nil || revoked {
		t.Fatalf("end the last token: revoked=%v %v", revoked, err)
	}
	if tk, err := s.Token(ctx, ida); err != nil || !tk.Ended {
		t.Fatalf("last token: %+v %v", tk, err)
	}
	if _, err := s.SessionToken(ctx, "sess-a"); !errors.Is(err, ErrNotFound) {
		t.Error("session of the last token kept")
	}
	// logging in again on dev-a reuses (and un-ends) its token, no new device
	if id, nd, _ := s.PutDeviceToken(ctx, a, "dev-a", "enc-a2", "h-a2", ""); id != ida || nd {
		t.Errorf("re-login: %s new=%v", id, nd)
	}
	if tk, _ := s.Token(ctx, ida); tk.Ended {
		t.Error("still ended")
	}

	idc, _, _ := s.PutDeviceToken(ctx, a, "dev-c", "enc-c", "h-c", "")
	tc, _ := s.Token(ctx, idc)
	before := countRows(t, s, `SELECT COUNT(*) FROM token_revocations`)
	left, err := s.DropToken(ctx, tc)
	if err != nil || left != 1 {
		t.Fatalf("drop: %d %v", left, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM token_revocations`) != before {
		t.Error("a rejected token must not be queued")
	}
	if acc, _ := s.GetAccount(ctx, a.ID); acc.TokenEnc != "enc-a2" {
		t.Errorf("accounts.token_enc after drop: %q", acc.TokenEnc)
	}
	if in, _ := s.TokenInUse(ctx, "si.example", "h-a2"); !in {
		t.Error("current token not in use")
	}

	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM token_revocations WHERE token_hash='h-a2' AND due_ms<=?`, Now()); n != 1 {
		t.Error("unregistering must revoke the tokens at once")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM account_tokens`); n != 0 {
		t.Errorf("%d tokens left", n)
	}
	if in, _ := s.TokenInUse(ctx, "si.example", "h-a2"); in {
		t.Error("deleted account's token in use")
	}
}

// A session from before per-device tokens is attached to the device's
// token; an account without token rows gets accounts.token_enc as one.
func TestAttachAndBestToken(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	a := newAccount(t, s, APIMisskey)
	if err := s.CreateWebSession(ctx, "old", a.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	// UpsertAccount alone leaves no token row: BestToken makes it
	bt, err := s.BestToken(ctx, a.ID)
	if err != nil || bt.TokenEnc != "enc-first" || bt.DeviceID.Valid {
		t.Fatalf("best: %+v %v", bt, err)
	}
	id, err := s.AttachSession(ctx, "old", a.ID, "dev-x")
	if err != nil || id != bt.ID {
		t.Fatalf("attach: %q %v", id, err)
	}
	if tk, _ := s.Token(ctx, id); tk.DeviceID.String != "dev-x" {
		t.Errorf("claimed by %v", tk.DeviceID)
	}
	if tok, _ := s.SessionToken(ctx, "old"); tok != id {
		t.Errorf("session token %q", tok)
	}
	s.CreateWebSession(ctx, "old2", a.ID, time.Hour)
	if id2, err := s.AttachSession(ctx, "old2", a.ID, "dev-y"); err != nil || id2 != "" {
		t.Errorf("nothing to attach: %q %v", id2, err)
	}
	if err := s.TokenWorked(ctx, bt, "hash"); err != nil {
		t.Fatal(err)
	}
	if tk, _ := s.Token(ctx, id); tk.TokenHash != "hash" {
		t.Errorf("hash %q", tk.TokenHash)
	}
}

func TestOAuthStateAndApp(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if err := s.PutOAuthState(ctx, "st", "si.example", "venc"); err != nil {
		t.Fatal(err)
	}
	if h, v, err := s.TakeOAuthState(ctx, "st"); err != nil || h != "si.example" || v != "venc" {
		t.Fatalf("take: %q %q %v", h, v, err)
	}
	if _, _, err := s.TakeOAuthState(ctx, "st"); !errors.Is(err, ErrNotFound) {
		t.Error("state used twice")
	}
	s.PutOAuthState(ctx, "old", "si.example", "v")
	s.DB.Exec(`UPDATE oauth_states SET created_ms=? WHERE state='old'`, Now()-OAuthStateTTL.Milliseconds()-1)
	if _, _, err := s.TakeOAuthState(ctx, "old"); !errors.Is(err, ErrNotFound) {
		t.Error("expired state accepted")
	}
	app := OAuthApp{Host: "si.example", ClientID: "cid", ClientSecretEnc: "senc", RedirectURI: "https://f.example/oauth/callback",
		Scopes: "read", AuthEndpoint: "https://si.example/oauth/authorize", TokenEndpoint: "https://si.example/oauth/token", RevokeEndpoint: "https://si.example/oauth/revoke"}
	if err := s.PutOAuthApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	app.ClientID = "cid2"
	if err := s.PutOAuthApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	if got, err := s.OAuthAppOf(ctx, "si.example"); err != nil || got.ClientID != "cid2" || got.RevokeEndpoint != app.RevokeEndpoint {
		t.Fatalf("app: %+v %v", got, err)
	}
	if err := s.DeleteOAuthApp(ctx, "si.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OAuthAppOf(ctx, "si.example"); !errors.Is(err, ErrNotFound) {
		t.Error("app kept")
	}
}
