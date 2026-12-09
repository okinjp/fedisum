package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Schema step 5 (2026-12-08): the multi-source foundation shared by the
// local timeline (LTL / both) and groups (docs/COMMON_COMPONENTS_DESIGN.md).
//
//   - runs.target ("htl" / "ltl" / "both" / "group", default "htl") and
//     runs.group_id (NULL except for group runs);
//   - run_sources: one row per fetch source of a run (its cursor, state
//     and statistics). A single-target run has one row; runs from before
//     version 5 have none, and readers fall back to the old display;
//   - run_notes.source_key, with the primary key rebuilt to
//     (run_id, source_key, note_id, kind) so note ids of different
//     servers cannot collide;
//   - run_quota.weight / kind: the daily cap counts SUM(weight);
//     kind is "run" or "reserve" (a slot reserved ahead, e.g. for a
//     daily both summary). counted stays as the weight>0 mirror;
//   - groups / group_members: the group tables (unused until the group
//     stage, created now so the schema moves once). One account belongs
//     to at most one group (UNIQUE on group_members.account_id), which
//     keeps "the daily summary fires on the group side only" decidable.
//     group_members.target is that member's summary target in the
//     group ("htl" / "ltl" / "both", default "htl"): a group run reads
//     each member's chosen timelines, one source per timeline.
//
// "groups" is a reserved word in MySQL and PostgreSQL, so the table name
// is always written `groups` (the DB wrapper turns the backticks into
// double quotes for PostgreSQL).

// Run targets (runs.target).
const (
	TargetHTL   = "htl"
	TargetLTL   = "ltl"
	TargetBoth  = "both"
	TargetGroup = "group"
)

// Source kinds (run_sources.kind, and a source's key for single-account
// runs: the kind itself).
const (
	SourceHTL = "htl"
	SourceLTL = "ltl"
)

// NormalizeMemberTarget is a group member's target as stored
// (group_members.target): "ltl" / "both" stand, anything else
// (including "" from an older export) is "htl".
func NormalizeMemberTarget(target string) string {
	switch target {
	case TargetLTL, TargetBoth:
		return target
	}
	return TargetHTL
}

// MemberSourceKinds is the timelines one member target reads, in
// fetch order: both is home then local, as a single-account both.
func MemberSourceKinds(target string) []string {
	switch NormalizeMemberTarget(target) {
	case TargetLTL:
		return []string{SourceLTL}
	case TargetBoth:
		return []string{SourceHTL, SourceLTL}
	}
	return []string{SourceHTL}
}

// Run source states (run_sources.state).
const (
	SourcePending  = "pending"
	SourceFetching = "fetching"
	SourceDone     = "done"
	SourceFailed   = "failed"
)

// Quota row kinds (run_quota.kind).
const (
	QuotaRun     = "run"
	QuotaReserve = "reserve"
)

// sourcesDDL are the tables of schema step 5. It is part of schemaTmpl.
const sourcesDDL = `
CREATE TABLE IF NOT EXISTS run_sources (
  run_id VARCHAR(32) NOT NULL,
  source_key VARCHAR(64) NOT NULL,
  account_id VARCHAR(32) NOT NULL,
  kind VARCHAR(8) NOT NULL,
  state VARCHAR(16) NOT NULL,
  {cursor} VARCHAR(64),
  fetched INT NOT NULL DEFAULT 0,
  truncated SMALLINT NOT NULL DEFAULT 0,
  feed_short SMALLINT NOT NULL DEFAULT 0,
  feed_from_ms BIGINT,
  error {text},
  PRIMARY KEY (run_id, source_key)
);
CREATE TABLE IF NOT EXISTS ` + "`groups`" + ` (
  id VARCHAR(32) PRIMARY KEY,
  owner_account_id VARCHAR(32) NOT NULL,
  daily_hour SMALLINT,
  daily_last_ms BIGINT,
  last_until_ms BIGINT,
  settings_json {text} NOT NULL,
  created_ms BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS group_members (
  group_id VARCHAR(32) NOT NULL,
  account_id VARCHAR(32) NOT NULL,
  joined_ms BIGINT NOT NULL,
  target VARCHAR(8) NOT NULL DEFAULT 'htl',
  PRIMARY KEY (group_id, account_id),
  UNIQUE (account_id)
);
`

// stepSources is schema step 5. Idempotent: columns and tables are
// added unless present, backfills run only when their column was just
// added (so a half-migrated MySQL database, or two processes migrating
// at once, cannot rewrite rows the new code already wrote), and the
// run_notes primary key is rebuilt only while it lacks source_key.
func stepSources(ctx context.Context, s *Store, q Querier) error {
	if _, err := addColumnIfMissing(ctx, s, q, "runs", "target", "VARCHAR(8) NOT NULL DEFAULT 'htl'"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, s, q, "runs", "group_id", "VARCHAR(32)"); err != nil {
		return err
	}
	ddl := strings.NewReplacer("{cursor}", "`cursor`", "{text}", s.Dialect.textType()).Replace(sourcesDDL)
	for _, st := range statements(ddl) {
		if _, err := q.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	// a database that reached version 5 before member targets
	// existed has group_members without the column; step 5 does
	// not run there again, so step 6 (addMemberTarget) adds it
	if _, err := addColumnIfMissing(ctx, s, q, "group_members", "target", "VARCHAR(8) NOT NULL DEFAULT 'htl'"); err != nil {
		return err
	}
	added, err := addColumnIfMissing(ctx, s, q, "run_notes", "source_key", "VARCHAR(64) NOT NULL DEFAULT ''")
	if err != nil {
		return err
	}
	if added {
		// Notes fetched before version 5 came from the home timeline;
		// mentions keep the empty key.
		if _, err := q.ExecContext(ctx, `UPDATE run_notes SET source_key='htl' WHERE kind='tl' AND source_key='' `); err != nil {
			return err
		}
	}
	if err := rebuildRunNotesPK(ctx, s, q); err != nil {
		return err
	}
	added, err = addColumnIfMissing(ctx, s, q, "run_quota", "weight", "INT NOT NULL DEFAULT 0")
	if err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, s, q, "run_quota", "kind", "VARCHAR(8) NOT NULL DEFAULT 'run'"); err != nil {
		return err
	}
	if added {
		if _, err := q.ExecContext(ctx, `UPDATE run_quota SET weight=counted`); err != nil {
			return err
		}
	}
	return nil
}

// addColumnIfMissing is addColumn reporting whether it added the column.
func addColumnIfMissing(ctx context.Context, s *Store, q Querier, table, col, typ string) (bool, error) {
	has, err := columnExists(ctx, s, q, table, col)
	if err != nil || has {
		return false, err
	}
	if _, err := q.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+col+` `+typ); err != nil {
		if isDuplicateColumn(err) {
			return false, nil // a concurrent Migrate added it (and backfills)
		}
		return false, err
	}
	return true, nil
}

// primaryKeyCols returns table's primary key columns in order.
func primaryKeyCols(ctx context.Context, s *Store, q Querier, table string) ([]string, error) {
	var probe string
	var args []any
	switch s.Dialect {
	case SQLite:
		probe = `SELECT name FROM pragma_table_info('` + table + `') WHERE pk>0 ORDER BY pk`
	case MySQL:
		probe = `SELECT column_name FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name=? AND index_name='PRIMARY' ORDER BY seq_in_index`
		args = []any{table}
	default:
		probe = `SELECT kcu.column_name FROM information_schema.table_constraints tc ` +
			`JOIN information_schema.key_column_usage kcu ON tc.constraint_name=kcu.constraint_name AND tc.table_schema=kcu.table_schema ` +
			`WHERE tc.table_schema = current_schema() AND tc.table_name=? AND tc.constraint_type='PRIMARY KEY' ORDER BY kcu.ordinal_position`
		args = []any{table}
	}
	rows, err := q.QueryContext(ctx, probe, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// rebuildRunNotesPK moves run_notes' primary key to
// (run_id, source_key, note_id, kind) unless it is already there. The
// table holds only unfinished runs' notes (retention deletes the rest),
// so the rebuild is small. SQLite cannot alter a primary key, so the
// table is copied; MySQL and PostgreSQL alter it in place.
func rebuildRunNotesPK(ctx context.Context, s *Store, q Querier) error {
	want := []string{"run_id", "source_key", "note_id", "kind"}
	pk, err := primaryKeyCols(ctx, s, q, "run_notes")
	if err != nil {
		return err
	}
	if slices.Equal(pk, want) {
		return nil
	}
	switch s.Dialect {
	case SQLite:
		stmts := []string{
			`CREATE TABLE run_notes_new (
  run_id VARCHAR(32) NOT NULL,
  source_key VARCHAR(64) NOT NULL DEFAULT '',
  note_id VARCHAR(32) NOT NULL,
  kind VARCHAR(8) NOT NULL,
  created_ms BIGINT NOT NULL,
  author_id VARCHAR(32) NOT NULL,
  norm_json ` + s.Dialect.textType() + ` NOT NULL,
  excluded VARCHAR(16),
  PRIMARY KEY (run_id, source_key, note_id, kind)
)`,
			`INSERT INTO run_notes_new(run_id,source_key,note_id,kind,created_ms,author_id,norm_json,excluded)
 SELECT run_id,source_key,note_id,kind,created_ms,author_id,norm_json,excluded FROM run_notes`,
			`DROP TABLE run_notes`,
			`ALTER TABLE run_notes_new RENAME TO run_notes`,
		}
		for _, st := range stmts {
			if _, err := q.ExecContext(ctx, st); err != nil {
				return err
			}
		}
		return nil
	case MySQL:
		// Dropping and re-adding the same key (a concurrent Migrate got
		// there first, after our probe) is harmless.
		_, err := q.ExecContext(ctx, `ALTER TABLE run_notes DROP PRIMARY KEY, ADD PRIMARY KEY (run_id, source_key, note_id, kind)`)
		return err
	default: // PostgreSQL
		var name string
		err := q.QueryRowContext(ctx, `SELECT constraint_name FROM information_schema.table_constraints WHERE table_schema = current_schema() AND table_name='run_notes' AND constraint_type='PRIMARY KEY'`).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = q.ExecContext(ctx, `ALTER TABLE run_notes ADD PRIMARY KEY (run_id, source_key, note_id, kind)`)
			return err
		}
		if err != nil {
			return err
		}
		for _, c := range name {
			if c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
				return fmt.Errorf("store: unexpected run_notes primary key constraint name %q", name)
			}
		}
		_, err = q.ExecContext(ctx, `ALTER TABLE run_notes DROP CONSTRAINT "`+name+`", ADD PRIMARY KEY (run_id, source_key, note_id, kind)`)
		return err
	}
}

// RunSource is one fetch source of a run (run_sources).
type RunSource struct {
	RunID      string
	SourceKey  string // "htl" / "ltl" / "acc:<account_id>:<kind>" (older group runs: "acc:<account_id>")
	AccountID  string
	Kind       string // SourceHTL / SourceLTL
	State      string // SourcePending / SourceFetching / SourceDone / SourceFailed
	Cursor     sql.NullString
	Fetched    int
	Truncated  bool // stopped at the fetch cap before the period's start
	FeedShort  bool // the feed ended inside the period
	FeedFromMs sql.NullInt64
	Error      sql.NullString
}

const runSourceCols = "run_id,source_key,account_id,kind,state,`cursor`,fetched,truncated,feed_short,feed_from_ms,error"

func scanRunSource(sc interface{ Scan(...any) error }) (RunSource, error) {
	var rs RunSource
	var trunc, short int
	err := sc.Scan(&rs.RunID, &rs.SourceKey, &rs.AccountID, &rs.Kind, &rs.State, &rs.Cursor,
		&rs.Fetched, &trunc, &short, &rs.FeedFromMs, &rs.Error)
	rs.Truncated, rs.FeedShort = trunc != 0, short != 0
	return rs, err
}

// RunSources lists a run's sources, home before local, then by key.
// A run from before schema version 5 has none.
func (s *Store) RunSources(ctx context.Context, runID string) ([]RunSource, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+runSourceCols+` FROM run_sources WHERE run_id=? ORDER BY kind, source_key`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunSource
	for rows.Next() {
		rs, err := scanRunSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rs)
	}
	return out, rows.Err()
}

// ensureRunSources inserts the run's source rows that are missing
// (insert-or-ignore), inside x. Run creation writes them; the pipeline
// calls it again for a run created before version 5 or imported from an
// older export, seeding the row from the run's old single cursor.
func (s *Store) ensureRunSources(ctx context.Context, x execer, rows []RunSource) error {
	for _, rs := range rows {
		if rs.State == "" {
			rs.State = SourcePending
		}
		trunc, short := 0, 0
		if rs.Truncated {
			trunc = 1
		}
		if rs.FeedShort {
			short = 1
		}
		q := s.Dialect.Upsert("run_sources",
			[]string{"run_id", "source_key", "account_id", "kind", "state", "`cursor`", "fetched", "truncated", "feed_short", "feed_from_ms", "error"},
			[]string{"run_id", "source_key"})
		if _, err := x.ExecContext(ctx, q, rs.RunID, rs.SourceKey, rs.AccountID, rs.Kind, rs.State,
			rs.Cursor, rs.Fetched, trunc, short, rs.FeedFromMs, rs.Error); err != nil {
			return err
		}
	}
	return nil
}

// EnsureRunSources is ensureRunSources on the plain handle.
func (s *Store) EnsureRunSources(ctx context.Context, rows []RunSource) error {
	return s.ensureRunSources(ctx, s.DB, rows)
}

// UpdateRunSource writes a source's progress (state, cursor, counts).
func (s *Store) UpdateRunSource(ctx context.Context, rs RunSource) error {
	trunc, short := 0, 0
	if rs.Truncated {
		trunc = 1
	}
	if rs.FeedShort {
		short = 1
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE run_sources SET state=?, `+"`cursor`"+`=?, fetched=?, truncated=?, feed_short=?, feed_from_ms=?, error=? WHERE run_id=? AND source_key=?`,
		rs.State, rs.Cursor, rs.Fetched, trunc, short, rs.FeedFromMs, rs.Error, rs.RunID, rs.SourceKey)
	return err
}

// sourceRowsFor is the source rows a run of target starts with.
// A group run's rows are its members', carried on Run.Sources at
// creation (the member list can change afterwards; the run keeps
// the sources it started with).
func sourceRowsFor(r Run) []RunSource {
	mk := func(kind string) RunSource {
		return RunSource{RunID: r.ID, SourceKey: kind, AccountID: r.AccountID, Kind: kind, State: SourcePending}
	}
	switch r.Target {
	case TargetLTL:
		return []RunSource{mk(SourceLTL)}
	case TargetBoth:
		return []RunSource{mk(SourceHTL), mk(SourceLTL)}
	case TargetGroup:
		return r.Sources
	default: // htl
		return []RunSource{mk(SourceHTL)}
	}
}

// stepGroupReview is schema step 6, the changes of the group review
// in one step (the PHP port shares the numbering, so they are not
// split): group_members.target for a database that reached version 5
// early (addMemberTarget), the linking intent columns of the sign-ins
// in progress (addGroupIntentColumns) and web_sessions.borrowed
// (addBorrowedColumn). Each part adds only what is missing, so the
// step is idempotent on SQLite, MySQL (no transaction, may stop half
// way) and PostgreSQL alike.
func stepGroupReview(ctx context.Context, s *Store, q Querier) error {
	for _, f := range []func(context.Context, *Store, Querier) error{addMemberTarget, addGroupIntentColumns, addBorrowedColumn} {
		if err := f(ctx, s, q); err != nil {
			return err
		}
	}
	return nil
}

// addMemberTarget (part of step 6): group_members.target for a
// database that reached version 5 on a build from before member
// targets (between abbc921 and 2aa4816). Step 5 adds the column
// too, but a database already at 5 never runs it again. Idempotent:
// nothing happens when the column is there (every other database).
func addMemberTarget(ctx context.Context, s *Store, q Querier) error {
	_, err := addColumnIfMissing(ctx, s, q, "group_members", "target", "VARCHAR(8) NOT NULL DEFAULT 'htl'")
	return err
}
