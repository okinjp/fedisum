package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Per-device tokens (design memo §12, §15, §16).
//
// Every login (MiAuth or OAuth) gets its own token, kept in account_tokens
// with the device it was made on: a long-lived signed cookie (web layer)
// names the device. A second login on the same device replaces that
// device's token, and the old one is revoked on its server after a grace
// period (token_revocations), so a step still running with it finishes. A
// login on another device adds a token; past MaxDeviceTokens the least
// recently used one is revoked. Runs use the token that last worked;
// accounts.token_enc keeps a copy of it, so an older fedisum (a rollback)
// still finds a working token there.
const (
	// MaxDeviceTokens is how many devices' tokens an account keeps.
	MaxDeviceTokens = 5
	// RevokeGrace is how long a replaced token stays valid before it is
	// revoked (a step running with it finishes first).
	RevokeGrace = 10 * time.Minute
	// RevokeKeep is how long a revocation that keeps failing is retried
	// before the encrypted token is dropped anyway.
	RevokeKeep = 24 * time.Hour
	// OAuthStateTTL is how long an OAuth authorization may take.
	OAuthStateTTL = 10 * time.Minute
)

// TokenHash identifies a token without storing it in clear (hex SHA-256).
func TokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func newID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// AccountToken is one device's token of an account.
type AccountToken struct {
	ID        string
	AccountID string
	// DeviceID is the device cookie's id; NULL for a token from before
	// per-device tokens (schema step 2) not yet claimed by a device.
	DeviceID   sql.NullString
	TokenEnc   string
	TokenHash  string // "" for a token copied by the migration, until used
	Label      string // "Firefox / Android"
	CreatedMs  int64
	LastUsedMs int64 // the last login or page view with it
	LastOKMs   int64 // the last API call that succeeded with it
	// Ended: the device logged out but this was the account's last token,
	// kept for the scheduled summaries (no session uses it).
	Ended bool
}

const tokenCols = `id,account_id,device_id,token_enc,token_hash,label,created_ms,last_used_ms,last_ok_ms,ended`

func scanToken(sc interface{ Scan(...any) error }) (*AccountToken, error) {
	var t AccountToken
	var ended int
	err := sc.Scan(&t.ID, &t.AccountID, &t.DeviceID, &t.TokenEnc, &t.TokenHash, &t.Label, &t.CreatedMs, &t.LastUsedMs, &t.LastOKMs, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	t.Ended = ended != 0
	return &t, err
}

// PutDeviceToken stores the token a login on device got. It replaces the
// device's previous token (queued for revocation after RevokeGrace) or
// adds one, evicting the least recently used token past MaxDeviceTokens
// (revoked at once, its sessions end). accounts.token_enc gets the new
// token. newDevice reports a login on a device the account had no token
// for while it had others (the bot tells the user about such logins).
func (s *Store) PutDeviceToken(ctx context.Context, acc *Account, device, tokenEnc, tokenHash, label string) (tokenID string, newDevice bool, err error) {
	for try := 0; ; try++ {
		tokenID, newDevice, err = s.putDeviceToken(ctx, acc, device, tokenEnc, tokenHash, label)
		if err != nil && isUniqueViolation(err) && try == 0 {
			continue // the same device logging in twice at once: once more
		}
		return
	}
}

func (s *Store) putDeviceToken(ctx context.Context, acc *Account, device, tokenEnc, tokenHash, label string) (string, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	now := Now()
	api := acc.API
	if api == "" {
		api = APIMisskey
	}
	old, err := scanToken(tx.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE account_id=? AND device_id=?`+s.Dialect.ForUpdate(), acc.ID, device))
	var id string
	newDevice := false
	switch {
	case err == nil:
		id = old.ID
		if old.TokenHash != tokenHash {
			if err := queueRevocation(ctx, tx, acc.Host, api, old.TokenEnc, old.TokenHash, now+RevokeGrace.Milliseconds()); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE account_tokens SET token_enc=?, token_hash=?, label=?, last_used_ms=?, last_ok_ms=?, ended=0 WHERE id=?`,
			tokenEnc, tokenHash, label, now, now, id); err != nil {
			return "", false, err
		}
	case errors.Is(err, ErrNotFound):
		// a token from before per-device tokens, not claimed yet, becomes
		// this device's (replaced like any other)
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, acc.ID).Scan(&n); err != nil {
			return "", false, err
		}
		legacy, lerr := scanToken(tx.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE account_id=? AND device_id IS NULL ORDER BY created_ms LIMIT 1`, acc.ID))
		if lerr == nil {
			id = legacy.ID
			if legacy.TokenHash != tokenHash {
				if err := queueRevocation(ctx, tx, acc.Host, api, legacy.TokenEnc, legacy.TokenHash, now+RevokeGrace.Milliseconds()); err != nil {
					return "", false, err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE account_tokens SET device_id=?, token_enc=?, token_hash=?, label=?, last_used_ms=?, last_ok_ms=?, ended=0 WHERE id=?`,
				device, tokenEnc, tokenHash, label, now, now, id); err != nil {
				return "", false, err
			}
			newDevice = n > 1
		} else if errors.Is(lerr, ErrNotFound) {
			id = newID(15)
			if _, err := tx.ExecContext(ctx, `INSERT INTO account_tokens(`+tokenCols+`) VALUES(?,?,?,?,?,?,?,?,?,0)`,
				id, acc.ID, device, tokenEnc, tokenHash, label, now, now, now); err != nil {
				return "", false, err
			}
			newDevice = n > 0
		} else {
			return "", false, lerr
		}
	default:
		return "", false, err
	}
	// past the cap: revoke the least recently used other tokens
	for {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, acc.ID).Scan(&n); err != nil {
			return "", false, err
		}
		if n <= MaxDeviceTokens {
			break
		}
		ev, err := scanToken(tx.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE account_id=? AND id<>? ORDER BY last_used_ms, created_ms LIMIT 1`, acc.ID, id))
		if err != nil {
			return "", false, err
		}
		if err := removeToken(ctx, tx, acc.Host, api, ev, now); err != nil {
			return "", false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET token_enc=? WHERE id=?`, tokenEnc, acc.ID); err != nil {
		return "", false, err
	}
	return id, newDevice, tx.Commit()
}

// removeToken queues t for revocation now and deletes it with its sessions.
func removeToken(ctx context.Context, tx execer, host, api string, t *AccountToken, now int64) error {
	if err := queueRevocation(ctx, tx, host, api, t.TokenEnc, t.TokenHash, now); err != nil {
		return err
	}
	for _, q := range []string{`DELETE FROM web_sessions WHERE token_id=?`, `DELETE FROM account_tokens WHERE id=?`} {
		if _, err := tx.ExecContext(ctx, q, t.ID); err != nil {
			return err
		}
	}
	return nil
}

func queueRevocation(ctx context.Context, x execer, host, api, tokenEnc, tokenHash string, due int64) error {
	_, err := x.ExecContext(ctx, `INSERT INTO token_revocations(id,host,api,token_enc,token_hash,due_ms,attempts,created_ms) VALUES(?,?,?,?,?,?,0,?)`,
		newID(16), host, api, tokenEnc, tokenHash, due, Now())
	return err
}

// syncAccountToken copies the account's best token (the one that last
// worked) to accounts.token_enc, for a rollback to an older fedisum.
func syncAccountToken(ctx context.Context, x execer, accountID string) error {
	_, err := x.ExecContext(ctx, `UPDATE accounts SET token_enc=(SELECT token_enc FROM account_tokens WHERE account_id=? ORDER BY last_ok_ms DESC, created_ms DESC LIMIT 1) WHERE id=? AND EXISTS (SELECT 1 FROM account_tokens WHERE account_id=?)`,
		accountID, accountID, accountID)
	return err
}

// Tokens lists the account's tokens, the most recently used first.
func (s *Store) Tokens(ctx context.Context, accountID string) ([]*AccountToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE account_id=? ORDER BY last_used_ms DESC, created_ms DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccountToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Token returns one token.
func (s *Store) Token(ctx context.Context, id string) (*AccountToken, error) {
	return scanToken(s.DB.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE id=?`, id))
}

// BestToken is the token a run uses: the one that last worked. An account
// without token rows (imported from an export made before per-device
// tokens) gets its accounts.token_enc as a device-less token first.
func (s *Store) BestToken(ctx context.Context, accountID string) (*AccountToken, error) {
	q := `SELECT ` + tokenCols + ` FROM account_tokens WHERE account_id=? ORDER BY last_ok_ms DESC, created_ms DESC LIMIT 1`
	t, err := scanToken(s.DB.QueryRowContext(ctx, q, accountID))
	if !errors.Is(err, ErrNotFound) {
		return t, err
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO account_tokens(`+tokenCols+`) SELECT id,id,NULL,token_enc,'','',created_ms,created_ms,created_ms,0 FROM accounts WHERE id=? AND NOT EXISTS (SELECT 1 FROM account_tokens WHERE account_id=?)`, accountID, accountID); err != nil && !isUniqueViolation(err) {
		return nil, err
	}
	return scanToken(s.DB.QueryRowContext(ctx, q, accountID))
}

// TokenWorked records a successful API call with the token (and its hash
// when the migration left it empty), and keeps accounts.token_enc on it.
func (s *Store) TokenWorked(ctx context.Context, t *AccountToken, hash string) error {
	now := Now()
	if _, err := s.DB.ExecContext(ctx, `UPDATE account_tokens SET last_ok_ms=?, token_hash=? WHERE id=?`, now, hash, t.ID); err != nil {
		return err
	}
	t.LastOKMs, t.TokenHash = now, hash
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET token_enc=? WHERE id=?`, t.TokenEnc, t.AccountID)
	return err
}

// TouchToken records a page view with the token (at most once a minute).
func (s *Store) TouchToken(ctx context.Context, id string) error {
	now := Now()
	_, err := s.DB.ExecContext(ctx, `UPDATE account_tokens SET last_used_ms=? WHERE id=? AND last_used_ms<?`, now, id, now-60_000)
	return err
}

// DropToken forgets a token its server rejected (401): the token and the
// sessions using it go, nothing is revoked (the server no longer accepts
// it). It reports how many tokens the account has left.
func (s *Store) DropToken(ctx context.Context, t *AccountToken) (left int, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM web_sessions WHERE token_id=?`, `DELETE FROM account_tokens WHERE id=?`} {
		if _, err := tx.ExecContext(ctx, q, t.ID); err != nil {
			return 0, err
		}
	}
	if err := syncAccountToken(ctx, tx, t.AccountID); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, t.AccountID).Scan(&left); err != nil {
		return 0, err
	}
	return left, tx.Commit()
}

// EndToken ends a device (logout, or "終了" on the sessions page): its
// sessions are deleted and its token revoked, except the account's last
// token, which is kept (marked ended) so the scheduled summaries go on.
// It reports whether the token was revoked.
func (s *Store) EndToken(ctx context.Context, acc *Account, tokenID string) (revoked bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t, err := scanToken(tx.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE id=? AND account_id=?`+s.Dialect.ForUpdate(), tokenID, acc.ID))
	if err != nil {
		return false, err
	}
	revoked, err = endTokenTx(ctx, tx, acc.Host, acc.API, acc.ID, t)
	if err != nil {
		return false, err
	}
	return revoked, tx.Commit()
}

// DeviceToken is accountID's live (not ended) token made by a login on
// device, or ErrNotFound. Instant switching binds only to such a token:
// one this browser was itself given.
func (s *Store) DeviceToken(ctx context.Context, device, accountID string) (*AccountToken, error) {
	if device == "" {
		return nil, ErrNotFound
	}
	return scanToken(s.DB.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE device_id=? AND account_id=? AND ended=0`, device, accountID))
}

// DeviceAccount is one account this device has logged in as: a switch
// candidate on the account-switching page.
type DeviceAccount struct {
	AccountID  string
	Username   string
	Host       string
	LastUsedMs int64
}

// DeviceAccounts lists the accounts with a live token on device, most
// recently used first, leaving out exclude (the account logged in now)
// and ended tokens (a device that logged out is not a candidate again).
func (s *Store) DeviceAccounts(ctx context.Context, device, exclude string, limit int) ([]DeviceAccount, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id,a.username,a.host,t.last_used_ms FROM account_tokens t JOIN accounts a ON a.id=t.account_id WHERE t.device_id=? AND t.account_id<>? AND t.ended=0 ORDER BY t.last_used_ms DESC, t.created_ms DESC LIMIT ?`, device, exclude, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceAccount
	for rows.Next() {
		var d DeviceAccount
		if err := rows.Scan(&d.AccountID, &d.Username, &d.Host, &d.LastUsedMs); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// EndDeviceToken ends accountID's token on device only (removing it from
// the switch candidates): like EndToken, its sessions go and the token
// is revoked, except the account's last token, which is kept marked
// ended. Other devices and the account itself are untouched.
func (s *Store) EndDeviceToken(ctx context.Context, device, accountID string) (revoked bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var host, api string
	var t AccountToken
	var ended int
	err = tx.QueryRowContext(ctx, `SELECT a.host,a.api,t.id,t.account_id,t.device_id,t.token_enc,t.token_hash,t.label,t.created_ms,t.last_used_ms,t.last_ok_ms,t.ended FROM account_tokens t JOIN accounts a ON a.id=t.account_id WHERE t.device_id=? AND t.account_id=?`+s.Dialect.ForUpdate(), device, accountID).
		Scan(&host, &api, &t.ID, &t.AccountID, &t.DeviceID, &t.TokenEnc, &t.TokenHash, &t.Label, &t.CreatedMs, &t.LastUsedMs, &t.LastOKMs, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	t.Ended = ended != 0
	revoked, err = endTokenTx(ctx, tx, host, api, accountID, &t)
	if err != nil {
		return false, err
	}
	return revoked, tx.Commit()
}

// endTokenTx is EndToken's body inside a transaction.
func endTokenTx(ctx context.Context, tx *Tx, host, api, accountID string, t *AccountToken) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens WHERE account_id=?`, accountID).Scan(&n); err != nil {
		return false, err
	}
	if api == "" {
		api = APIMisskey
	}
	if n <= 1 {
		for _, q := range []string{`DELETE FROM web_sessions WHERE token_id=?`, `UPDATE account_tokens SET ended=1 WHERE id=?`} {
			if _, err := tx.ExecContext(ctx, q, t.ID); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if err := removeToken(ctx, tx, host, api, t, Now()); err != nil {
		return false, err
	}
	if err := syncAccountToken(ctx, tx, accountID); err != nil {
		return false, err
	}
	return true, nil
}

// ---- revocation queue ----

// Revocation is a token waiting to be revoked on its server.
type Revocation struct {
	ID, Host, API, TokenEnc, TokenHash string
	Attempts                           int
	CreatedMs                          int64
}

// DueRevocations returns up to limit revocations due by now.
func (s *Store) DueRevocations(ctx context.Context, now int64, limit int) ([]Revocation, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,host,api,token_enc,token_hash,attempts,created_ms FROM token_revocations WHERE due_ms<=? ORDER BY due_ms LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revocation
	for rows.Next() {
		var r Revocation
		if err := rows.Scan(&r.ID, &r.Host, &r.API, &r.TokenEnc, &r.TokenHash, &r.Attempts, &r.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DoneRevocation removes a revocation (done, or given up).
func (s *Store) DoneRevocation(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM token_revocations WHERE id=?`, id)
	return err
}

// RetryRevocation puts a revocation off until next.
func (s *Store) RetryRevocation(ctx context.Context, id string, next int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE token_revocations SET due_ms=?, attempts=attempts+1 WHERE id=?`, next, id)
	return err
}

// TokenInUse reports whether a token with this hash is still an account's
// token on host (a token is never revoked while in use: §11 A-4).
func (s *Store) TokenInUse(ctx context.Context, host, hash string) (bool, error) {
	if hash == "" {
		return false, nil
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens t JOIN accounts a ON a.id=t.account_id WHERE a.host=? AND t.token_hash=?`, host, hash).Scan(&n)
	return n > 0, err
}

// UnhashedTokens returns tokens whose hash is not known yet (copied by the
// migration); the caller decrypts them and calls SetTokenHash.
func (s *Store) UnhashedTokens(ctx context.Context, limit int) ([]*AccountToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+tokenCols+` FROM account_tokens WHERE token_hash='' LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccountToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetTokenHash fills in a token's hash.
func (s *Store) SetTokenHash(ctx context.Context, id, hash string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE account_tokens SET token_hash=? WHERE id=? AND token_hash=''`, hash, id)
	return err
}

// ---- web sessions bound to a device token ----

// CreateTokenSession is CreateWebSession for the session of a device token.
func (s *Store) CreateTokenSession(ctx context.Context, id, accountID, tokenID string, ttl time.Duration) error {
	now := Now()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_ms < ?`, now); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO web_sessions(id,account_id,token_id,created_ms,expires_ms) VALUES(?,?,?,?,?)`, id, accountID, tokenID, now, now+ttl.Milliseconds())
	return err
}

// CreateBorrowedSession is CreateTokenSession for an instant switch
// (review M2): the session borrows tokenID, a token an earlier login
// left on this device, and logging out of it ends the session only
// (SessionBorrowed), never the token or another device.
func (s *Store) CreateBorrowedSession(ctx context.Context, id, accountID, tokenID string, ttl time.Duration) error {
	now := Now()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_ms < ?`, now); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO web_sessions(id,account_id,token_id,created_ms,expires_ms,borrowed) VALUES(?,?,?,?,?,1)`, id, accountID, tokenID, now, now+ttl.Milliseconds())
	return err
}

// SessionBorrowed reports whether a live session was made by an
// instant switch (CreateBorrowedSession).
func (s *Store) SessionBorrowed(ctx context.Context, sessionID string) (bool, error) {
	var b int
	err := s.DB.QueryRowContext(ctx, `SELECT borrowed FROM web_sessions WHERE id=? AND expires_ms>=?`, sessionID, Now()).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return b != 0, err
}

// addBorrowedColumn (part of schema step 6): web_sessions.borrowed.
// Idempotent (added unless present; existing sessions are not borrowed).
func addBorrowedColumn(ctx context.Context, s *Store, q Querier) error {
	if _, err := q.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS web_sessions (id VARCHAR(64) PRIMARY KEY, account_id VARCHAR(32) NOT NULL, token_id VARCHAR(32), created_ms BIGINT NOT NULL, expires_ms BIGINT NOT NULL)`); err != nil {
		return err
	}
	_, err := addColumnIfMissing(ctx, s, q, "web_sessions", "borrowed", "SMALLINT NOT NULL DEFAULT 0")
	return err
}

// SessionToken returns the device token of a live session ("" for a
// session from before per-device tokens, not attached yet).
func (s *Store) SessionToken(ctx context.Context, sessionID string) (string, error) {
	var tok sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT token_id FROM web_sessions WHERE id=? AND expires_ms>=?`, sessionID, Now()).Scan(&tok)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return tok.String, err
}

// AttachSession binds a session from before per-device tokens to the
// device's token: the token the device already has, else the account's
// device-less token (which becomes the device's). It returns the token id,
// or "" when there is none to attach.
func (s *Store) AttachSession(ctx context.Context, sessionID, accountID, device string) (string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM account_tokens WHERE account_id=? AND device_id=?`, accountID, device).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT id FROM account_tokens WHERE account_id=? AND device_id IS NULL ORDER BY created_ms LIMIT 1`, accountID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE account_tokens SET device_id=? WHERE id=? AND device_id IS NULL`, device, id); err != nil {
				return "", err
			}
		}
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE web_sessions SET token_id=? WHERE id=?`, id, sessionID); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// SessionCount is how many live sessions use each of the account's tokens.
func (s *Store) SessionCount(ctx context.Context, accountID string) (map[string]int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT token_id, COUNT(*) FROM web_sessions WHERE account_id=? AND token_id IS NOT NULL AND expires_ms>=? GROUP BY token_id`, accountID, Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ---- OAuth (the Mastodon API) ----

// OAuthApp is fedisum's client registration on one server.
type OAuthApp struct {
	Host            string
	ClientID        string
	ClientSecretEnc string
	RedirectURI     string
	Scopes          string
	AuthEndpoint    string
	TokenEndpoint   string
	RevokeEndpoint  string
	CreatedMs       int64
}

const oauthAppCols = `host,client_id,client_secret_enc,redirect_uri,scopes,auth_endpoint,token_endpoint,revoke_endpoint,created_ms`

// OAuthAppOf returns the registration on host.
func (s *Store) OAuthAppOf(ctx context.Context, host string) (*OAuthApp, error) {
	var a OAuthApp
	err := s.DB.QueryRowContext(ctx, `SELECT `+oauthAppCols+` FROM oauth_apps WHERE host=?`, host).Scan(
		&a.Host, &a.ClientID, &a.ClientSecretEnc, &a.RedirectURI, &a.Scopes, &a.AuthEndpoint, &a.TokenEndpoint, &a.RevokeEndpoint, &a.CreatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

// PutOAuthApp stores (or replaces) the registration on a.Host.
func (s *Store) PutOAuthApp(ctx context.Context, a OAuthApp) error {
	cols := []string{"host", "client_id", "client_secret_enc", "redirect_uri", "scopes", "auth_endpoint", "token_endpoint", "revoke_endpoint", "created_ms"}
	d := s.Dialect
	var set []string
	for _, c := range cols[1:] {
		set = append(set, c+"="+d.New(c))
	}
	_, err := s.DB.ExecContext(ctx, d.Upsert("oauth_apps", cols, []string{"host"}, set...),
		a.Host, a.ClientID, a.ClientSecretEnc, a.RedirectURI, a.Scopes, a.AuthEndpoint, a.TokenEndpoint, a.RevokeEndpoint, Now())
	return err
}

// DeleteOAuthApp forgets the registration on host (the server rejected it).
func (s *Store) DeleteOAuthApp(ctx context.Context, host string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM oauth_apps WHERE host=?`, host)
	return err
}

// PutOAuthState records an authorization in progress.
func (s *Store) PutOAuthState(ctx context.Context, state, host, verifierEnc string) error {
	if err := s.roomForPending(ctx, "oauth_states", OAuthStateTTL); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO oauth_states(state,host,verifier_enc,created_ms) VALUES(?,?,?,?)`, state, host, verifierEnc, Now())
	return err
}

// TakeOAuthState returns and deletes an authorization younger than
// OAuthStateTTL (used once).
func (s *Store) TakeOAuthState(ctx context.Context, state string) (host, verifierEnc string, err error) {
	var created int64
	err = s.DB.QueryRowContext(ctx, `SELECT host, verifier_enc, created_ms FROM oauth_states WHERE state=?`, state).Scan(&host, &verifierEnc, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM oauth_states WHERE state=?`, state)
	if err != nil {
		return "", "", err
	}
	if n, _ := res.RowsAffected(); n == 0 || Now()-created > OAuthStateTTL.Milliseconds() {
		return "", "", ErrNotFound // taken by a concurrent callback, or too old
	}
	return host, verifierEnc, nil
}

// ---- schema step 2 ----

// tokensDDL are the tables of schema step 2 (2026-12-07): per-device
// tokens, the revocation queue, and the Mastodon API's OAuth client
// registrations and authorizations in progress. It is part of schemaTmpl.
const tokensDDL = `
CREATE TABLE IF NOT EXISTS account_tokens (
  id VARCHAR(32) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  device_id VARCHAR(64),
  token_enc {text} NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  label VARCHAR(64) NOT NULL,
  created_ms BIGINT NOT NULL,
  last_used_ms BIGINT NOT NULL,
  last_ok_ms BIGINT NOT NULL,
  ended SMALLINT NOT NULL DEFAULT 0,
  UNIQUE (account_id, device_id)
);
CREATE TABLE IF NOT EXISTS token_revocations (
  id VARCHAR(32) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  api VARCHAR(16) NOT NULL,
  token_enc {text} NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  due_ms BIGINT NOT NULL,
  attempts INT NOT NULL,
  created_ms BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_apps (
  host VARCHAR(255) PRIMARY KEY,
  client_id VARCHAR(255) NOT NULL,
  client_secret_enc {text} NOT NULL,
  redirect_uri VARCHAR(512) NOT NULL,
  scopes VARCHAR(255) NOT NULL,
  auth_endpoint VARCHAR(512) NOT NULL,
  token_endpoint VARCHAR(512) NOT NULL,
  revoke_endpoint VARCHAR(512) NOT NULL,
  created_ms BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_states (
  state VARCHAR(64) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  verifier_enc {text} NOT NULL,
  created_ms BIGINT NOT NULL,
  group_initiator VARCHAR(32),
  group_session VARCHAR(64)
);
`

// stepTokens is schema step 2. Idempotent: the tables are created if
// missing, web_sessions.token_id is added unless present, the index is
// created unless present, and each account gets its accounts.token_enc as
// a device-less token only while it has no token row.
func stepTokens(ctx context.Context, s *Store, q Querier) error {
	for _, st := range statements(strings.NewReplacer("{text}", s.Dialect.textType()).Replace(tokensDDL)) {
		if _, err := q.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	if err := addColumn(ctx, s, q, "web_sessions", "token_id", "VARCHAR(32)"); err != nil {
		return err
	}
	if err := ensureIndex(ctx, s, q, index{name: "web_sessions_token", table: "web_sessions", cols: "token_id"}); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO account_tokens(`+tokenCols+`) SELECT id,id,NULL,token_enc,'','',created_ms,created_ms,created_ms,0 FROM accounts WHERE NOT EXISTS (SELECT 1 FROM account_tokens t WHERE t.account_id=accounts.id)`)
	return err
}

// addColumn adds a column unless the table has it. The probe asks
// information_schema (MySQL, PostgreSQL) or pragma_table_info (SQLite)
// rather than selecting the column: on PostgreSQL a failed statement would
// abort the step's transaction.
func addColumn(ctx context.Context, s *Store, q Querier, table, col, typ string) error {
	var probe string
	switch s.Dialect {
	case SQLite:
		probe = `SELECT COUNT(*) FROM pragma_table_info('` + table + `') WHERE name='` + col + `'`
	case MySQL:
		probe = `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name='` + table + `' AND column_name='` + col + `'`
	default:
		probe = `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name='` + table + `' AND column_name='` + col + `'`
	}
	var n int
	if err := q.QueryRowContext(ctx, probe).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := q.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+col+` `+typ); err != nil && !isDuplicateColumn(err) {
		return err
	}
	return nil
}

// ensureIndex creates ix unless it exists (MySQL has no CREATE INDEX IF
// NOT EXISTS: information_schema is asked first, and losing a race with a
// concurrent Migrate is fine).
func ensureIndex(ctx context.Context, s *Store, q Querier, ix index) error {
	if s.Dialect == MySQL {
		var n int
		if err := q.QueryRowContext(ctx, indexExistsSQL, ix.table, ix.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	if _, err := q.ExecContext(ctx, s.Dialect.createIndex(ix)); err != nil && !(s.Dialect == MySQL && isDuplicateIndex(err)) {
		return err
	}
	return nil
}
