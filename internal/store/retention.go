package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Retention (spec "保持", 2026-11-28):
//
//   - intermediate data (run_notes, run_chunks, run_followees) is deleted
//     when its run reaches done or failed (finished), and with its run;
//   - a result (runs.result_json: summary text, note URLs and excerpts) is
//     deleted ResultDays after its run ended; the run row stays, without
//     any text, so the page can answer 410 and the bot can recognize a
//     mention it already handled;
//   - the run row itself is deleted RunMetaDays after the run ended, and a
//     passive requester with no run left goes with it;
//   - unregistering or a revoked token deletes everything of the account
//     at once (DeleteAccount, DeletePassiveUser);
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
		`DELETE FROM run_followees WHERE run_id=?`,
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
)

// CleanupStats counts what one Cleanup deleted.
type CleanupStats struct {
	RunsExpired    int // unfinished runs cancelled (older than MaxRun)
	ResultsExpired int // results deleted (runs kept, body-less)
	RunsDeleted    int // run rows deleted (age, or owner gone)
	PassiveUsers   int // passive requesters deleted
	Orphans        int // intermediate / session rows without their owner
}

// Cleanup applies the retention rules. It is safe to run at any time and
// from any process (serve and a cron "work" call it periodically); every
// statement is idempotent. Zero durations take the defaults.
func (s *Store) Cleanup(ctx context.Context, keep Retention) (CleanupStats, error) {
	var st CleanupStats
	if keep.Result <= 0 {
		keep.Result = DefaultResultKeep
	}
	if keep.RunMeta <= 0 {
		keep.RunMeta = DefaultRunMetaKeep
	}
	if keep.RunMeta < keep.Result {
		keep.RunMeta = keep.Result
	}
	expired, err := s.ExpireRuns(ctx, keep.MaxRun)
	st.RunsExpired = len(expired)
	if err != nil {
		return st, err
	}
	now := Now()
	exec := func(n *int, q string, args ...any) error {
		res, err := s.DB.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		if n != nil {
			k, _ := res.RowsAffected()
			*n += int(k)
		}
		return nil
	}
	resultCut := now - keep.Result.Milliseconds()
	metaCut := now - keep.RunMeta.Milliseconds()
	steps := []struct {
		n    *int
		q    string
		args []any
	}{
		// run records past their term
		{&st.RunsDeleted, `DELETE FROM runs WHERE state IN ('done','failed') AND finished_ms < ?`, []any{metaCut}},
		// results past their term: keep only the body-less record
		{&st.ResultsExpired, `UPDATE runs SET result_json=NULL, error=NULL WHERE state IN ('done','failed') AND finished_ms < ? AND (result_json IS NOT NULL OR error IS NOT NULL)`, []any{resultCut}},
		// runs whose owner is gone (an owner deleted while a run was being created)
		{&st.RunsDeleted, `DELETE FROM runs WHERE mode='passive' AND account_id NOT IN (SELECT id FROM passive_users)`, nil},
		{&st.RunsDeleted, `DELETE FROM runs WHERE mode<>'passive' AND account_id NOT IN (SELECT id FROM accounts)`, nil},
		// passive requesters with no run left, first seen before the record term
		{&st.PassiveUsers, `DELETE FROM passive_users WHERE created_ms < ? AND id NOT IN (SELECT account_id FROM runs)`, []any{metaCut}},
		// intermediate rows of finished or missing runs (normally deleted with
		// the run already; this catches what a crash left behind)
		{&st.Orphans, `DELETE FROM run_notes WHERE run_id NOT IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, nil},
		{&st.Orphans, `DELETE FROM run_chunks WHERE run_id NOT IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, nil},
		{&st.Orphans, `DELETE FROM run_followees WHERE run_id NOT IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, nil},
		{&st.Orphans, `DELETE FROM web_sessions WHERE expires_ms < ? OR account_id NOT IN (SELECT id FROM accounts)`, []any{now}},
		{nil, `DELETE FROM miauth_sessions WHERE created_ms < ?`, []any{now - miauthKeep.Milliseconds()}},
		{nil, `DELETE FROM oauth_states WHERE created_ms < ?`, []any{now - OAuthStateTTL.Milliseconds()}},
		// tokens of a deleted account (DeleteAccount queues them for
		// revocation first; this catches what a crash left behind), and
		// revocations that kept failing past RevokeKeep
		{&st.Orphans, `DELETE FROM account_tokens WHERE account_id NOT IN (SELECT id FROM accounts)`, nil},
		{nil, `DELETE FROM token_revocations WHERE created_ms < ?`, []any{now - RevokeKeep.Milliseconds()}},
		{nil, `DELETE FROM run_quota WHERE created_ms < ?`, []any{now - quotaKeep.Milliseconds()}},
		{nil, `DELETE FROM bot_seen WHERE created_ms < ?`, []any{now - BotSeenKeep.Milliseconds()}},
		{nil, `DELETE FROM author_cache WHERE fetched_ms < ?`, []any{now - AuthorCacheKeep.Milliseconds()}},
	}
	for _, x := range steps {
		if err := exec(x.n, x.q, x.args...); err != nil {
			return st, err
		}
	}
	return st, nil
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
