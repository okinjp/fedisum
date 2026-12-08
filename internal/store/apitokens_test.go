package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestAPITokenLifecycle(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.DatabaseVersion(ctx); v != SchemaVersion() {
		t.Errorf("schema version %d, want %d", v, SchemaVersion())
	}
	exec(t, s, `INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a1','h.example','u1','alice','enc','{}',1)`)
	tok, err := s.CreateAPIToken(ctx, "a1", "diary", "hash1", "fds_ab12", "read", Now()+86400000)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.APITokenByHash(ctx, "hash1")
	if err != nil || got.ID != tok.ID || !got.Active(Now()) || !got.HasScope("read") || got.HasScope("write") {
		t.Errorf("by hash: %+v %v", got, err)
	}
	// touch records once, then throttles for a minute
	if err := s.TouchAPIToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	first, _ := s.APITokenByHash(ctx, "hash1")
	if !first.LastUsedMs.Valid {
		t.Fatal("last_used not recorded")
	}
	exec(t, s, fmt.Sprintf(`UPDATE api_tokens SET last_used_ms=%d WHERE id='%s'`, first.LastUsedMs.Int64-30000, tok.ID))
	if err := s.TouchAPIToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	again, _ := s.APITokenByHash(ctx, "hash1")
	if again.LastUsedMs.Int64 != first.LastUsedMs.Int64-30000 {
		t.Errorf("touch within a minute rewrote: %d", again.LastUsedMs.Int64)
	}
	// revoke is immediate; revoking again deletes the row
	if err := s.RevokeAPIToken(ctx, "a1", tok.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.APITokenByHash(ctx, "hash1")
	if got.Active(Now()) {
		t.Error("revoked token still active")
	}
	if err := s.RevokeAPIToken(ctx, "a1", tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.APITokenByHash(ctx, "hash1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted token lookup: %v", err)
	}
	if err := s.RevokeAPIToken(ctx, "a1", tok.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoke missing: %v", err)
	}
	// another account cannot revoke it
	other, _ := s.CreateAPIToken(ctx, "a1", "x", "hash2", "fds_cd34", "read", 0)
	if err := s.RevokeAPIToken(ctx, "someone-else", other.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoke other's: %v", err)
	}
}

func TestAPITokenLimit(t *testing.T) {
	ctx := context.Background()
	s, _ := Open(filepath.Join(t.TempDir(), "t.db"))
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a1','h.example','u1','alice','enc','{}',1)`)
	for i := 0; i < MaxAPITokens; i++ {
		if _, err := s.CreateAPIToken(ctx, "a1", "t", fmt.Sprintf("hash%d", i), "fds_ab12", "read", 0); err != nil {
			t.Fatalf("token %d: %v", i, err)
		}
	}
	if _, err := s.CreateAPIToken(ctx, "a1", "t", "hash-over", "fds_ab12", "read", 0); !errors.Is(err, ErrAPITokenLimit) {
		t.Errorf("over limit: %v", err)
	}
	// an expired token does not count against the limit
	exec(t, s, `UPDATE api_tokens SET expires_ms=1 WHERE token_hash='hash0'`)
	if _, err := s.CreateAPIToken(ctx, "a1", "t", "hash-over", "fds_ab12", "read", 0); err != nil {
		t.Errorf("after expiry: %v", err)
	}
}

func TestAPITokenExportImport(t *testing.T) {
	ctx := context.Background()
	src, _ := Open(filepath.Join(t.TempDir(), "src.db"))
	if err := src.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, src, `INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a1','h.example','u1','alice','enc','{}',1)`)
	live, _ := src.CreateAPIToken(ctx, "a1", "diary", "hash-live", "fds_ab12", "read", 0)
	dead, _ := src.CreateAPIToken(ctx, "a1", "old", "hash-dead", "fds_cd34", "read", 0)
	if err := src.RevokeAPIToken(ctx, "a1", dead.ID); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := src.Export(ctx, &buf, ExportOptions{}); err != nil {
		t.Fatal(err)
	}
	// default: tokens come along, revoked stays revoked
	dst, _ := Open(filepath.Join(t.TempDir(), "dst.db"))
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Import(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := dst.APITokenByHash(ctx, "hash-live")
	if err != nil || got.ID != live.ID || got.AccountID != "a1" || !got.Active(Now()) {
		t.Errorf("imported live token: %+v %v", got, err)
	}
	got, err = dst.APITokenByHash(ctx, "hash-dead")
	if err != nil || got.Active(Now()) {
		t.Errorf("imported revoked token: %+v %v", got, err)
	}
	// skip: nothing comes along
	dst2, _ := Open(filepath.Join(t.TempDir(), "dst2.db"))
	if err := dst2.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := dst2.Import(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{SkipAPITokens: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.Rows["api_tokens"] != 2 {
		t.Errorf("skipped rows counted: %v", st.Rows)
	}
	if _, err := dst2.APITokenByHash(ctx, "hash-live"); !errors.Is(err, ErrNotFound) {
		t.Errorf("skipped token present: %v", err)
	}
}
