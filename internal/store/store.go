// Package store persists accounts, runs and intermediate results. The SQL is
// kept to the subset shared by SQLite, MySQL and PostgreSQL so the PHP port
// can reuse it; the few statements that differ go through Dialect
// (dialect.go), and the DB wrapper (db.go) rewrites ? placeholders and
// backtick quoting for PostgreSQL.
//
// "cursor" is a reserved word in MySQL, so that column is always written
// `cursor` (backticks, which SQLite accepts too; the wrapper turns them
// into double quotes for PostgreSQL).
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite, keeps CGO_ENABLED=0
)

// schemaMetaDDL is the table of the schema version (migrate.go): one row,
// id=1. It is created before anything else, so that Migrate can read the
// version first; it is also part of schemaTmpl, so that the schema lists
// it (export.go, the PHP port).
const schemaMetaDDL = `
CREATE TABLE IF NOT EXISTS schema_meta (
  id SMALLINT PRIMARY KEY,
  version INT NOT NULL,
  updated_ms BIGINT NOT NULL
);`

// schemaTmpl is the base DDL; {cursor} becomes the quoted column name and
// {text} the dialect's long-text type (see Dialect.textType).
//
// It is always the latest schema: a fresh database gets it from the
// baseline (version 1) and then runs every versioned step, so a step that
// adds a column also adds it here and must tolerate finding it already
// there (see migrate.go).
const schemaTmpl = schemaMetaDDL + `
CREATE TABLE IF NOT EXISTS miauth_sessions (
  session VARCHAR(64) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  created_ms BIGINT NOT NULL,
  group_initiator VARCHAR(32),
  group_session VARCHAR(64)
);
CREATE TABLE IF NOT EXISTS accounts (
  id VARCHAR(32) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  remote_user_id VARCHAR(32) NOT NULL,
  username VARCHAR(128) NOT NULL,
  token_enc {text} NOT NULL,
  settings_json {text} NOT NULL,
  last_until_ms BIGINT,
  daily_hour SMALLINT,
  daily_last_ms BIGINT,
  api VARCHAR(16) NOT NULL DEFAULT 'misskey',
  created_ms BIGINT NOT NULL,
  UNIQUE (host, remote_user_id)
);
CREATE TABLE IF NOT EXISTS runs (
  id VARCHAR(32) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  since_ms BIGINT NOT NULL,
  until_ms BIGINT NOT NULL,
  state VARCHAR(16) NOT NULL,
  {cursor} VARCHAR(64),
  next_ms BIGINT NOT NULL,
  attempts INT NOT NULL,
  error {text},
  public_id VARCHAR(32) UNIQUE,
  stats_json {text},
  result_json {text},
  trigger_kind VARCHAR(8) NOT NULL DEFAULT 'web',
  reply_note_id VARCHAR(32),
  reply_user_id VARCHAR(32),
  reply_acct VARCHAR(300),
  owner_key VARCHAR(300),
  active_key VARCHAR(300),
  lease_until BIGINT,
  lease_owner VARCHAR(32),
  dm_state VARCHAR(8),
  notice VARCHAR(16),
  lang VARCHAR(8),
  period_kind VARCHAR(12),
  finished_ms BIGINT,
  feed_short SMALLINT NOT NULL DEFAULT 0,
  target VARCHAR(8) NOT NULL DEFAULT 'htl',
  group_id VARCHAR(32),
  created_ms BIGINT NOT NULL,
  updated_ms BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS run_notes (
  run_id VARCHAR(32) NOT NULL,
  source_key VARCHAR(64) NOT NULL DEFAULT '',
  note_id VARCHAR(32) NOT NULL,
  kind VARCHAR(8) NOT NULL,
  created_ms BIGINT NOT NULL,
  author_id VARCHAR(32) NOT NULL,
  norm_json {text} NOT NULL,
  excluded VARCHAR(16),
  PRIMARY KEY (run_id, source_key, note_id, kind)
);
CREATE TABLE IF NOT EXISTS run_chunks (
  run_id VARCHAR(32) NOT NULL,
  idx INT NOT NULL,
  note_ids {text} NOT NULL,
  state VARCHAR(16) NOT NULL,
  result_json {text},
  PRIMARY KEY (run_id, idx)
);
CREATE TABLE IF NOT EXISTS bot_state (
  k VARCHAR(32) PRIMARY KEY,
  v {text} NOT NULL
);
CREATE TABLE IF NOT EXISTS bot_seen (
  note_id VARCHAR(32) PRIMARY KEY,
  created_ms BIGINT NOT NULL,
  done SMALLINT NOT NULL DEFAULT 1,
  lease_ms BIGINT
);
CREATE TABLE IF NOT EXISTS author_cache (
  host VARCHAR(255) NOT NULL,
  user_id VARCHAR(32) NOT NULL,
  nobot SMALLINT NOT NULL,
  fetched_ms BIGINT NOT NULL,
  PRIMARY KEY (host, user_id)
);
CREATE TABLE IF NOT EXISTS llm_state (
  provider VARCHAR(64) PRIMARY KEY,
  state {text} NOT NULL
);
CREATE TABLE IF NOT EXISTS run_quota (
  run_id VARCHAR(32) PRIMARY KEY,
  owner_key VARCHAR(300) NOT NULL,
  created_ms BIGINT NOT NULL,
  counted SMALLINT NOT NULL,
  weight INT NOT NULL DEFAULT 0,
  kind VARCHAR(8) NOT NULL DEFAULT 'run'
);
CREATE TABLE IF NOT EXISTS web_sessions (
  id VARCHAR(64) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  token_id VARCHAR(32),
  created_ms BIGINT NOT NULL,
  expires_ms BIGINT NOT NULL,
  borrowed SMALLINT NOT NULL DEFAULT 0
);
` + tokensDDL + apiTokensDDL + sourcesDDL

// migrations upgrade databases created by older versions. Each probe is a
// query that fails while the change is missing; the statements are plain
// ALTER TABLE ... ADD COLUMN, which SQLite, MySQL and PostgreSQL all accept.
// (On PostgreSQL a failed probe is outside any transaction, so it does not
// poison the statements after it.) They are part of the baseline (schema
// version 1, see baseline): add no entries; later changes are versioned
// steps in migrate.go.
// schema is the base DDL in the dialect's form: {cursor} becomes the
// backtick-quoted column name (the DB wrapper turns the backticks into
// double quotes for PostgreSQL) and {text} the dialect's long-text type.
func (d Dialect) schema() string {
	return strings.NewReplacer("{cursor}", "`cursor`", "{text}", d.textType()).Replace(schemaTmpl)
}

var migrations = []struct{ probe, alter string }{
	// 2026-11-28 (audit): run exclusivity, one unfinished run per user,
	// delivery once, notices once, output language, period kind.
	{`SELECT owner_key FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN owner_key VARCHAR(300)`},
	{`SELECT active_key FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN active_key VARCHAR(300)`},
	{`SELECT lease_until FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN lease_until BIGINT`},
	{`SELECT lease_owner FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN lease_owner VARCHAR(32)`},
	{`SELECT dm_state FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN dm_state VARCHAR(8)`},
	{`SELECT notice FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN notice VARCHAR(16)`},
	{`SELECT lang FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN lang VARCHAR(8)`},
	{`SELECT period_kind FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN period_kind VARCHAR(12)`},
	// bot_seen rows written before 2026-11-28 were handled (done).
	{`SELECT done FROM bot_seen WHERE 1=0`, `ALTER TABLE bot_seen ADD COLUMN done SMALLINT NOT NULL DEFAULT 1`},
	{`SELECT lease_ms FROM bot_seen WHERE 1=0`, `ALTER TABLE bot_seen ADD COLUMN lease_ms BIGINT`},
	// 2026-11-28 (retention): when the run reached done / failed; results
	// and run records expire counted from it.
	{`SELECT finished_ms FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN finished_ms BIGINT`},
	// 2026-12-05: daily summaries (the hour the user chose, server local
	// time, and when the last one was started).
	{`SELECT daily_hour FROM accounts WHERE 1=0`, `ALTER TABLE accounts ADD COLUMN daily_hour SMALLINT`},
	{`SELECT daily_last_ms FROM accounts WHERE 1=0`, `ALTER TABLE accounts ADD COLUMN daily_last_ms BIGINT`},
	// 2026-12-06: the API an account reads with ("misskey" / "mastodon"),
	// and runs whose home timeline ended before the period's start.
	{`SELECT api FROM accounts WHERE 1=0`, `ALTER TABLE accounts ADD COLUMN api VARCHAR(16) NOT NULL DEFAULT 'misskey'`},
	{`SELECT feed_short FROM runs WHERE 1=0`, `ALTER TABLE runs ADD COLUMN feed_short SMALLINT NOT NULL DEFAULT 0`},
}

// dropped lists tables of older versions that Migrate removes (DROP TABLE
// IF EXISTS is the same in SQLite, MySQL and PostgreSQL; their indexes go
// with them).
// llm_usage / llm_blocks (2026-11-27) were replaced by llm_state on
// 2026-11-28; their counts are not carried over.
var dropped = []string{"llm_usage", "llm_blocks"}

// Run states.
const (
	StateQueued     = "queued"
	StateFetching   = "fetching"
	StateMentions   = "mentions"
	StateScreening  = "screening"
	StateChunking   = "chunking"
	StateMapping    = "mapping"
	StateReducing   = "reducing"
	StateDelivering = "delivering"
	StateDone       = "done"
	StateFailed     = "failed"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	// DB is the database handle, wrapped so statements are rewritten for
	// Dialect (db.go). Build a Store with Open or OpenDB, not by hand:
	// the wrapper and the dialect must agree.
	DB      *DB
	Dialect Dialect
}

// Open opens (creating if needed) the SQLite database at path.
// WALSizeLimit is SQLite's journal_size_limit (bytes): 64 MiB.
const WALSizeLimit = 64 << 20

func Open(path string) (*Store, error) {
	// journal_size_limit: after a checkpoint the -wal file is cut back to
	// at most this size instead of staying at its high-water mark (leak
	// audit 2026-12-08: 79 MiB left after one large run and its delete)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"+
		"&_pragma=journal_size_limit("+strconv.FormatInt(WALSizeLimit, 10)+")")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: serialize writers
	return &Store{DB: wrapDB(db, SQLite), Dialect: SQLite}, nil
}

// OpenDB wraps an already opened database of the given dialect. fedisum
// itself ships only the SQLite driver; this is the seam for a MySQL or
// PostgreSQL *sql.DB opened with a driver the embedder links in (for
// PostgreSQL, any driver taking $n placeholders, e.g. pgx's stdlib or
// lib/pq: the wrapper rewrites this package's ? placeholders to $n).
// With pgx, consider statement_cache_capacity=0 in the DSN: Migrate's DDL
// can invalidate a cached plan for the SELECT * of export/import in the
// same process ("cached plan must not change result type", SQLSTATE
// 0A000); the statement then succeeds on retry, but not caching avoids it.
// For MySQL, create the database with utf8mb4 (the DDL carries no
// CHARACTER SET, so a latin1 database rejects Japanese text), preferably
// collation utf8mb4_bin: a _ci collation compares ids case-insensitively,
// which narrows the guessing space of public_id and friends (username
// case-insensitivity is handled in code, so _bin breaks nothing). Do not
// set clientFoundRows=true in the DSN: claim statements read RowsAffected
// as "this call changed the row", and found-rows counting breaks them.
func OpenDB(db *sql.DB, d Dialect) *Store { return &Store{DB: wrapDB(db, d), Dialect: d} }

// baseline is schema version 1: everything Migrate did before the
// schema had a version. It brings a database written by any earlier
// fedisum (or an empty one) to version 1, and is idempotent, so it is run
// as a whole on every database that has no version recorded yet
// (migrate.go). The probe migrations above belong to it; changes after
// version 1 are versioned steps (migrate.go), not new entries here.
func (s *Store) baseline(ctx context.Context) error {
	// Older databases lack the new columns, and CREATE INDEX/TABLE below do
	// not need them, so upgrade the columns first, then (re)apply the schema.
	for _, m := range migrations {
		rows, err := s.DB.QueryContext(ctx, m.probe)
		if err == nil {
			rows.Close()
			continue
		}
		if !s.tableExists(ctx, m.probe) {
			continue // fresh database: the CREATE TABLE below has the column
		}
		alter := strings.ReplaceAll(m.alter, "{text}", s.Dialect.textType())
		if _, err := s.DB.ExecContext(ctx, alter); err != nil {
			// Another process migrating at the same time may have
			// added the column between the probe and here.
			if isDuplicateColumn(err) {
				continue
			}
			return err
		}
	}
	for _, q := range statements(s.Dialect.schema()) {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	for _, t := range dropped {
		if _, err := s.DB.ExecContext(ctx, `DROP TABLE IF EXISTS `+t); err != nil {
			return err
		}
	}
	if err := s.widenTextColumns(ctx); err != nil {
		return err
	}
	if err := s.backfillOwnerKeys(ctx); err != nil {
		return err
	}
	// runs that ended before finished_ms existed: their last update is when
	// they ended (nothing updates a finished run)
	if _, err := s.DB.ExecContext(ctx, `UPDATE runs SET finished_ms=updated_ms WHERE finished_ms IS NULL AND state IN ('done','failed')`); err != nil {
		return err
	}
	for _, ix := range indexes {
		if s.Dialect == MySQL {
			var n int
			if err := s.DB.QueryRowContext(ctx, indexExistsSQL, ix.table, ix.name).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				continue
			}
		}
		if _, err := s.DB.ExecContext(ctx, s.Dialect.createIndex(ix)); err != nil {
			// MySQL has no CREATE INDEX IF NOT EXISTS, so the check
			// above races with another process migrating at the same
			// time; losing that race (error 1061) is fine.
			if s.Dialect == MySQL && isDuplicateIndex(err) {
				continue
			}
			return err
		}
	}
	return nil
}

// tableExists reports whether the table a probe ("SELECT x FROM t ...") reads exists.
// The check selects a constant, not *: on PostgreSQL a driver that caches
// prepared statements (pgx by default) would keep a plan for SELECT * whose
// result type the ALTER TABLE right after it changes, and the next check
// would fail with "cached plan must not change result type" (SQLSTATE
// 0A000) and wrongly report the table missing, skipping a migration.
func (s *Store) tableExists(ctx context.Context, probe string) bool {
	f := strings.Fields(probe)
	for i, w := range f {
		if strings.EqualFold(w, "FROM") && i+1 < len(f) {
			rows, err := s.DB.QueryContext(ctx, `SELECT 1 FROM `+f[i+1]+` WHERE 1=0`)
			if err != nil {
				return false
			}
			rows.Close()
			return true
		}
	}
	return false
}

func Now() int64 { return time.Now().UnixMilli() }

// ---- MiAuth sessions ----

func (s *Store) PutSession(ctx context.Context, session, host string) error {
	if err := s.roomForPending(ctx, "miauth_sessions", miauthKeep); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO miauth_sessions(session,host,created_ms) VALUES(?,?,?)`, session, host, Now())
	return err
}

// MaxPendingSignins caps the sign-ins in progress, per kind (MiAuth
// sessions, OAuth authorizations): anyone can start one, and Cleanup only
// removes them after their TTL, every 10 minutes.
const MaxPendingSignins = 5000

// ErrTooManyPending is returned by PutSession and PutOAuthState when
// MaxPendingSignins sign-ins of that kind are in progress.
var ErrTooManyPending = errors.New("too many sign-ins in progress")

// roomForPending deletes table's rows older than ttl and reports
// ErrTooManyPending if MaxPendingSignins remain. Concurrent callers may
// overshoot the cap by a few; it is a bound, not a quota.
func (s *Store) roomForPending(ctx context.Context, table string, ttl time.Duration) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM `+table+` WHERE created_ms < ?`, Now()-ttl.Milliseconds()); err != nil {
		return err
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		return err
	}
	if n >= MaxPendingSignins {
		return ErrTooManyPending
	}
	return nil
}

// TakeSession returns and deletes a session younger than 15 minutes.
func (s *Store) TakeSession(ctx context.Context, session string) (string, error) {
	var host string
	var created int64
	err := s.DB.QueryRowContext(ctx, `SELECT host, created_ms FROM miauth_sessions WHERE session=?`, session).Scan(&host, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM miauth_sessions WHERE session=? OR created_ms < ?`, session, Now()-15*60*1000)
	if Now()-created > 15*60*1000 {
		return "", ErrNotFound
	}
	return host, nil
}

// ---- Accounts ----

type Account struct {
	ID           string
	Host         string
	RemoteUserID string
	Username     string
	TokenEnc     string
	SettingsJSON string
	LastUntilMs  sql.NullInt64
	// DailyHour is the hour (0-23, server local time) of the daily
	// summary, NULL when off; DailyLastMs when the last one was started.
	DailyHour   sql.NullInt64
	DailyLastMs sql.NullInt64
	// API is the API the token reads ("misskey", "mastodon"; "" = misskey).
	API string
}

// API names stored in accounts.api.
const (
	APIMisskey  = "misskey"
	APIMastodon = "mastodon"
)

const accountCols = `id,host,remote_user_id,username,token_enc,settings_json,last_until_ms,daily_hour,daily_last_ms,api`

func scanAccount(sc interface{ Scan(...any) error }) (*Account, error) {
	var a Account
	err := sc.Scan(&a.ID, &a.Host, &a.RemoteUserID, &a.Username, &a.TokenEnc, &a.SettingsJSON, &a.LastUntilMs, &a.DailyHour, &a.DailyLastMs, &a.API)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// UpsertAccount inserts or refreshes the token; returns the account id.
func (s *Store) UpsertAccount(ctx context.Context, a Account) (string, error) {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM accounts WHERE host=? AND remote_user_id=?`, a.Host, a.RemoteUserID).Scan(&id)
	api := a.API
	if api == "" {
		api = APIMisskey
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = s.DB.ExecContext(ctx, `INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,api,created_ms) VALUES(?,?,?,?,?,?,?,?)`,
			a.ID, a.Host, a.RemoteUserID, a.Username, a.TokenEnc, "{}", api, Now())
		return a.ID, err
	case err != nil:
		return "", err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE accounts SET token_enc=?, username=?, api=? WHERE id=?`, a.TokenEnc, a.Username, api, id)
	return id, err
}

func (s *Store) GetAccount(ctx context.Context, id string) (*Account, error) {
	return scanAccount(s.DB.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE id=?`, id))
}

// SetDailyHour turns the daily summary on at hour (0-23, server local
// time) or off (hour < 0).
func (s *Store) SetDailyHour(ctx context.Context, accountID string, hour int) error {
	var v any
	if hour >= 0 {
		v = hour
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET daily_hour=? WHERE id=?`, v, accountID)
	return err
}

// SetSettingsJSON replaces the account's settings blob (opaque here; the
// web layer owns its shape, e.g. {"zatsu":true,"zatsu_mode":"short"}).
func (s *Store) SetSettingsJSON(ctx context.Context, accountID, settings string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET settings_json=? WHERE id=?`, settings, accountID)
	return err
}

// DueDaily lists the accounts whose daily summary is at hour and has not
// been started since slotStartMs (the start of that hour today).
func (s *Store) DueDaily(ctx context.Context, hour int, slotStartMs int64) ([]*Account, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE daily_hour=? AND (daily_last_ms IS NULL OR daily_last_ms < ?) ORDER BY id`, hour, slotStartMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkDaily records that today's daily summary was started (or skipped) at ms.
func (s *Store) MarkDaily(ctx context.Context, accountID string, ms int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET daily_last_ms=? WHERE id=?`, ms, accountID)
	return err
}

// FailedDailyRuns lists the daily runs that ended failed with their
// period ending at or after dayStartMs (the start of today, server
// local), for the fedisum redaily remedy. A failed run is left out
// when a daily run over the same period (same account, or same
// group) is unfinished or done: the remedy already happened, or is
// still going. When several failed runs share one period (a remedy
// that failed again), only the newest is returned. The result is
// ordered by creation time.
func (s *Store) FailedDailyRuns(ctx context.Context, dayStartMs int64) ([]*Run, error) {
	failed, err := s.dailyRunsByState(ctx, dayStartMs, true)
	if err != nil {
		return nil, err
	}
	others, err := s.dailyRunsByState(ctx, dayStartMs, false)
	if err != nil {
		return nil, err
	}
	type period struct {
		key          string
		since, until int64
	}
	covered := make(map[period]bool, len(others))
	for _, r := range others {
		covered[period{dailyRunKey(r), r.SinceMs, r.UntilMs}] = true
	}
	// failed is in creation order: keeping the last per period keeps
	// the newest failure
	byPeriod := make(map[period]*Run, len(failed))
	var order []period
	for _, r := range failed {
		p := period{dailyRunKey(r), r.SinceMs, r.UntilMs}
		if covered[p] {
			continue
		}
		if _, ok := byPeriod[p]; !ok {
			order = append(order, p)
		}
		byPeriod[p] = r
	}
	out := make([]*Run, 0, len(order))
	for _, p := range order {
		out = append(out, byPeriod[p])
	}
	return out, nil
}

// dailyRunKey identifies whose daily summary a run is: the group
// for a group run, the account otherwise.
func dailyRunKey(r *Run) string {
	if r.GroupID != "" {
		return "g:" + r.GroupID
	}
	return "a:" + r.AccountID
}

// dailyRunsByState lists the daily runs whose period ends at or
// after dayStartMs: only the failed ones, or only the rest.
func (s *Store) dailyRunsByState(ctx context.Context, dayStartMs int64, failed bool) ([]*Run, error) {
	state := `state<>?`
	if failed {
		state = `state=?`
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE period_kind=? AND until_ms>=? AND `+state+` ORDER BY created_ms`, PeriodDaily, dayStartMs, StateFailed)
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

// SetLastUntil moves the account's "previous summary" end to ms; it never
// moves it back (an older run delivered late must not undo a newer one).
func (s *Store) SetLastUntil(ctx context.Context, accountID string, ms int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET last_until_ms=? WHERE id=? AND (last_until_ms IS NULL OR last_until_ms < ?)`, ms, accountID, ms)
	return err
}

// ---- Run notes ----

type RunNote struct {
	NoteID string
	// SourceKey is the fetch source the note came from ("htl" / "ltl" /
	// "acc:<account_id>"); "" for mentions.
	SourceKey string
	Kind      string // "tl" or "mention"
	CreatedMs int64
	AuthorID  string
	NormJSON  string
	Excluded  sql.NullString
}

func (s *Store) PutNotes(ctx context.Context, runID string, notes []RunNote) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, runID); err != nil {
		return err
	}
	st, err := tx.PrepareContext(ctx, s.putNotesSQL())
	if err != nil {
		return err
	}
	for _, n := range notes {
		if _, err := st.ExecContext(ctx, runID, n.SourceKey, n.NoteID, n.Kind, n.CreatedMs, n.AuthorID, n.NormJSON); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// NotesByID returns the stored notes of the run and source with the
// given ids (ids are only unique within one source: another server's
// note may carry the same id).
func (s *Store) NotesByID(ctx context.Context, runID, sourceKey, kind string, ids []string) (map[string]RunNote, error) {
	out := map[string]RunNote{}
	for len(ids) > 0 {
		n := len(ids)
		if n > 200 {
			n = 200
		}
		args := []any{runID, sourceKey, kind}
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		q := `SELECT source_key,note_id,kind,created_ms,author_id,norm_json,excluded FROM run_notes WHERE run_id=? AND source_key=? AND kind=? AND note_id IN (` +
			strings.TrimSuffix(strings.Repeat("?,", n), ",") + `)`
		rows, err := s.DB.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r RunNote
			if err := rows.Scan(&r.SourceKey, &r.NoteID, &r.Kind, &r.CreatedMs, &r.AuthorID, &r.NormJSON, &r.Excluded); err != nil {
				rows.Close()
				return nil, err
			}
			out[r.NoteID] = r
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// NthNewest returns the created_ms of the run's n-th newest note of kind
// (ties broken by note id, newest = larger), and false when it has fewer.
func (s *Store) NthNewest(ctx context.Context, runID, kind string, n int) (int64, bool, error) {
	if n <= 0 {
		return 0, false, nil
	}
	var ms int64
	err := s.DB.QueryRowContext(ctx, `SELECT created_ms FROM run_notes WHERE run_id=? AND kind=? ORDER BY created_ms DESC, note_id DESC LIMIT 1 OFFSET ?`, runID, kind, n-1).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return ms, true, nil
}

// KeepNewest deletes the run's notes of kind beyond the keep newest (by
// created_ms, ties by note id). It returns how many it deleted.
func (s *Store) KeepNewest(ctx context.Context, runID, kind string, keep int) (int, error) {
	var ms int64
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT created_ms, note_id FROM run_notes WHERE run_id=? AND kind=? ORDER BY created_ms DESC, note_id DESC LIMIT 1 OFFSET ?`, runID, kind, keep-1).Scan(&ms, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil // keep or fewer notes
	}
	if err != nil {
		return 0, err
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM run_notes WHERE run_id=? AND kind=? AND (created_ms < ? OR (created_ms = ? AND note_id < ?))`, runID, kind, ms, ms, id)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CountSourceKindNotes counts the run's notes of one kind from
// one source (a group run's mentions, per member account).
func (s *Store) CountSourceKindNotes(ctx context.Context, runID, sourceKey, kind string) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_notes WHERE run_id=? AND source_key=? AND kind=?`, runID, sourceKey, kind).Scan(&n)
	return n, err
}

func (s *Store) CountNotes(ctx context.Context, runID, kind string) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_notes WHERE run_id=? AND kind=?`, runID, kind).Scan(&n)
	return n, err
}

// CountSourceNotes counts the run's timeline notes from one source.
func (s *Store) CountSourceNotes(ctx context.Context, runID, sourceKey string) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_notes WHERE run_id=? AND source_key=? AND kind='tl'`, runID, sourceKey).Scan(&n)
	return n, err
}

// MinSourceNoteMs is the oldest timeline-entry time of the run's notes
// from one source (false when it has none): where a feed that ended
// inside the period reached back to.
func (s *Store) MinSourceNoteMs(ctx context.Context, runID, sourceKey string) (int64, bool, error) {
	var ms sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT MIN(created_ms) FROM run_notes WHERE run_id=? AND source_key=? AND kind='tl'`, runID, sourceKey).Scan(&ms)
	return ms.Int64, ms.Valid, err
}

func (s *Store) Notes(ctx context.Context, runID, kind string) ([]RunNote, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT source_key,note_id,kind,created_ms,author_id,norm_json,excluded FROM run_notes WHERE run_id=? AND kind=? ORDER BY created_ms`, runID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunNote
	for rows.Next() {
		var n RunNote
		if err := rows.Scan(&n.SourceKey, &n.NoteID, &n.Kind, &n.CreatedMs, &n.AuthorID, &n.NormJSON, &n.Excluded); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NoteKey identifies one stored note: its source and its server-local
// id (ids collide across servers, so the pair is the identity).
type NoteKey struct {
	SourceKey string
	NoteID    string
}

func (s *Store) SetExcluded(ctx context.Context, runID string, ex map[NoteKey]string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, reason := range ex {
		var v any
		if reason != "" {
			v = reason
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_notes SET excluded=? WHERE run_id=? AND source_key=? AND note_id=?`, v, runID, k.SourceKey, k.NoteID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- Author cache ----

func (s *Store) AuthorNoBot(ctx context.Context, host string, ids []string, maxAgeMs int64) (known map[string]bool, err error) {
	known = map[string]bool{}
	for _, id := range ids {
		var nb int
		var at int64
		e := s.DB.QueryRowContext(ctx, `SELECT nobot, fetched_ms FROM author_cache WHERE host=? AND user_id=?`, host, id).Scan(&nb, &at)
		if errors.Is(e, sql.ErrNoRows) {
			continue
		}
		if e != nil {
			return nil, e
		}
		if Now()-at <= maxAgeMs {
			known[id] = nb == 1
		}
	}
	return known, nil
}

func (s *Store) PutAuthor(ctx context.Context, host, id string, nobot bool) error {
	v := 0
	if nobot {
		v = 1
	}
	_, err := s.DB.ExecContext(ctx, s.putAuthorSQL(), host, id, v, Now())
	return err
}

// ---- Chunks ----

type Chunk struct {
	Idx        int
	NoteIDs    string // JSON array
	State      string
	ResultJSON sql.NullString
}

func (s *Store) PutChunks(ctx context.Context, runID string, chunks []Chunk) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_chunks WHERE run_id=?`, runID); err != nil {
		return err
	}
	for _, c := range chunks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_chunks(run_id,idx,note_ids,state) VALUES(?,?,?,'pending')`, runID, c.Idx, c.NoteIDs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) NextChunk(ctx context.Context, runID string) (*Chunk, error) {
	var c Chunk
	err := s.DB.QueryRowContext(ctx, `SELECT idx,note_ids,state,result_json FROM run_chunks WHERE run_id=? AND state='pending' ORDER BY idx LIMIT 1`, runID).
		Scan(&c.Idx, &c.NoteIDs, &c.State, &c.ResultJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// PendingChunks lists the run's chunks still to be mapped, by index.
func (s *Store) PendingChunks(ctx context.Context, runID string) ([]Chunk, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT idx,note_ids,state,result_json FROM run_chunks WHERE run_id=? AND state='pending' ORDER BY idx`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		var c Chunk
		if err := rows.Scan(&c.Idx, &c.NoteIDs, &c.State, &c.ResultJSON); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LLMBacklog estimates how many LLM requests are waiting system-wide: the
// pending map chunks of every run plus one reduce per run in mapping or
// reducing. Runs not yet chunked are not counted (their size is unknown).
func (s *Store) LLMBacklog(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT
  (SELECT COUNT(*) FROM run_chunks c JOIN runs r ON r.id=c.run_id WHERE c.state='pending' AND r.state='mapping')
+ (SELECT COUNT(*) FROM runs WHERE state IN ('mapping','reducing'))`).Scan(&n)
	return n, err
}

// SplitChunk replaces a pending chunk's notes with first and appends a new
// pending chunk with second (after the last index), for a map reply that
// did not fit or a piece cut to fit a smaller provider. It returns the new
// chunk's index. The run must still exist, and the chunk must still be
// pending (ErrNotFound otherwise: nothing changes). Callers that split
// from several goroutines serialize the calls (the map step does all its
// writes from one goroutine), so indexes never collide.
func (s *Store) SplitChunk(ctx context.Context, runID string, idx int, first, second []string) (int, error) {
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, runID); err != nil {
		return 0, err
	}
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(idx),0) FROM run_chunks WHERE run_id=?`, runID).Scan(&last); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE run_chunks SET note_ids=? WHERE run_id=? AND idx=? AND state='pending'`, string(a), runID, idx)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_chunks(run_id,idx,note_ids,state) VALUES(?,?,?,'pending')`, runID, last+1, string(b)); err != nil {
		return 0, err
	}
	return last + 1, tx.Commit()
}

// DoneChunk stores a pending chunk's map result. A chunk that is no longer
// pending (a second worker finished it first after a lease ran out) keeps
// its first result.
func (s *Store) DoneChunk(ctx context.Context, runID string, idx int, result string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE run_chunks SET state='done', result_json=? WHERE run_id=? AND idx=? AND state='pending'`, result, runID, idx)
	return err
}

func (s *Store) ChunkResults(ctx context.Context, runID string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT result_json FROM run_chunks WHERE run_id=? AND state='done' ORDER BY idx`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FindAccountByAcct looks an account up by its home server and username
// (case-insensitive), which is how the bot identifies a mention's author.
func (s *Store) FindAccountByAcct(ctx context.Context, host, username string) (*Account, error) {
	return scanAccount(s.DB.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE host=? AND LOWER(username)=LOWER(?)`, host, username))
}

// DeleteAccount removes a registered account at once (unregistering, or
// its token revoked): the account with its token, its login
// sessions, and all its runs with their results and intermediate data. An
// unfinished run is deleted too; a worker holding its lease stops at its
// next write (ErrRunGone). The daily-cap records (run_quota) stay.
func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// the group first: ownership (and the group's runs) pass to
	// the longest-standing remaining member, or the group
	// dissolves with its last member (groups.go)
	if err := leaveGroupTx(ctx, tx, id, true); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := deleteRunsOf(ctx, tx, id); err != nil {
		return err
	}
	// every token of the account is revoked on its server right away
	// (the revoker runs from the work loop); the account goes first in
	// this transaction, so a step still running stops at errOwnerGone
	if _, err := tx.ExecContext(ctx, `INSERT INTO token_revocations(id,host,api,token_enc,token_hash,due_ms,attempts,created_ms) SELECT t.id,a.host,a.api,t.token_enc,t.token_hash,?,0,? FROM account_tokens t JOIN accounts a ON a.id=t.account_id WHERE t.account_id=? AND NOT EXISTS (SELECT 1 FROM token_revocations r WHERE r.id=t.id)`, Now(), Now(), id); err != nil {
		return err
	}
	// the daily both reservation goes with the account (the run
	// quota rows stay, so re-registering does not reset the cap;
	// a standing hold would otherwise deduct forever)
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id=? AND kind=?`, ReserveRunID(id), QuotaReserve); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM web_sessions WHERE account_id=?`,
		`DELETE FROM account_tokens WHERE account_id=?`,
		`DELETE FROM api_tokens WHERE account_id=?`,
		`DELETE FROM accounts WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteRunsOf deletes every run of the account with its intermediate
// rows. The runs row goes last, in
// the same transaction, so a worker never sees intermediate rows without
// their run once this commits.
func deleteRunsOf(ctx context.Context, x execer, ownerID string) error {
	for _, q := range []string{
		`DELETE FROM run_notes WHERE run_id IN (SELECT id FROM runs WHERE account_id=?)`,
		`DELETE FROM run_chunks WHERE run_id IN (SELECT id FROM runs WHERE account_id=?)`,
		`DELETE FROM run_sources WHERE run_id IN (SELECT id FROM runs WHERE account_id=?)`,
		`DELETE FROM runs WHERE account_id=?`,
	} {
		if _, err := x.ExecContext(ctx, q, ownerID); err != nil {
			return err
		}
	}
	return nil
}

// ---- bot state ----

func (s *Store) GetKV(ctx context.Context, k string) (string, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM bot_state WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetKV(ctx context.Context, k, v string) error {
	_, err := s.DB.ExecContext(ctx, s.setKVSQL(), k, v)
	return err
}

// ---- dialect-specific statements ----

// putNotesSQL: a note seen again (e.g. as a post and as a renote) replaces
// the stored normalized note (callers merge first, see pipeline) and keeps
// the latest timeline time. The existing row's created_ms is table-qualified:
// unqualified it is ambiguous with excluded.created_ms on PostgreSQL.
func (s *Store) putNotesSQL() string {
	d := s.Dialect
	return d.Upsert("run_notes", []string{"run_id", "source_key", "note_id", "kind", "created_ms", "author_id", "norm_json"}, []string{"run_id", "source_key", "note_id", "kind"},
		"norm_json="+d.New("norm_json"), "created_ms="+d.Max("run_notes.created_ms", d.New("created_ms")))
}

func (s *Store) putAuthorSQL() string {
	d := s.Dialect
	return d.Upsert("author_cache", []string{"host", "user_id", "nobot", "fetched_ms"}, []string{"host", "user_id"},
		"nobot="+d.New("nobot"), "fetched_ms="+d.New("fetched_ms"))
}

func (s *Store) setKVSQL() string {
	d := s.Dialect
	return d.Upsert("bot_state", []string{"k", "v"}, []string{"k"}, "v="+d.New("v"))
}

// claimMentionSQL inserts the claim only while the server is not frozen,
// in the same statement (see notFrozenCond).
func (s *Store) claimMentionSQL() string {
	return s.Dialect.UpsertWhere("bot_seen", []string{"note_id", "created_ms", "done", "lease_ms"}, []string{"note_id"}, notFrozenCond)
}

// insertRunSQL inserts a queued run only while the server is not frozen.
func (s *Store) insertRunSQL() string {
	return s.Dialect.InsertWhere("runs", []string{"id", "account_id", "since_ms", "until_ms", "state", "next_ms", "attempts=0", "created_ms", "updated_ms",
		"trigger_kind", "reply_note_id", "reply_user_id", "reply_acct", "owner_key", "active_key", "lang", "period_kind", "target", "group_id"}, notFrozenCond)
}

// CheckpointWAL runs PRAGMA wal_checkpoint(TRUNCATE) on SQLite (nothing on
// MySQL or PostgreSQL): the work loop calls it after Cleanup, so the -wal
// file goes back to zero once what Cleanup deleted is checkpointed. A
// checkpoint that a reader keeps from finishing (a long export) is not an
// error; it is tried again at the next cleanup.
func (s *Store) CheckpointWAL(ctx context.Context) error {
	if s.Dialect != SQLite {
		return nil
	}
	var busy, logFrames, done int
	return s.DB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done)
}
