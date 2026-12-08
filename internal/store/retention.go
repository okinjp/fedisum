package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Retention (spec "保持", 2026-11-28):
//
//   - intermediate data (run_notes, run_chunks) is deleted
//     when its run reaches done or failed (finished), and with its run;
//   - a result (runs.result_json: summary text, note URLs and excerpts) is
//     deleted ResultDays after its run ended; the run row stays, without
//     any text, so the page can answer 410 and the bot can recognize a
//     mention it already handled;
//   - the run row itself is deleted RunMetaDays after the run ended;
//   - unregistering or a revoked token deletes everything of the account
//     at once (DeleteAccount);
//   - a run still unfinished MaxRun after it was created (deferred again
//     and again: every LLM stopped, rate limits) is cancelled: it becomes
//     failed with the error ErrExpired, its intermediate data goes, its
//     per-user slot is freed and it stops counting toward the daily cap
//     (ExpireRuns, called by Cleanup). A run already "delivering" has its
//     summary and finishes on its own, so it is left alone.

// ErrRunGone is returned by the writes of a run's steps when the run was
// deleted (its owner unregistered) or has already ended meanwhile: the
// worker drops the step instead of leaving rows without a run.
var ErrRunGone = errors.New("run deleted or finished")

// runAlive checks, inside the transaction of a step's write, that the run
// still exists and is unfinished, so rows written after it cannot outlive
// a concurrent delete. The first statement writes (SQLite then holds its
// write lock before the read; its affected-row count is not used, as MySQL
// reports 0 for an unchanged row) and the read locks the row on MySQL and
// PostgreSQL. On PostgreSQL the UPDATE itself takes the row lock even
// though the value does not change, and under READ COMMITTED it waits for
// a concurrent deleter and then re-checks, so a deleted run reads as gone.
func (s *Store) runAlive(ctx context.Context, tx *Tx, runID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET updated_ms=updated_ms WHERE id=?`, runID); err != nil {
		return err
	}
	// Not COUNT(*): PostgreSQL rejects FOR UPDATE with an aggregate.
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM runs WHERE id=? AND state NOT IN ('done','failed')`+s.Dialect.ForUpdate(), runID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRunGone
	}
	return err
}

func deleteIntermediate(ctx context.Context, x execer, runID string) error {
	for _, q := range []string{
		`DELETE FROM run_notes WHERE run_id=?`,
		`DELETE FROM run_chunks WHERE run_id=?`,
	} {
		if _, err := x.ExecContext(ctx, q, runID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRun deletes one run with its intermediate data and result.
func (s *Store) DeleteRun(ctx context.Context, id string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteIntermediate(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_sources WHERE run_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// Retention is how long finished runs keep their result and their record,
// and how long an unfinished run may take.
type Retention struct {
	Result  time.Duration // result_json after the run ended (default 7 days)
	RunMeta time.Duration // the run row after the run ended (default 30 days)
	MaxRun  time.Duration // an unfinished run after it was created (default 24 hours)
}

// ErrExpired is runs.error of a run cancelled because it did not finish
// within Retention.MaxRun (state failed).
const ErrExpired = "expired: not finished in time"

// Expired reports whether the run was cancelled for taking too long.
func (r *Run) Expired() bool { return r.State == StateFailed && r.Error.String == ErrExpired }

// ExpireRuns cancels every run created more than maxAge ago that is not
// done, failed or delivering: state failed, error ErrExpired, intermediate
// data deleted, active_key freed, the daily-cap record uncounted (the
// same as any failed run). A worker that holds such a run meanwhile gets
// ErrRunGone from its next write. Nobody is messaged (the /run page says
// so); dm_state is left as it was. It returns the cancelled run ids.
// maxAge <= 0 takes the default.
func (s *Store) ExpireRuns(ctx context.Context, maxAge time.Duration) ([]string, error) {
	if maxAge <= 0 {
		maxAge = DefaultMaxRun
	}
	cut := Now() - maxAge.Milliseconds()
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM runs WHERE state NOT IN ('done','failed','delivering') AND created_ms < ?`, cut)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		ok, err := s.expireRun(ctx, id, cut)
		if err != nil {
			return out, err
		}
		if ok {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Store) expireRun(ctx context.Context, id string, cut int64) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := Now()
	// the conditional write takes SQLite's write lock and locks the row on
	// MySQL and PostgreSQL; only a run still eligible changes
	res, err := tx.ExecContext(ctx, `UPDATE runs SET state='failed', error=?, attempts=0, next_ms=?, updated_ms=? WHERE id=? AND state NOT IN ('done','failed','delivering') AND created_ms < ?`,
		ErrExpired, now, now, id, cut)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := finished(ctx, tx, id, StateFailed); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Retention defaults.
const (
	DefaultResultKeep  = 7 * 24 * time.Hour
	DefaultRunMetaKeep = 30 * 24 * time.Hour
	DefaultMaxRun      = 24 * time.Hour
	// BotSeenKeep: handled-mention records (ids only) are kept this long.
	BotSeenKeep = 7 * 24 * time.Hour
	// AuthorCacheKeep: #nobot / isBot lookups older than this are dropped
	// (they are refreshed after a day anyway).
	AuthorCacheKeep = 7 * 24 * time.Hour
	miauthKeep      = 15 * time.Minute
	// OAuthAppKeep: a Mastodon API host's client registration with no
	// account, sign-in in progress or pending revocation there is deleted
	// this long after it was made (a later login registers again).
	OAuthAppKeep = 30 * 24 * time.Hour
)

// CleanupStats counts what one Cleanup deleted.
type CleanupStats struct {
	RunsExpired    int // unfinished runs cancelled (older than MaxRun)
	ResultsExpired int // results deleted (runs kept, body-less)
	RunsDeleted    int // run rows deleted (age, or owner gone)
	Orphans        int // intermediate / session rows without their owner
}

// Cleanup applies the retention rules. It is safe to run at any time and
// from any process (serve and a cron "work" call it periodically); every
// statement is idempotent. Zero durations take the defaults.
func (s *Store) Cleanup(ctx context.Context, keep Retention) (CleanupStats, error) {
	var st CleanupStats
	keep = keep.withDefaults()
	expired, err := s.ExpireRuns(ctx, keep.MaxRun)
	st.RunsExpired = len(expired)
	if err != nil {
		return st, err
	}
	for _, x := range cleanupRules(Now(), keep) {
		q := `DELETE FROM ` + x.table + ` WHERE ` + x.where
		if x.set != "" {
			q = `UPDATE ` + x.table + ` SET ` + x.set + ` WHERE ` + x.where
		}
		res, err := s.DB.ExecContext(ctx, q, x.args...)
		if err != nil {
			return st, err
		}
		if x.stat != nil {
			k, _ := res.RowsAffected()
			*x.stat(&st) += int(k)
		}
	}
	return st, nil
}

func (keep Retention) withDefaults() Retention {
	if keep.Result <= 0 {
		keep.Result = DefaultResultKeep
	}
	if keep.RunMeta <= 0 {
		keep.RunMeta = DefaultRunMetaKeep
	}
	if keep.RunMeta < keep.Result {
		keep.RunMeta = keep.Result
	}
	if keep.MaxRun <= 0 {
		keep.MaxRun = DefaultMaxRun
	}
	return keep
}

// cleanupRule is one statement of Cleanup: DELETE FROM table WHERE where,
// or UPDATE table SET set WHERE where. stat picks the CleanupStats counter
// it adds to (nil: not counted). name is how gc -dry-run lists it.
type cleanupRule struct {
	name, table, set, where string
	args                    []any
	stat                    func(*CleanupStats) *int
}

// cleanupRules are Cleanup's statements after ExpireRuns, in order. The
// dry run (CleanupPlan) counts the rows each would touch with the same
// table and condition.
func cleanupRules(now int64, keep Retention) []cleanupRule {
	resultCut := now - keep.Result.Milliseconds()
	metaCut := now - keep.RunMeta.Milliseconds()
	deleted := func(c *CleanupStats) *int { return &c.RunsDeleted }
	orphans := func(c *CleanupStats) *int { return &c.Orphans }
	return []cleanupRule{
		// run records past their term
		{name: "run records past run_meta_days", table: "runs", where: `state IN ('done','failed') AND finished_ms < ?`, args: []any{metaCut}, stat: deleted},
		// results past their term: keep only the body-less record (the
		// lower bound only leaves out the rows the rule above deleted)
		{name: "results past result_days (the run record stays)", table: "runs", set: `result_json=NULL, error=NULL`,
			where: `state IN ('done','failed') AND finished_ms < ? AND finished_ms >= ? AND (result_json IS NOT NULL OR error IS NOT NULL)`, args: []any{resultCut, metaCut},
			stat: func(c *CleanupStats) *int { return &c.ResultsExpired }},
		// runs whose owner is gone (an owner deleted while a run was being created)
		{name: "runs of a deleted account", table: "runs", where: `account_id NOT IN (SELECT id FROM accounts)`, stat: deleted},
		// intermediate rows of finished or missing runs (normally deleted with
		// the run already; this catches what a crash left behind)
		{name: "notes of ended or missing runs", table: "run_notes", where: `run_id NOT IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, stat: orphans},
		{name: "chunks of ended or missing runs", table: "run_chunks", where: `run_id NOT IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, stat: orphans},
		// source rows live as long as their run record (statistics)
		{name: "sources of missing runs", table: "run_sources", where: `run_id NOT IN (SELECT id FROM runs)`, stat: orphans},
		{name: "group members of a deleted account", table: "group_members", where: `account_id NOT IN (SELECT id FROM accounts)`, stat: orphans},
		{name: "groups of a deleted account", table: "`groups`", where: `owner_account_id NOT IN (SELECT id FROM accounts)`, stat: orphans},
		{name: "expired login sessions", table: "web_sessions", where: `expires_ms < ? OR account_id NOT IN (SELECT id FROM accounts)`, args: []any{now}, stat: orphans},
		{name: "MiAuth sessions not completed", table: "miauth_sessions", where: `created_ms < ?`, args: []any{now - miauthKeep.Milliseconds()}},
		{name: "OAuth authorizations not completed", table: "oauth_states", where: `created_ms < ?`, args: []any{now - OAuthStateTTL.Milliseconds()}},
		// fedisum's client registration on a Mastodon API host that nobody
		// signed in from: no account there, no sign-in in progress and no
		// token waiting for revocation (which needs the registration);
		// anyone can make one by naming a host at login
		{name: "OAuth app registrations unused for 30 days", table: "oauth_apps",
			where: `created_ms < ? AND host NOT IN (SELECT host FROM accounts WHERE api='mastodon') AND host NOT IN (SELECT host FROM oauth_states WHERE created_ms >= ?) AND host NOT IN (SELECT host FROM token_revocations WHERE api='mastodon')`,
			args:  []any{now - OAuthAppKeep.Milliseconds(), now - OAuthStateTTL.Milliseconds()}, stat: orphans},
		// tokens of a deleted account (DeleteAccount queues them for
		// revocation first; this catches what a crash left behind), and
		// revocations that kept failing past RevokeKeep
		{name: "tokens of a deleted account", table: "account_tokens", where: `account_id NOT IN (SELECT id FROM accounts)`, stat: orphans},
		// api tokens: of a deleted account, and revoked or expired ones
		// 30 days after they stopped working
		{name: "api tokens of a deleted account", table: "api_tokens", where: `account_id NOT IN (SELECT id FROM accounts)`, stat: orphans},
		{name: "revoked or expired api tokens past 30 days", table: "api_tokens", where: `(revoked_ms IS NOT NULL AND revoked_ms < ?) OR (expires_ms IS NOT NULL AND expires_ms < ?)`, args: []any{now - 30*24*3600*1000, now - 30*24*3600*1000}, stat: orphans},
		{name: "revocations still failing after a day (given up)", table: "token_revocations", where: `created_ms < ?`, args: []any{now - RevokeKeep.Milliseconds()}},
		{name: "daily-cap records past their window", table: "run_quota", where: `created_ms < ? AND kind<>'reserve'`, args: []any{now - quotaKeep.Milliseconds()}},
		{name: "handled-mention records", table: "bot_seen", where: `created_ms < ?`, args: []any{now - BotSeenKeep.Milliseconds()}},
		{name: "#nobot / bot lookups", table: "author_cache", where: `fetched_ms < ?`, args: []any{now - AuthorCacheKeep.Milliseconds()}},
	}
}

// CleanupItem is what one step of the next Cleanup would touch.
type CleanupItem struct {
	Name   string
	Table  string
	Action string // "delete", "update" or "cancel"
	Rows   int
}

// CleanupPlan counts what Cleanup would do now, writing nothing: first the
// unfinished runs it would cancel (ExpireRuns), then each statement in
// order. Each count is taken on the database as it is, so rows a step
// would only make eligible are not in it. The counts read with the same conditions
// as Cleanup's statements, which scan the tables they clean the same way.
func (s *Store) CleanupPlan(ctx context.Context, keep Retention) ([]CleanupItem, error) {
	return s.CleanupPlanAt(ctx, keep, Now())
}

// CleanupPlanAt is CleanupPlan as of now (Unix ms).
func (s *Store) CleanupPlanAt(ctx context.Context, keep Retention, now int64) ([]CleanupItem, error) {
	keep = keep.withDefaults()
	var out []CleanupItem
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE state NOT IN ('done','failed','delivering') AND created_ms < ?`, now-keep.MaxRun.Milliseconds()).Scan(&n); err != nil {
		return nil, err
	}
	out = append(out, CleanupItem{Name: "unfinished runs older than max_run_hours (cancelled as failed)", Table: "runs", Action: "cancel", Rows: n})
	for _, x := range cleanupRules(now, keep) {
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+x.table+` WHERE `+x.where, x.args...).Scan(&n); err != nil {
			return nil, err
		}
		act := "delete"
		if x.set != "" {
			act = "update"
		}
		out = append(out, CleanupItem{Name: x.name, Table: x.table, Action: act, Rows: n})
	}
	return out, nil
}

// ResultExpired reports whether a run's result was deleted by retention
// (the run ended and kept its page id, but has no result any more).
func (r *Run) ResultExpired() bool {
	return (r.State == StateDone || r.State == StateFailed) && r.PublicID.Valid && !r.ResultJSON.Valid
}

// ---- moving stored results to a new format ----

// StoredResult is one run's result_json, for format migrations.
type StoredResult struct {
	RunID string
	JSON  string
}

// Results returns every stored result (for format migrations at startup).
func (s *Store) Results(ctx context.Context) ([]StoredResult, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, result_json FROM runs WHERE result_json IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredResult
	for rows.Next() {
		var r StoredResult
		if err := rows.Scan(&r.RunID, &r.JSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceResult rewrites a run's result_json (empty = delete the result).
func (s *Store) ReplaceResult(ctx context.Context, runID, resultJSON string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET result_json=? WHERE id=?`, nullStr(resultJSON), runID)
	return err
}
