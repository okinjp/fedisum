package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// API tokens (schema step 4): personal access tokens for the user API
// (docs/API_DESIGN.md). Only the SHA-256 hash of a token is stored; the
// plaintext is shown once at issue time by the web layer and never kept.

// MaxAPITokens is the per-account cap on active (not revoked, not
// expired) API tokens.
const MaxAPITokens = 10

// ErrAPITokenLimit: the account already has MaxAPITokens active tokens.
var ErrAPITokenLimit = errors.New("api token limit reached")

// APIToken is one row of api_tokens. The hash is not part of the struct:
// nothing outside the lookup needs it, and it should not travel into
// logs or views.
type APIToken struct {
	ID         string
	AccountID  string
	Name       string
	Prefix     string // first characters of the token, for display
	Scopes     string // "read" / "read write"
	CreatedMs  int64
	ExpiresMs  sql.NullInt64 // NULL = no expiry
	LastUsedMs sql.NullInt64
	RevokedMs  sql.NullInt64 // NULL = active
}

// HasScope reports whether the token carries scope (write includes read).
func (t *APIToken) HasScope(scope string) bool {
	for _, s := range strings.Fields(t.Scopes) {
		if s == scope || (scope == "read" && s == "write") {
			return true
		}
	}
	return false
}

// Active reports whether the token can still authenticate at nowMs.
func (t *APIToken) Active(nowMs int64) bool {
	return !t.RevokedMs.Valid && (!t.ExpiresMs.Valid || t.ExpiresMs.Int64 > nowMs)
}

const apiTokenCols = `id,account_id,name,token_prefix,scopes,created_ms,expires_ms,last_used_ms,revoked_ms`

func scanAPIToken(sc interface{ Scan(...any) error }) (*APIToken, error) {
	var t APIToken
	err := sc.Scan(&t.ID, &t.AccountID, &t.Name, &t.Prefix, &t.Scopes, &t.CreatedMs, &t.ExpiresMs, &t.LastUsedMs, &t.RevokedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CreateAPIToken stores a new token's hash. It fails with
// ErrAPITokenLimit when the account already has MaxAPITokens active
// tokens. expiresMs <= 0 means no expiry.
func (s *Store) CreateAPIToken(ctx context.Context, accountID, name, hash, prefix, scopes string, expiresMs int64) (*APIToken, error) {
	now := Now()
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE account_id=? AND revoked_ms IS NULL AND (expires_ms IS NULL OR expires_ms>?)`, accountID, now).Scan(&n); err != nil {
		return nil, err
	}
	if n >= MaxAPITokens {
		return nil, ErrAPITokenLimit
	}
	t := &APIToken{ID: newID(12), AccountID: accountID, Name: name, Prefix: prefix, Scopes: scopes, CreatedMs: now}
	var exp any
	if expiresMs > 0 {
		exp = expiresMs
		t.ExpiresMs = sql.NullInt64{Int64: expiresMs, Valid: true}
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO api_tokens(id,account_id,name,token_hash,token_prefix,scopes,created_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)`,
		t.ID, accountID, name, hash, prefix, scopes, now, exp); err != nil {
		return nil, err
	}
	return t, nil
}

// APITokens lists the account's tokens, newest first (revoked and
// expired ones included until retention deletes them).
func (s *Store) APITokens(ctx context.Context, accountID string) ([]*APIToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE account_id=? ORDER BY created_ms DESC, id DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// APITokenByHash looks a token up by its SHA-256 hash (hex). Revoked and
// expired tokens are returned too; the caller checks Active, so the API
// can answer revoked, expired and unknown the same way.
func (s *Store) APITokenByHash(ctx context.Context, hash string) (*APIToken, error) {
	return scanAPIToken(s.DB.QueryRowContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE token_hash=?`, hash))
}

// RevokeAPIToken revokes one of the account's tokens at once. A token
// that is already revoked or expired is deleted instead (the management
// page's 削除). ErrNotFound when the account has no such token.
func (s *Store) RevokeAPIToken(ctx context.Context, accountID, id string) error {
	now := Now()
	res, err := s.DB.ExecContext(ctx, `UPDATE api_tokens SET revoked_ms=? WHERE id=? AND account_id=? AND revoked_ms IS NULL AND (expires_ms IS NULL OR expires_ms>?)`, now, id, accountID, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	// already revoked or expired: delete the row
	res, err = s.DB.ExecContext(ctx, `DELETE FROM api_tokens WHERE id=? AND account_id=?`, id, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchAPIToken records a use, at most once a minute per token: the
// UPDATE only lands when the stored time is older than that, so a busy
// script does not turn every read into a write.
func (s *Store) TouchAPIToken(ctx context.Context, id string) error {
	now := Now()
	_, err := s.DB.ExecContext(ctx, `UPDATE api_tokens SET last_used_ms=? WHERE id=? AND (last_used_ms IS NULL OR last_used_ms<?)`, now, id, now-60_000)
	return err
}

// apiTokensDDL is the table of schema step 4 (2026-12-08). It is part of
// schemaTmpl.
const apiTokensDDL = `
CREATE TABLE IF NOT EXISTS api_tokens (
  id VARCHAR(32) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  name VARCHAR(64) NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  token_prefix VARCHAR(16) NOT NULL,
  scopes VARCHAR(64) NOT NULL,
  created_ms BIGINT NOT NULL,
  expires_ms BIGINT,
  last_used_ms BIGINT,
  revoked_ms BIGINT
);
`

// stepAPITokens is schema step 4. Idempotent: the table and its indexes
// are created unless present.
func stepAPITokens(ctx context.Context, s *Store, q Querier) error {
	for _, st := range statements(apiTokensDDL) {
		if _, err := q.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	for _, ix := range []index{
		{name: "api_tokens_hash", table: "api_tokens", cols: "token_hash", unique: true},
		{name: "api_tokens_account", table: "api_tokens", cols: "account_id, created_ms"},
	} {
		if err := ensureIndex(ctx, s, q, ix); err != nil {
			return err
		}
	}
	return nil
}

// SummariesPage lists the account's finished summaries with a result,
// newest first, after the (createdMs, id) cursor (0, "" for the first
// page). It fetches limit+1 rows so the caller can tell whether a next
// page exists. Unfinished, failed and result-less runs are excluded
// (RecentResults' condition, with a cursor).
func (s *Store) SummariesPage(ctx context.Context, accountID string, cursorMs int64, cursorID string, limit int) ([]*Run, error) {
	where := `state='done' AND public_id IS NOT NULL AND result_json IS NOT NULL AND (account_id=? OR group_id IN (SELECT group_id FROM group_members WHERE account_id=?))`
	args := []any{accountID, accountID}
	if cursorMs > 0 {
		where += ` AND (created_ms<? OR (created_ms=? AND id<?))`
		args = append(args, cursorMs, cursorMs, cursorID)
	}
	args = append(args, limit+1)
	rows, err := s.DB.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE `+where+` ORDER BY created_ms DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
