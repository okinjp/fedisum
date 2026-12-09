package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Versioned migrations.
//
// schema_meta holds one row (id=1) with the schema version of the
// database. Version 1 is the baseline (Store.baseline): the whole
// schema-upgrade routine of the releases before versioning, which brings a
// database written by any of them, or an empty one, to version 1. A
// database without a version (no schema_meta, or version 0) gets the
// baseline, then version 1 is recorded.
//
// Every later change is a Step with the next version number, appended to
// steps. Migrate runs, in order and once each, the steps whose version is
// above the database's, and records each step's version right after it.
//
// Rules for a step:
//
//   - Run every statement through q, never s.DB: on SQLite and PostgreSQL
//     q is the step's transaction (SQLite has one connection, so a
//     statement on s.DB would wait for the transaction forever).
//   - Be idempotent. MySQL commits implicitly at each DDL statement, so a
//     MySQL step runs outside a transaction, can stop half way, and can be
//     run by two processes starting at the same time (see runStep). Probe
//     before ALTER TABLE, treat duplicate column / index errors as done
//     (isDuplicateColumn, isDuplicateIndex), write UPDATEs that are no-ops
//     the second time.
//   - Update schemaTmpl to the new schema as well: a fresh database gets
//     schemaTmpl from the baseline and then runs the step anyway (another
//     reason it must tolerate finding its change already made).
//   - Never renumber or remove a released step.
//
// The PHP port shares schema_meta and the numbering: a step number means
// the same change in both.

// Step is one versioned schema change (see the rules above).
type Step struct {
	Version int
	Name    string
	Up      func(ctx context.Context, s *Store, q Querier) error
}

// Querier is what a step runs its statements on: *DB or *Tx (statements
// are rewritten for the dialect either way).
type Querier interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// BaselineVersion is the schema version the baseline brings a database to.
const BaselineVersion = 1

// steps are the versioned changes after the baseline, in version order
// (2, 3, ...).
var steps = []Step{
	{Version: 2, Name: "per-device tokens and Mastodon OAuth", Up: stepTokens},
	{Version: 3, Name: "remove passive mode", Up: stepRemovePassive},
	{Version: 4, Name: "api tokens", Up: stepAPITokens},
	{Version: 5, Name: "multi-source runs (ltl/both/group foundation)", Up: stepSources},
	{Version: 6, Name: "group member targets on early version 5", Up: stepMemberTarget},
	{Version: 7, Name: "group link intent on sign-ins", Up: stepGroupIntent},
	{Version: 8, Name: "borrowed sessions of instant switching", Up: stepBorrowedSessions},
}

// SchemaVersion is the newest schema version this build knows.
func SchemaVersion() int { return latestVersion(steps) }

// ErrSchemaTooNew is returned by Migrate (and PlanMigration) when the
// database was upgraded by a newer fedisum: this build would not know its
// schema. Downgrading is not supported.
var ErrSchemaTooNew = errors.New("the database was upgraded by a newer fedisum")

// schemaTooNew wraps ErrSchemaTooNew with both versions and what to do.
func schemaTooNew(db, known int) error {
	return fmt.Errorf("%w (database schema version %d, this fedisum knows up to %d): "+
		"restore the backup taken before that upgrade, or run a fedisum at least as new as the one that upgraded it",
		ErrSchemaTooNew, db, known)
}

func latestVersion(st []Step) int {
	v := BaselineVersion
	for _, s := range st {
		v = max(v, s.Version)
	}
	return v
}

// checkSteps makes sure the steps are numbered BaselineVersion+1, +2, ...
// with no gap (a programming error, caught by the tests).
func checkSteps(st []Step) error {
	for i, s := range st {
		if want := BaselineVersion + 1 + i; s.Version != want {
			return fmt.Errorf("store: migration step %q has version %d, want %d", s.Name, s.Version, want)
		}
		if s.Up == nil {
			return fmt.Errorf("store: migration step %d has no Up", s.Version)
		}
	}
	return nil
}

// MigrationPlan is what Migrate would do (PlanMigration).
type MigrationPlan struct {
	// Current is the database's schema version; 0 when none is recorded
	// (empty, or written by a fedisum from before versioning).
	Current int
	// Target is SchemaVersion: the version Migrate brings it to.
	Target int
	// Baseline is true when the baseline would run (Current is 0).
	Baseline bool
	// Steps are the steps that would run, in order.
	Steps []Step
}

// PlanMigration reports what Migrate would do, writing nothing. With a
// database newer than this build it returns the plan and an error
// wrapping ErrSchemaTooNew.
func (s *Store) PlanMigration(ctx context.Context) (MigrationPlan, error) {
	return s.planMigration(ctx, steps)
}

func (s *Store) planMigration(ctx context.Context, st []Step) (MigrationPlan, error) {
	if err := checkSteps(st); err != nil {
		return MigrationPlan{}, err
	}
	cur, err := s.DatabaseVersion(ctx)
	if err != nil {
		return MigrationPlan{}, err
	}
	p := MigrationPlan{Current: cur, Target: latestVersion(st), Baseline: cur < BaselineVersion}
	if cur > p.Target {
		return p, schemaTooNew(cur, p.Target)
	}
	for _, x := range st {
		if x.Version > cur {
			p.Steps = append(p.Steps, x)
		}
	}
	return p, nil
}

// DatabaseVersion reads the database's schema version without writing:
// 0 when schema_meta or its row does not exist.
func (s *Store) DatabaseVersion(ctx context.Context) (int, error) {
	for try := 0; ; try++ {
		var v int
		err := s.DB.QueryRowContext(ctx, `SELECT version FROM schema_meta WHERE id=1`).Scan(&v)
		switch {
		case err == nil:
			return v, nil
		case errors.Is(err, sql.ErrNoRows):
			return 0, nil
		case !s.tableExists(ctx, `SELECT version FROM schema_meta`):
			return 0, nil
		case try == 0:
			// created by a concurrent Migrate between the two queries
			continue
		default:
			return 0, err
		}
	}
}

// Migrate creates the schema or upgrades it to SchemaVersion (see the
// comment at the top of this file). Safe to run on every start and from
// several processes at once. A database upgraded by a newer fedisum is
// refused with an error wrapping ErrSchemaTooNew.
func (s *Store) Migrate(ctx context.Context) error {
	return s.migrate(ctx, steps)
}

func (s *Store) migrate(ctx context.Context, st []Step) error {
	if err := checkSteps(st); err != nil {
		return err
	}
	target := latestVersion(st)
	// The version is read before anything else is touched, so a newer
	// database is refused unchanged.
	cur, err := s.DatabaseVersion(ctx)
	if err != nil {
		return err
	}
	if cur > target {
		return schemaTooNew(cur, target)
	}
	for _, q := range statements(schemaMetaDDL) {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// the row, inserted once (a concurrent Migrate may insert it first)
	if _, err := s.DB.ExecContext(ctx, s.Dialect.Upsert("schema_meta", []string{"id", "version", "updated_ms"}, []string{"id"}), 1, 0, Now()); err != nil {
		return err
	}
	if cur < BaselineVersion {
		if err := s.baseline(ctx); err != nil {
			return err
		}
		if err := s.raiseVersion(ctx, s.DB, BaselineVersion); err != nil {
			return err
		}
	}
	for _, x := range st {
		if x.Version <= cur {
			continue
		}
		if err := s.runStep(ctx, x); err != nil {
			return fmt.Errorf("migration step %d (%s): %w", x.Version, x.Name, err)
		}
	}
	return nil
}

// raiseVersion records version v unless the database is already at v or
// above: the version never goes down, whichever of two concurrent
// Migrates writes last.
func (s *Store) raiseVersion(ctx context.Context, q Querier, v int) error {
	_, err := q.ExecContext(ctx, `UPDATE schema_meta SET version=?, updated_ms=? WHERE id=1 AND version<?`, v, Now(), v)
	return err
}

// runStep runs one step and records its version.
//
// SQLite and PostgreSQL (transactional DDL): one transaction that first
// moves the version from x.Version-1 to x.Version, then runs the step. The
// UPDATE takes the write lock (SQLite) or the row lock (PostgreSQL), so a
// second process starting at the same time waits at it and, once the
// first commits, updates no row and skips the step; if the step fails the
// version goes back with the rollback. (A SQLite waiter gives up after
// busy_timeout; its Migrate then fails and the next start retries.)
//
// MySQL commits at every DDL statement, so no transaction would hold: the
// step runs on the plain handle and the version is raised after it with
// raiseVersion. Two processes starting together may both run the step,
// which is why steps must be idempotent; a step that fails half way is
// run again from the start next time.
func (s *Store) runStep(ctx context.Context, x Step) error {
	if s.Dialect == MySQL {
		if err := x.Up(ctx, s, s.DB); err != nil {
			return err
		}
		return s.raiseVersion(ctx, s.DB, x.Version)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE schema_meta SET version=?, updated_ms=? WHERE id=1 AND version=?`, x.Version, Now(), x.Version-1)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		// another process ran it (or is past it)
		var v int
		if err := tx.QueryRowContext(ctx, `SELECT version FROM schema_meta WHERE id=1`).Scan(&v); err != nil {
			return err
		}
		if v >= x.Version {
			return nil
		}
		return fmt.Errorf("store: schema version is %d, expected %d before this step", v, x.Version-1)
	}
	if err := x.Up(ctx, s, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// stepRemovePassive is schema step 3: passive (follow-graph) mode is gone.
// Its runs (delivering ones included, so none keeps an active_key), the
// passive_users and run_followees tables, the stored mute filters
// (accounts.filters_json / filters_ms) and runs.mode are deleted. Every
// statement is guarded by an existence probe, so a fresh database (whose
// baseline already has the new schema) and a half-migrated MySQL database
// both pass through.
func stepRemovePassive(ctx context.Context, s *Store, q Querier) error {
	hasPassiveUsers, err := tableExistsQ(ctx, s, q, "passive_users")
	if err != nil {
		return err
	}
	hasMode, err := columnExists(ctx, s, q, "runs", "mode")
	if err != nil {
		return err
	}
	// The passive runs, however they are marked: by mode, or by an owner
	// that is a passive requester (databases from before runs.mode).
	var conds []string
	if hasMode {
		conds = append(conds, `mode='passive'`)
	}
	if hasPassiveUsers {
		conds = append(conds, `account_id IN (SELECT id FROM passive_users)`)
	}
	if len(conds) > 0 {
		where := "(" + conds[0]
		for _, c := range conds[1:] {
			where += " OR " + c
		}
		where += ")"
		for _, t := range []string{"run_notes", "run_chunks", "run_sources"} {
			if _, err := q.ExecContext(ctx, `DELETE FROM `+t+` WHERE run_id IN (SELECT id FROM runs WHERE `+where+`)`); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM runs WHERE `+where); err != nil {
			return err
		}
	}
	for _, t := range []string{"run_followees", "passive_users"} {
		if _, err := q.ExecContext(ctx, `DROP TABLE IF EXISTS `+t); err != nil {
			return err
		}
	}
	for _, c := range [][2]string{{"accounts", "filters_json"}, {"accounts", "filters_ms"}, {"runs", "mode"}} {
		if err := dropColumn(ctx, s, q, c[0], c[1]); err != nil {
			return err
		}
	}
	return nil
}

// tableExistsQ reports whether table exists, asking through q (a step's
// transaction), never s.DB.
func tableExistsQ(ctx context.Context, s *Store, q Querier, table string) (bool, error) {
	var probe string
	switch s.Dialect {
	case SQLite:
		probe = `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='` + table + `'`
	case MySQL:
		probe = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name='` + table + `'`
	default:
		probe = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name='` + table + `'`
	}
	var n int
	if err := q.QueryRowContext(ctx, probe).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// columnExists reports whether table has column, asking through q the way
// addColumn does (a failed probe would abort a PostgreSQL transaction).
func columnExists(ctx context.Context, s *Store, q Querier, table, col string) (bool, error) {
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
		return false, err
	}
	return n > 0, nil
}

// dropColumn drops table.column unless it is already gone.
func dropColumn(ctx context.Context, s *Store, q Querier, table, col string) error {
	has, err := columnExists(ctx, s, q, table, col)
	if err != nil || !has {
		return err
	}
	_, err = q.ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN `+col)
	return err
}
