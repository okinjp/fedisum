package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Reads for the administrator's status commands (fedisum status, runs,
// llm, tokens, bot, accounts, hosts, gc -dry-run).
//
// They are safe against a running server: each is one short statement
// outside any transaction (no snapshot is held), they read through the
// indexes the schema has (runs by state, finished_ms and account_id;
// run_quota by created_ms and owner_key) rather than scanning the runs
// table, and none reads a note's text, a summary or a token value. The
// tables they read whole (accounts, account_tokens, passive_users,
// oauth_apps, token_revocations, bot_seen, web_sessions) are bounded by
// the number of users and by retention.

// OpenReadOnly opens the SQLite database at path for reading only: the
// connection is opened read-only (mode=ro, query_only) and the journal mode
// is not touched, so it can run beside serve. A missing file is an error
// (nothing is created).
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{DB: wrapDB(db, SQLite), Dialect: SQLite}, nil
}

// ---- heartbeats (bot_state, per server, not exported) ----

// Heartbeat keys in bot_state. They belong to one server (notExportedKeys).
const (
	// HeartbeatWorkKey: the work loop (serve, or a cron "work") is alive.
	HeartbeatWorkKey = "hb_work"
	// HeartbeatBotOKKey: the last bot poll that reached the bot's server.
	HeartbeatBotOKKey = "hb_bot_ok"
	// HeartbeatBotErrKey: the last bot poll that failed, with its kind.
	HeartbeatBotErrKey = "hb_bot_err"
)

// Heartbeat is the value of a heartbeat key (JSON).
type Heartbeat struct {
	Ms      int64  `json:"ms"`
	Cmd     string `json:"cmd,omitempty"`      // hb_work: "serve" or "work"
	Version string `json:"version,omitempty"`  // hb_work: the fedisum version
	PID     int    `json:"pid,omitempty"`      // hb_work: the process id
	CleanMs int64  `json:"clean_ms,omitempty"` // hb_work: the last retention cleanup
	Kind    string `json:"kind,omitempty"`     // hb_bot_err: the error kind (apierr.Kind)
}

// SetHeartbeat records a heartbeat (one small upsert).
func (s *Store) SetHeartbeat(ctx context.Context, key string, hb Heartbeat) error {
	b, err := json.Marshal(hb)
	if err != nil {
		return err
	}
	return s.SetKV(ctx, key, string(b))
}

// Heartbeats reads every heartbeat key; a key never written is absent.
func (s *Store) Heartbeats(ctx context.Context) (map[string]Heartbeat, error) {
	out := map[string]Heartbeat{}
	rows, err := s.DB.QueryContext(ctx, `SELECT k, v FROM bot_state WHERE k IN (?,?,?)`, HeartbeatWorkKey, HeartbeatBotOKKey, HeartbeatBotErrKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		var hb Heartbeat
		if json.Unmarshal([]byte(v), &hb) == nil {
			out[k] = hb
		}
	}
	return out, rows.Err()
}

// ---- table sizes ----

// ApproxRows estimates the number of rows of table without counting them:
// SQLite the rowid span (max - min + 1: rows are inserted in rowid order and
// retention deletes the oldest, so it is close, and never below the real
// count), MySQL information_schema.tables.table_rows, PostgreSQL
// pg_class.reltuples (both the server's statistics). table must be one of
// the schema's tables (it is put into the statement).
func (s *Store) ApproxRows(ctx context.Context, table string) (int64, error) {
	if !isSchemaTable(table) {
		return 0, fmt.Errorf("store: unknown table %q", table)
	}
	var n sql.NullInt64
	err := s.DB.QueryRowContext(ctx, s.Dialect.approxRowsSQL(table), s.Dialect.approxRowsArgs(table)...).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n.Int64, err
}

func (d Dialect) approxRowsSQL(table string) string {
	switch d {
	case MySQL:
		return `SELECT CAST(COALESCE(MAX(table_rows),0) AS SIGNED) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	case PostgreSQL:
		return `SELECT CAST(GREATEST(COALESCE(MAX(c.reltuples),0),0) AS BIGINT) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname = current_schema() AND c.relname = ?`
	}
	return `SELECT COALESCE(MAX(rowid) - MIN(rowid) + 1, 0) FROM ` + table
}

func (d Dialect) approxRowsArgs(table string) []any {
	if d == SQLite {
		return nil
	}
	return []any{table}
}

// StatusTables are the tables fedisum status sizes.
var StatusTables = []string{"accounts", "account_tokens", "passive_users", "runs", "run_notes", "run_chunks", "run_quota", "bot_seen", "web_sessions", "token_revocations"}

func isSchemaTable(t string) bool {
	for _, x := range exportTables {
		if x == t {
			return true
		}
	}
	_, ok := notExported[t]
	return ok
}

// ---- runs ----

// unfinishedStates are the states of a run that has not ended.
var unfinishedStates = []string{StateQueued, StateFetching, StateFollowing, StateFolloweeNotes, StateMentions,
	StateScreening, StateChunking, StateMapping, StateReducing, StateDelivering}

// RunInfo is a run as the admin commands show it: its bookkeeping only (no
// summary, no notes; Stats is the counts of stats_json).
type RunInfo struct {
	ID, AccountID, Mode, Trigger, State string
	Attempts                            int
	Error                               string
	CreatedMs, UpdatedMs, NextMs        int64
	FinishedMs, LeaseUntil              int64
	SinceMs, UntilMs                    int64
	DMState, Notice, Lang, PeriodKind   string
	OwnerKey                            string
	StatsJSON                           string
	FeedShort, HasResult                bool
}

const runInfoCols = `id,account_id,mode,trigger_kind,state,attempts,error,created_ms,updated_ms,next_ms,finished_ms,lease_until,since_ms,until_ms,dm_state,notice,lang,period_kind,owner_key,stats_json,feed_short,CASE WHEN result_json IS NULL THEN 0 ELSE 1 END`

func scanRunInfo(sc interface{ Scan(...any) error }) (*RunInfo, error) {
	var r RunInfo
	var errS, dm, notice, lang, pk, owner, stats sql.NullString
	var fin, lease sql.NullInt64
	var short, has int
	if err := sc.Scan(&r.ID, &r.AccountID, &r.Mode, &r.Trigger, &r.State, &r.Attempts, &errS, &r.CreatedMs, &r.UpdatedMs, &r.NextMs, &fin, &lease,
		&r.SinceMs, &r.UntilMs, &dm, &notice, &lang, &pk, &owner, &stats, &short, &has); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.Error, r.DMState, r.Notice, r.Lang, r.PeriodKind, r.OwnerKey, r.StatsJSON = errS.String, dm.String, notice.String, lang.String, pk.String, owner.String, stats.String
	r.FinishedMs, r.LeaseUntil = fin.Int64, lease.Int64
	r.FeedShort, r.HasResult = short != 0, has != 0
	return &r, nil
}

func (s *Store) runInfos(ctx context.Context, q string, args ...any) ([]*RunInfo, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RunInfo
	for rows.Next() {
		r, err := scanRunInfo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// UnfinishedRuns lists every run that has not ended (through the runs_due
// index on state), oldest first.
func (s *Store) UnfinishedRuns(ctx context.Context) ([]*RunInfo, error) {
	args := make([]any, len(unfinishedStates))
	for i, st := range unfinishedStates {
		args[i] = st
	}
	return s.runInfos(ctx, `SELECT `+runInfoCols+` FROM runs WHERE state IN (`+placeholders(len(args))+`) ORDER BY created_ms`, args...)
}

// FinishedRuns lists up to limit runs that ended at or after sinceMs
// (through the runs_finished index), newest first. state "" = done and
// failed.
func (s *Store) FinishedRuns(ctx context.Context, sinceMs int64, state string, limit int) ([]*RunInfo, error) {
	q := `SELECT ` + runInfoCols + ` FROM runs WHERE finished_ms >= ?`
	args := []any{sinceMs}
	if state != "" {
		q += ` AND state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY finished_ms DESC LIMIT ?`
	args = append(args, limit)
	return s.runInfos(ctx, q, args...)
}

// RunInfoByID reads one run (ErrNotFound if none).
func (s *Store) RunInfoByID(ctx context.Context, id string) (*RunInfo, error) {
	return scanRunInfo(s.DB.QueryRowContext(ctx, `SELECT `+runInfoCols+` FROM runs WHERE id=?`, id))
}

// RunsOf lists the newest runs of an owner (accounts.id or passive_users.id).
func (s *Store) RunsOf(ctx context.Context, ownerID string, limit int) ([]*RunInfo, error) {
	return s.runInfos(ctx, `SELECT `+runInfoCols+` FROM runs WHERE account_id=? ORDER BY created_ms DESC LIMIT ?`, ownerID, limit)
}

// FinishedCounts counts the runs that ended at or after sinceMs by state
// (done, failed).
func (s *Store) FinishedCounts(ctx context.Context, sinceMs int64) (map[string]int, error) {
	return s.countBy(ctx, `SELECT state, COUNT(*) FROM runs WHERE finished_ms >= ? GROUP BY state`, sinceMs)
}

// DMCounts counts the runs that ended at or after sinceMs by delivery DM
// state (sent, unknown, unresolved; runs without a DM are not counted).
func (s *Store) DMCounts(ctx context.Context, sinceMs int64) (map[string]int, error) {
	return s.countBy(ctx, `SELECT dm_state, COUNT(*) FROM runs WHERE finished_ms >= ? AND dm_state IS NOT NULL GROUP BY dm_state`, sinceMs)
}

func (s *Store) countBy(ctx context.Context, q string, args ...any) (map[string]int, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k sql.NullString
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k.String] += n
	}
	return out, rows.Err()
}

// OwnerOutcome is one ended run's owner and outcome (hosts' error rates).
type OwnerOutcome struct {
	OwnerKey, State, Error string
}

// FinishedOutcomes lists owner, state and error of every run that ended at
// or after sinceMs (bounded by the window; through runs_finished).
func (s *Store) FinishedOutcomes(ctx context.Context, sinceMs int64) ([]OwnerOutcome, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT owner_key, state, error FROM runs WHERE finished_ms >= ?`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnerOutcome
	for rows.Next() {
		var o, e sql.NullString
		var st string
		if err := rows.Scan(&o, &st, &e); err != nil {
			return nil, err
		}
		out = append(out, OwnerOutcome{OwnerKey: o.String, State: st, Error: e.String})
	}
	return out, rows.Err()
}

// ChunkInfo is one map chunk's progress (no note ids, no result).
type ChunkInfo struct {
	Idx   int    `json:"idx"`
	State string `json:"state"`
	Notes int    `json:"notes"`
}

// RunChunks lists a run's chunks with the number of notes in each.
func (s *Store) RunChunks(ctx context.Context, runID string) ([]ChunkInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT idx, state, note_ids FROM run_chunks WHERE run_id=? ORDER BY idx`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChunkInfo
	for rows.Next() {
		var c ChunkInfo
		var ids string
		if err := rows.Scan(&c.Idx, &c.State, &ids); err != nil {
			return nil, err
		}
		var list []json.RawMessage
		if json.Unmarshal([]byte(ids), &list) == nil {
			c.Notes = len(list)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RunNoteCounts counts a run's stored notes by kind ("tl", "mention") and
// how many of them were excluded.
func (s *Store) RunNoteCounts(ctx context.Context, runID string) (byKind map[string]int, excluded int, err error) {
	byKind, err = s.countBy(ctx, `SELECT kind, COUNT(*) FROM run_notes WHERE run_id=? GROUP BY kind`, runID)
	if err != nil {
		return nil, 0, err
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_notes WHERE run_id=? AND excluded IS NOT NULL`, runID).Scan(&excluded)
	return byKind, excluded, err
}

// RunCounted reports whether the run counts toward its owner's daily cap
// (known=false: no run_quota row).
func (s *Store) RunCounted(ctx context.Context, runID string) (counted, known bool, err error) {
	var c int
	err = s.DB.QueryRowContext(ctx, `SELECT counted FROM run_quota WHERE run_id=?`, runID).Scan(&c)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return c != 0, err == nil, err
}

// QuotaOwners counts, per owner key, the counted runs started at or after
// sinceMs (through run_quota_created).
func (s *Store) QuotaOwners(ctx context.Context, sinceMs int64) (map[string]int, error) {
	return s.countBy(ctx, `SELECT owner_key, COUNT(*) FROM run_quota WHERE created_ms >= ? AND counted=1 GROUP BY owner_key`, sinceMs)
}

// ---- owners ----

// OwnerName returns host and username of a run owner (accounts.id, or
// passive_users.id for a passive run); ErrNotFound if it is gone.
func (s *Store) OwnerName(ctx context.Context, id string, passive bool) (host, username string, err error) {
	q := `SELECT host, username FROM accounts WHERE id=?`
	if passive {
		q = `SELECT host, username FROM passive_users WHERE id=?`
	}
	err = s.DB.QueryRowContext(ctx, q, id).Scan(&host, &username)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return host, username, err
}

// AccountInfo is an account as the admin commands show it (no token).
type AccountInfo struct {
	ID, Host, Username, API, RemoteUserID string
	CreatedMs                             int64
	DailyHour                             sql.NullInt64
	DailyLastMs                           sql.NullInt64
	LastUntilMs                           sql.NullInt64
}

const accountInfoCols = `id,host,username,api,remote_user_id,created_ms,daily_hour,daily_last_ms,last_until_ms`

func scanAccountInfo(sc interface{ Scan(...any) error }) (*AccountInfo, error) {
	var a AccountInfo
	if err := sc.Scan(&a.ID, &a.Host, &a.Username, &a.API, &a.RemoteUserID, &a.CreatedMs, &a.DailyHour, &a.DailyLastMs, &a.LastUntilMs); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if a.API == "" {
		a.API = APIMisskey
	}
	return &a, nil
}

// AccountInfos lists accounts (all hosts when host is ""), by host and
// username, at most limit.
func (s *Store) AccountInfos(ctx context.Context, host string, limit int) ([]*AccountInfo, error) {
	q := `SELECT ` + accountInfoCols + ` FROM accounts`
	var args []any
	if host != "" {
		q += ` WHERE host=?`
		args = append(args, strings.ToLower(host))
	}
	q += ` ORDER BY host, username LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccountInfo
	for rows.Next() {
		a, err := scanAccountInfo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AccountInfoByAcct finds an account by host and username (case-insensitive).
func (s *Store) AccountInfoByAcct(ctx context.Context, host, username string) (*AccountInfo, error) {
	return scanAccountInfo(s.DB.QueryRowContext(ctx, `SELECT `+accountInfoCols+` FROM accounts WHERE host=? AND LOWER(username)=LOWER(?)`, strings.ToLower(host), username))
}

// AccountInfoByID reads one account.
func (s *Store) AccountInfoByID(ctx context.Context, id string) (*AccountInfo, error) {
	return scanAccountInfo(s.DB.QueryRowContext(ctx, `SELECT `+accountInfoCols+` FROM accounts WHERE id=?`, id))
}

// TokenCounts is an account's device tokens, counted.
type TokenCounts struct {
	Tokens  int // all rows
	Devices int // claimed by a device
	Ended   int // kept only for scheduled summaries
}

// AccountTokenCounts counts every account's tokens (one pass over
// account_tokens, at most MaxDeviceTokens rows per account).
func (s *Store) AccountTokenCounts(ctx context.Context) (map[string]TokenCounts, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT account_id, COUNT(*), SUM(CASE WHEN device_id IS NULL THEN 0 ELSE 1 END), SUM(ended) FROM account_tokens GROUP BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TokenCounts{}
	for rows.Next() {
		var id string
		var c TokenCounts
		var dev, ended sql.NullInt64
		if err := rows.Scan(&id, &c.Tokens, &dev, &ended); err != nil {
			return nil, err
		}
		c.Devices, c.Ended = int(dev.Int64), int(ended.Int64)
		out[id] = c
	}
	return out, rows.Err()
}

// LiveSessionCounts counts the unexpired login sessions per account.
func (s *Store) LiveSessionCounts(ctx context.Context, now int64) (map[string]int, error) {
	return s.countBy(ctx, `SELECT account_id, COUNT(*) FROM web_sessions WHERE expires_ms >= ? GROUP BY account_id`, now)
}

// TokenInfo is one device token without its value or hash.
type TokenInfo struct {
	ID, Label                       string
	HasDevice, Ended, Hashed        bool
	CreatedMs, LastUsedMs, LastOKMs int64
}

// AccountTokenInfos lists an account's tokens, most recently used first.
func (s *Store) AccountTokenInfos(ctx context.Context, accountID string) ([]TokenInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, label, CASE WHEN device_id IS NULL THEN 0 ELSE 1 END, ended, CASE WHEN token_hash='' THEN 0 ELSE 1 END, created_ms, last_used_ms, last_ok_ms FROM account_tokens WHERE account_id=? ORDER BY last_used_ms DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenInfo
	for rows.Next() {
		var t TokenInfo
		var dev, ended, hashed int
		if err := rows.Scan(&t.ID, &t.Label, &dev, &ended, &hashed, &t.CreatedMs, &t.LastUsedMs, &t.LastOKMs); err != nil {
			return nil, err
		}
		t.HasDevice, t.Ended, t.Hashed = dev != 0, ended != 0, hashed != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// PassiveInfo is a passive requester.
type PassiveInfo struct {
	ID, Host, Username string
	FollowingCount     sql.NullInt64
	CreatedMs          int64
}

// PassiveInfos lists passive requesters (all hosts when host is ""), at most limit.
func (s *Store) PassiveInfos(ctx context.Context, host string, limit int) ([]*PassiveInfo, error) {
	q := `SELECT id, host, username, following_count, created_ms FROM passive_users`
	var args []any
	if host != "" {
		q += ` WHERE host=?`
		args = append(args, strings.ToLower(host))
	}
	q += ` ORDER BY host, username LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PassiveInfo
	for rows.Next() {
		var p PassiveInfo
		if err := rows.Scan(&p.ID, &p.Host, &p.Username, &p.FollowingCount, &p.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// PassiveInfoByAcct finds a passive requester by host and username.
func (s *Store) PassiveInfoByAcct(ctx context.Context, host, username string) (*PassiveInfo, error) {
	var p PassiveInfo
	err := s.DB.QueryRowContext(ctx, `SELECT id, host, username, following_count, created_ms FROM passive_users WHERE host=? AND LOWER(username)=LOWER(?)`, strings.ToLower(host), username).
		Scan(&p.ID, &p.Host, &p.Username, &p.FollowingCount, &p.CreatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// HostCount is how many owners a host has, by API.
type HostCount struct {
	Host, API string
	N         int
}

// AccountsPerHost counts accounts per host and API.
func (s *Store) AccountsPerHost(ctx context.Context) ([]HostCount, error) {
	return s.hostCounts(ctx, `SELECT host, api, COUNT(*) FROM accounts GROUP BY host, api`)
}

// PassivePerHost counts passive requesters per host.
func (s *Store) PassivePerHost(ctx context.Context) ([]HostCount, error) {
	return s.hostCounts(ctx, `SELECT host, 'passive', COUNT(*) FROM passive_users GROUP BY host`)
}

func (s *Store) hostCounts(ctx context.Context, q string) ([]HostCount, error) {
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HostCount
	for rows.Next() {
		var h HostCount
		var api sql.NullString
		if err := rows.Scan(&h.Host, &api, &h.N); err != nil {
			return nil, err
		}
		h.API = api.String
		if h.API == "" {
			h.API = APIMisskey
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// OAuthAppHosts lists the hosts with a Mastodon OAuth client registration
// and when it was made (no client id or secret).
func (s *Store) OAuthAppHosts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT host, created_ms FROM oauth_apps`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var h string
		var ms int64
		if err := rows.Scan(&h, &ms); err != nil {
			return nil, err
		}
		out[h] = ms
	}
	return out, rows.Err()
}

// ---- revocations, mentions, llm ----

// RevocationInfo is one queued revocation without the token.
type RevocationInfo struct {
	Host, API        string
	Attempts         int
	DueMs, CreatedMs int64
}

// RevocationInfos lists the revocation queue (pruned after RevokeKeep),
// by due time.
func (s *Store) RevocationInfos(ctx context.Context) ([]RevocationInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT host, api, attempts, due_ms, created_ms FROM token_revocations ORDER BY due_ms`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RevocationInfo
	for rows.Next() {
		var r RevocationInfo
		if err := rows.Scan(&r.Host, &r.API, &r.Attempts, &r.DueMs, &r.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MentionCounts counts the mentions claimed but not yet handled: in
// progress (lease running) and stale (lease ended: retried on a poll).
func (s *Store) MentionCounts(ctx context.Context, now int64) (inProgress, stale int, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN lease_ms >= ? THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN lease_ms IS NULL OR lease_ms < ? THEN 1 ELSE 0 END),0) FROM bot_seen WHERE done=0`, now, now).Scan(&inProgress, &stale)
	return
}

// LLMStates reads every provider's stored rate-limit state (raw JSON).
func (s *Store) LLMStates(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT provider, state FROM llm_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, st string
		if err := rows.Scan(&p, &st); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

// PassiveCount counts the passive requesters.
func (s *Store) PassiveCount(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM passive_users`).Scan(&n)
	return n, err
}

// UnhashedTokenCount counts the tokens whose hash is not known yet (copied
// by schema step 2; the work loop fills them in).
func (s *Store) UnhashedTokenCount(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_tokens WHERE token_hash=''`).Scan(&n)
	return n, err
}
