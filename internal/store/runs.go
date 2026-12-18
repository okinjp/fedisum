package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---- Runs ----

type Run struct {
	ID         string
	AccountID  string
	SinceMs    int64
	UntilMs    int64
	State      string
	Cursor     sql.NullString
	NextMs     int64
	Attempts   int
	Error      sql.NullString
	PublicID   sql.NullString
	StatsJSON  sql.NullString
	ResultJSON sql.NullString
	CreatedMs  int64
	// NoQuota: not counted in runs_per_day (daily summaries). Only read
	// when the run is created; not stored.
	NoQuota bool
	// Weight is how many daily-cap slots the run takes (run_quota.weight):
	// the source count (both = 2, a group of N = N). 0 at creation means
	// 1, or 0 with NoQuota. Only read when the run is created.
	Weight int
	// Remedy: a re-send of a failed daily summary (fedisum redaily).
	// Only read when the run is created; not stored. A remedy run
	// takes no slot and leaves the daily reservation alone: its
	// run_quota row is weight 0 / counted 0 and CreateRunOnce does
	// not consume the reservation for it. Set together with NoQuota
	// and Weight 0.
	Remedy bool
	// Target is what the run summarizes: TargetHTL / TargetLTL /
	// TargetBoth / TargetGroup ("" = htl).
	Target string
	// GroupID is the group of a group run ("" otherwise).
	GroupID string
	// Sources are the run's fetch sources at creation (a group
	// run's members), written to run_sources with the run. Only
	// read when the run is created; not a column.
	Sources []RunSource

	// Bot-triggered runs reply to the mention instead of sending a notification.
	TriggerKind string // "web", "bot", "daily" or "redaily" (a re-sent daily)
	ReplyNoteID sql.NullString
	ReplyUserID sql.NullString
	ReplyAcct   sql.NullString

	// OwnerKey identifies the requester: "host/user id" with the user id
	// as seen on their home server.
	OwnerKey string
	// DMState is the delivery DM's progress: "" (not sent), DMSending
	// (claimed; if a worker died here the result is unknown and the DM is
	// not sent again), DMSent, DMUnknown, DMUnresolved (recipient not found).
	DMState string
	// Notice records a one-time notice already sent ("delayed").
	Notice string
	// Lang is the summary language ("ja" / "en"); "" until decided.
	Lang string
	// PeriodKind tells how the period was chosen: PeriodSinceLast,
	// PeriodFirst, PeriodExplicit, PeriodDaily. Only since-last and first
	// runs move the account's last_until_ms.
	PeriodKind string
	// FinishedMs is when the run reached done / failed (0 = unfinished);
	// retention counts from it.
	FinishedMs int64
	// FeedShort: the home timeline ended before the period's start (a
	// Mastodon home feed keeps only its latest ~800 entries).
	FeedShort bool
}

// Delivery DM states (runs.dm_state).
const (
	DMSending    = "sending"
	DMSent       = "sent"
	DMUnknown    = "unknown"
	DMUnresolved = "unresolved"
)

// Period kinds (runs.period_kind).
const (
	PeriodSinceLast = "since_last"
	PeriodFirst     = "first"
	PeriodExplicit  = "explicit"
	PeriodDaily     = "daily" // the daily summary: the last 24 hours
)

// OwnerKey builds the per-user key.
func OwnerKey(host, userID string) string { return strings.ToLower(host) + "/" + userID }

const runCols = `id,account_id,since_ms,until_ms,state,` + "`cursor`" + `,next_ms,attempts,error,public_id,stats_json,result_json,created_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,owner_key,dm_state,notice,lang,period_kind,finished_ms,feed_short,target,group_id`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var owner, dm, notice, lang, pk, target, group sql.NullString
	var fin sql.NullInt64
	var short int
	err := sc.Scan(&r.ID, &r.AccountID, &r.SinceMs, &r.UntilMs, &r.State, &r.Cursor, &r.NextMs, &r.Attempts, &r.Error, &r.PublicID, &r.StatsJSON, &r.ResultJSON, &r.CreatedMs, &r.TriggerKind, &r.ReplyNoteID, &r.ReplyUserID, &r.ReplyAcct, &owner, &dm, &notice, &lang, &pk, &fin, &short, &target, &group)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.OwnerKey, r.DMState, r.Notice, r.Lang, r.PeriodKind = owner.String, dm.String, notice.String, lang.String, pk.String
	r.FinishedMs = fin.Int64
	r.FeedShort = short != 0
	r.Target, r.GroupID = target.String, group.String
	if r.Target == "" {
		r.Target = TargetHTL
	}
	return &r, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *Run) defaults() {
	if r.TriggerKind == "" {
		r.TriggerKind = "web"
	}
	if r.Target == "" {
		r.Target = TargetHTL
	}
}

// weight is the run's daily-cap weight at creation (see Run.Weight).
func (r *Run) weight() int {
	if r.Weight > 0 {
		return r.Weight
	}
	if r.NoQuota {
		return 0
	}
	return 1
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// insertRun inserts r as queued. The INSERT itself checks the freeze flag
// (spec §22.2), so no run is created after fedisum freeze, even by a
// request that passed an earlier check: ErrFrozen then.
func (s *Store) insertRun(ctx context.Context, x execer, r Run, activeKey any) error {
	now := Now()
	res, err := x.ExecContext(ctx, s.insertRunSQL(),
		r.ID, r.AccountID, r.SinceMs, r.UntilMs, StateQueued, now, now, now, r.TriggerKind, r.ReplyNoteID, r.ReplyUserID, r.ReplyAcct, nullStr(r.OwnerKey), activeKey, nullStr(r.Lang), nullStr(r.PeriodKind), r.Target, nullStr(r.GroupID))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrFrozen
	}
	return nil
}

// CreateRun inserts a queued run as is: no per-user uniqueness and no daily
// limit (tests and tools). Requests go through CreateRunOnce. ErrFrozen
// while the server is frozen.
func (s *Store) CreateRun(ctx context.Context, r Run) error {
	r.defaults()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.insertRun(ctx, tx, r, nil); err != nil {
		return err
	}
	if err := s.ensureRunSources(ctx, tx, sourceRowsFor(r)); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrLimit is returned when a user's daily run cap is reached.
var ErrLimit = errors.New("daily limit reached")

// LimitError is ErrLimit with the time a new run will be accepted again.
type LimitError struct {
	NextMs int64
	Limit  int
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("daily limit (%d) reached until %d", e.Limit, e.NextMs)
}
func (e *LimitError) Is(t error) bool { return t == ErrLimit }

// QuotaWindow is the daily cap's window (rolling 24 hours).
const QuotaWindow = 24 * time.Hour

// quotaKeep is how long run_quota rows are kept. They hold only the owner
// key, the run id and the start time, and are pruned by run creation itself
// (not by Cleanup) once they can no longer count.
const quotaKeep = 48 * time.Hour

// CreateRunOnce creates r as the owner's only unfinished run, atomically:
//
//   - if the owner (r.OwnerKey) already has an unfinished run, that run is
//     returned with created=false and nothing is inserted;
//   - if the owner started limit or more runs in the last QuotaWindow that
//     did not fail, a *LimitError (errors.Is ErrLimit) is returned;
//   - otherwise r is inserted with active_key = owner key (a UNIQUE index
//     makes a concurrent second insert fail; the loser returns the winner's
//     run) and recorded in run_quota;
//   - while the server is frozen (fedisum freeze), nothing is inserted and
//     ErrFrozen is returned (checked by the INSERT itself).
//
// The daily count lives in run_quota, not in runs, so deleting runs (or
// the account) does not reset it. limit <= 0 means no cap.
func (s *Store) CreateRunOnce(ctx context.Context, r Run, limit int) (*Run, bool, error) {
	if r.OwnerKey == "" {
		return nil, false, errors.New("store: run without owner key")
	}
	r.defaults()
	// On MySQL, concurrent creation for one owner can deadlock: the
	// quota prune and the active_key insert take row and gap locks in
	// an order another creator may hold in reverse (the run_quota
	// created_ms index narrows the prune, but does not remove the
	// cycle). InnoDB rolls the losing transaction back whole, so
	// retrying it is safe; the retry then finds the winner's run and
	// returns it. Bounded, with a short backoff; other dialects and
	// other errors are not retried.
	var run *Run
	var created bool
	var err error
	for attempt := 0; ; attempt++ {
		run, created, err = s.createRunOnce(ctx, r, limit)
		if err == nil || attempt >= 4 || s.Dialect != MySQL || !isMySQLLockError(err) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(time.Duration(5<<attempt) * time.Millisecond):
		}
	}
	if err != nil && isUniqueViolation(err) {
		// lost a race with another process: return its run
		ex, gerr := s.UnfinishedRun(ctx, r.OwnerKey)
		if gerr == nil {
			return ex, false, nil
		}
		return nil, false, err
	}
	return run, created, err
}

func (s *Store) createRunOnce(ctx context.Context, r Run, limit int) (*Run, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	now := Now()
	// The first statement writes, so SQLite takes its write lock before the
	// reads below (no stale snapshot across processes).
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE created_ms < ? AND kind<>?`, now-quotaKeep.Milliseconds(), QuotaReserve); err != nil {
		return nil, false, err
	}
	ex, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE active_key=?`, r.OwnerKey))
	if err == nil {
		return ex, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	// A group run is its members' one unfinished run too: a
	// member's own run waits while the group's runs, and a group
	// run waits while any member's own run does (the active_key
	// alone only covers the owner). Checked inside the creating
	// transaction; on SQLite the write lock serializes creators.
	ex, err = scanRun(tx.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs
		WHERE state NOT IN ('done','failed') AND (
			(group_id IS NOT NULL AND group_id IN (SELECT group_id FROM group_members WHERE account_id=?))
			OR (?<>'' AND account_id IN (SELECT account_id FROM group_members WHERE group_id=?))
		) ORDER BY created_ms LIMIT 1`, r.AccountID, r.GroupID, r.GroupID))
	if err == nil {
		return ex, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	if limit > 0 && r.weight() > 0 && r.PeriodKind != PeriodDaily { // daily both's slot was reserved at setting time
		used, err := quotaUsed(ctx, tx, r.OwnerKey, now-QuotaWindow.Milliseconds())
		if err != nil {
			return nil, false, err
		}
		if used+r.weight() > limit {
			// slots free as the oldest counted starts leave the window;
			// the run fits once used+weight-limit of weight has left
			next, err := quotaNextMs(ctx, tx, r.OwnerKey, now-QuotaWindow.Milliseconds(), used+r.weight()-limit)
			if err != nil {
				return nil, false, err
			}
			return nil, false, &LimitError{NextMs: next, Limit: limit}
		}
	}
	if err := s.insertRun(ctx, tx, r, r.OwnerKey); err != nil {
		return nil, false, err
	}
	if r.PeriodKind == PeriodDaily && !r.Remedy && (r.Target == TargetBoth || (r.Target == TargetGroup && r.weight() > 0)) {
		// the extra slot was reserved when the mode was set; the
		// reservation becomes this run's quota row (reserve.go).
		// A remedy run (Remedy) skips this: the failed run's slot
		// was already given back, and the re-send takes no slot.
		if err := consumeReserve(ctx, tx, r, now); err != nil {
			return nil, false, err
		}
	} else {
		counted := 0
		if r.weight() > 0 {
			counted = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,?,?)`, r.ID, r.OwnerKey, now, counted, r.weight(), QuotaRun); err != nil {
			return nil, false, err
		}
	}
	if err := s.ensureRunSources(ctx, tx, sourceRowsFor(r)); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	run, err := s.GetRun(ctx, r.ID)
	return run, err == nil, err
}

// UnfinishedRun returns the owner's unfinished run.
func (s *Store) UnfinishedRun(ctx context.Context, ownerKey string) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE active_key=?`, ownerKey))
}

func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, id))
}

func (s *Store) GetRunByPublicID(ctx context.Context, pid string) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE public_id=?`, pid))
}

// RunByTrigger returns the newest run started by the given mention.
func (s *Store) RunByTrigger(ctx context.Context, noteID string) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE reply_note_id=? ORDER BY created_ms DESC LIMIT 1`, noteID))
}

// RecentResults lists the account's finished runs whose result is still
// kept (newest first, at most limit), the group's summaries
// included when the account is a member.
func (s *Store) RecentResults(ctx context.Context, a *Account, limit int) ([]*Run, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE state='done' AND public_id IS NOT NULL AND result_json IS NOT NULL AND (account_id=? OR group_id IN (SELECT group_id FROM group_members WHERE account_id=?)) ORDER BY created_ms DESC LIMIT ?`, a.ID, a.ID, limit)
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

// ActiveRun returns an unfinished run of the account, if any
// (the group's run counts for every member).
func (s *Store) ActiveRun(ctx context.Context, accountID string) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE (account_id=? OR group_id IN (SELECT group_id FROM group_members WHERE account_id=?)) AND state NOT IN ('done','failed') ORDER BY created_ms DESC LIMIT 1`, accountID, accountID))
}

// DueRun returns the oldest runnable, unleased run without claiming it.
func (s *Store) DueRun(ctx context.Context) (*Run, error) {
	now := Now()
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE state NOT IN ('done','failed') AND next_ms<=? AND (lease_until IS NULL OR lease_until<?) ORDER BY next_ms LIMIT 1`, now, now))
}

// ClaimOptions tunes ClaimDueRun.
type ClaimOptions struct {
	Owner string        // worker id written to lease_owner
	Lease time.Duration // how long the claim holds
}

// ClaimDueRun picks the oldest runnable run nobody holds and leases it to
// opt.Owner until now+opt.Lease, atomically: the lease is taken by
// UPDATE … WHERE (lease_until IS NULL OR lease_until < now), and only the
// worker whose UPDATE changed the row runs the step. Two workers (serve and
// a cron "work") therefore never run a step of the same run at once. A
// worker that dies leaves the lease to expire. While the server is frozen
// (SetMaintenance) nothing is claimed: ErrNotFound.
func (s *Store) ClaimDueRun(ctx context.Context, opt ClaimOptions) (*Run, error) {
	now := Now()
	q := `SELECT id, state FROM runs WHERE state NOT IN ('done','failed') AND next_ms<=? AND (lease_until IS NULL OR lease_until<?)` + notFrozen + ` ORDER BY next_ms LIMIT 20`
	rows, err := s.DB.QueryContext(ctx, q, now, now)
	if err != nil {
		return nil, err
	}
	type cand struct{ id, state string }
	var cs []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.state); err != nil {
			rows.Close()
			return nil, err
		}
		cs = append(cs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range cs {
		res, err := s.DB.ExecContext(ctx, `UPDATE runs SET lease_until=?, lease_owner=? WHERE id=? AND state NOT IN ('done','failed') AND next_ms<=? AND (lease_until IS NULL OR lease_until<?)`+notFrozen,
			now+opt.Lease.Milliseconds(), opt.Owner, c.id, now, now)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return s.GetRun(ctx, c.id)
		}
	}
	return nil, ErrNotFound
}

// Release ends owner's lease on the run.
func (s *Store) Release(ctx context.Context, id, owner string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET lease_until=NULL, lease_owner=NULL WHERE id=? AND lease_owner=?`, id, owner)
	return err
}

// finished clears the per-user slot of a run that reached done or failed,
// records when it ended (retention counts from it) and deletes its
// intermediate data (fetched notes, chunks and map results) at once: a finished run never resumes. A failed run also stops
// counting toward the daily cap.
func finished(ctx context.Context, x execer, id, state string) error {
	if _, err := x.ExecContext(ctx, `UPDATE runs SET active_key=NULL, finished_ms=? WHERE id=?`, Now(), id); err != nil {
		return err
	}
	if err := deleteIntermediate(ctx, x, id); err != nil {
		return err
	}
	if state == StateFailed {
		if _, err := x.ExecContext(ctx, `UPDATE run_quota SET counted=0, weight=0 WHERE run_id=?`, id); err != nil {
			return err
		}
		// a daily both failure refunds the reserved slot and is not
		// re-reserved that day (reserve.go)
		if err := refundDailyBoth(ctx, x, id); err != nil {
			return err
		}
	}
	return nil
}

// Advance moves a run to a new state/cursor and resets attempts.
// nextMs is when the next step may run (0 = now). A run that was deleted or
// has ended meanwhile (cancelled by ExpireRuns) is left alone: ErrRunGone.
func (s *Store) Advance(ctx context.Context, id, state string, cursor *string, nextMs int64) error {
	if nextMs == 0 {
		nextMs = Now()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET state=?, `+"`cursor`"+`=?, attempts=0, error=NULL, next_ms=?, updated_ms=? WHERE id=?`, state, cursor, nextMs, Now(), id); err != nil {
		return err
	}
	if state == StateDone || state == StateFailed {
		if err := finished(ctx, tx, id, state); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Defer postpones a run without counting it as a failure (budget waits).
// An ended run is not touched (its error stays).
func (s *Store) Defer(ctx context.Context, id string, until int64, note string) error {
	note = ClipError(note)
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET next_ms=?, error=?, updated_ms=? WHERE id=? AND state NOT IN ('done','failed')`, until, note, Now(), id)
	return err
}

// Fail records a failed attempt; after maxAttempts the run becomes failed.
// It reports whether the run is now failed. A run that was deleted or has
// ended meanwhile is left alone: ErrRunGone.
func (s *Store) Fail(ctx context.Context, id string, msg string, retryAt int64, maxAttempts int) (bool, error) {
	msg = ClipError(msg)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, id); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET attempts=attempts+1, error=?, next_ms=?, updated_ms=?,
	  state = CASE WHEN attempts+1 >= ? THEN 'failed' ELSE state END WHERE id=?`, msg, retryAt, Now(), maxAttempts, id); err != nil {
		return false, err
	}
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM runs WHERE id=?`, id).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	failed := state == StateFailed
	if failed {
		if err := finished(ctx, tx, id, state); err != nil {
			return false, err
		}
	}
	return failed, tx.Commit()
}

// Finish saves the result and moves the run to delivering (ErrRunGone if
// it was deleted or has ended meanwhile).
func (s *Store) Finish(ctx context.Context, id, publicID, statsJSON, resultJSON string) error {
	return s.FinishRun(ctx, id, publicID, statsJSON, resultJSON, false)
}

// FinishRun is Finish; uncount also takes the run out of the daily cap
// (a run that produced no summary: nothing in the period, or every map
// chunk failed).
func (s *Store) FinishRun(ctx context.Context, id, publicID, statsJSON, resultJSON string, uncount bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET state='delivering', public_id=?, stats_json=?, result_json=?, attempts=0, error=NULL, next_ms=?, updated_ms=? WHERE id=?`,
		publicID, statsJSON, resultJSON, Now(), Now(), id); err != nil {
		return err
	}
	if uncount {
		if _, err := tx.ExecContext(ctx, `UPDATE run_quota SET counted=0, weight=0 WHERE run_id=?`, id); err != nil {
			return err
		}
		if err := refundDailyBoth(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetLang records the run's summary language.
func (s *Store) SetLang(ctx context.Context, id, lang string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET lang=? WHERE id=?`, lang, id)
	return err
}

// ClaimDM marks the run's delivery DM as being sent. Only one caller gets
// true; a run whose DM is already claimed (sending, sent, unknown) is never
// sent again.
func (s *Store) ClaimDM(ctx context.Context, id string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE runs SET dm_state=? WHERE id=? AND dm_state IS NULL`, DMSending, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetDMState records the DM's outcome; "" un-claims it (definitely not sent,
// may be retried).
func (s *Store) SetDMState(ctx context.Context, id, state string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET dm_state=? WHERE id=?`, nullStr(state), id)
	return err
}

// ClaimNotice records a one-time notice (e.g. "delayed"); true only for the
// first caller.
func (s *Store) ClaimNotice(ctx context.Context, id, notice string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE runs SET notice=? WHERE id=? AND notice IS NULL`, notice, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// backfillOwnerKeys fills runs.owner_key for runs created before
// 2026-11-28, and active_key for their unfinished runs (one per owner; a
// second unfinished run of the same owner keeps NULL and simply finishes).
func (s *Store) backfillOwnerKeys(ctx context.Context) error {
	type row struct{ id, acc, state string }
	rows, err := s.DB.QueryContext(ctx, `SELECT id, account_id, state FROM runs WHERE owner_key IS NULL`)
	if err != nil {
		return err
	}
	var rs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.acc, &r.state); err != nil {
			rows.Close()
			return err
		}
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, r := range rs {
		var host, uid string
		if err := s.DB.QueryRowContext(ctx, `SELECT host, remote_user_id FROM accounts WHERE id=?`, r.acc).Scan(&host, &uid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		key := OwnerKey(host, uid)
		var active any
		if r.state != StateDone && r.state != StateFailed && !taken[key] {
			var n int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE active_key=?`, key).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				active, taken[key] = key, true
			}
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE runs SET owner_key=?, active_key=? WHERE id=?`, key, active, r.id); err != nil {
			return err
		}
	}
	return nil
}

// ---- mentions handled by the bot (bot_seen) ----

// Mention claim results.
const (
	MentionClaimed = iota // the caller handles it now
	MentionDone           // handled before
	MentionBusy           // another process is handling it
	MentionFrozen         // the server is frozen: leave it (and the cursor) for later
)

// ClaimMention takes a mention for handling. A mention is marked done only
// after it was handled successfully (DoneMention); a failed attempt is
// released (ReleaseMention) and retried on the next poll. The claim itself
// is a lease, so serve and a cron "work" polling at the same time never
// handle one mention twice, and a process that dies mid-way leaves the
// mention to be retried once the lease expires. Both statements that can
// take the lease check the freeze flag themselves, so a mention is never
// claimed after fedisum freeze, even by a poll that checked the flag just
// before (MentionFrozen).
func (s *Store) ClaimMention(ctx context.Context, noteID string, lease time.Duration) (int, error) {
	now := Now()
	res, err := s.DB.ExecContext(ctx, s.claimMentionSQL(), noteID, now, 0, now+lease.Milliseconds())
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return MentionClaimed, nil
	}
	var done int
	var leaseMs sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT done, lease_ms FROM bot_seen WHERE note_id=?`, noteID).Scan(&done, &leaseMs)
	if errors.Is(err, sql.ErrNoRows) {
		return MentionFrozen, nil // no row and none inserted: the flag stopped the insert
	}
	if err != nil {
		return 0, err
	}
	if done == 1 {
		return MentionDone, nil
	}
	res, err = s.DB.ExecContext(ctx, `UPDATE bot_seen SET lease_ms=? WHERE note_id=? AND done=0 AND (lease_ms IS NULL OR lease_ms<?)`+notFrozen, now+lease.Milliseconds(), noteID, now)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return MentionClaimed, nil
	}
	if frozen, err := s.Maintenance(ctx); err != nil {
		return 0, err
	} else if frozen {
		return MentionFrozen, nil
	}
	return MentionBusy, nil
}

// DoneMention marks a claimed mention handled.
func (s *Store) DoneMention(ctx context.Context, noteID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE bot_seen SET done=1, lease_ms=NULL WHERE note_id=?`, noteID)
	return err
}

// ReleaseMention gives a claimed mention back for a retry.
func (s *Store) ReleaseMention(ctx context.Context, noteID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM bot_seen WHERE note_id=? AND done=0`, noteID)
	return err
}

// ---- web login sessions ----

// CreateWebSession stores a new login session for the account and returns
// its id (the signed cookie carries only this id). Expired sessions are
// pruned here.
func (s *Store) CreateWebSession(ctx context.Context, id, accountID string, ttl time.Duration) error {
	now := Now()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_ms < ?`, now); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES(?,?,?,?)`, id, accountID, now, now+ttl.Milliseconds())
	return err
}

// WebSession returns the account of a live session.
func (s *Store) WebSession(ctx context.Context, id string) (string, error) {
	var acc string
	err := s.DB.QueryRowContext(ctx, `SELECT account_id FROM web_sessions WHERE id=? AND expires_ms>=?`, id, Now()).Scan(&acc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return acc, err
}

// DeleteWebSession revokes a session (logout).
func (s *Store) DeleteWebSession(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE id=?`, id)
	return err
}

// QuotaUsage reports how many counted runs ownerKey started in the last
// QuotaWindow and, when that reaches limit, when the next run is accepted
// (0 otherwise). limit <= 0 means no cap: used is still counted.
func (s *Store) QuotaUsage(ctx context.Context, ownerKey string, limit int) (used int, nextMs int64, err error) {
	return s.QuotaUsageAt(ctx, ownerKey, limit, Now())
}

// QuotaUsageAt is QuotaUsage as of nowMs.
func (s *Store) QuotaUsageAt(ctx context.Context, ownerKey string, limit int, nowMs int64) (used int, nextMs int64, err error) {
	since := nowMs - QuotaWindow.Milliseconds()
	used, err = quotaUsed(ctx, s.DB, ownerKey, since)
	if err != nil {
		return 0, 0, err
	}
	if limit > 0 && used >= limit {
		nextMs, err = quotaNextMs(ctx, s.DB, ownerKey, since, used-limit+1)
		if err != nil {
			return 0, 0, err
		}
	}
	return used, nextMs, nil
}

// querier is the read side of DB and Tx, for the quota helpers.
type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// quotaUsed is the owner's counted weight at or after sinceMs, plus
// a held daily both reservation however old it is (a standing hold
// until consumed or released; see reserve.go).
func quotaUsed(ctx context.Context, q querier, ownerKey string, sinceMs int64) (int, error) {
	var used sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT SUM(weight) FROM run_quota WHERE owner_key=? AND weight>0 AND (created_ms>=? OR kind=?)`, ownerKey, sinceMs, QuotaReserve).Scan(&used)
	return int(used.Int64), err
}

// quotaNextMs is when need weight of the owner's counted starts has
// left the window: the created_ms of the oldest row at which the
// cumulative weight reaches need, plus the window.
func quotaNextMs(ctx context.Context, q querier, ownerKey string, sinceMs int64, need int) (int64, error) {
	// reservations do not free with the window, so they are not here;
	// when need cannot be met by run rows leaving, the answer is 0
	// (no time at which a slot is known to free)
	rows, err := q.QueryContext(ctx, `SELECT created_ms, weight FROM run_quota WHERE owner_key=? AND weight>0 AND kind<>? AND created_ms>=? ORDER BY created_ms, run_id`, ownerKey, QuotaReserve, sinceMs)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	cum := 0
	for rows.Next() {
		var ms int64
		var w int
		if err := rows.Scan(&ms, &w); err != nil {
			return 0, err
		}
		cum += w
		if cum >= need {
			return ms + QuotaWindow.Milliseconds(), rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return 0, nil
}

// MarkFeedShort records that the run's home timeline ended before the
// period's start.
func (s *Store) MarkFeedShort(ctx context.Context, runID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET feed_short=1 WHERE id=?`, runID)
	return err
}

// MaxErrorRunes caps runs.error as Fail and Defer write it. The text a
// remote server sends is already cut to 200 runes where the error is made
// (apierr.Snippet); this is the backstop for any error string, with room
// for the endpoint and the wrapping around that excerpt.
const MaxErrorRunes = 500

// ClipError cuts s to MaxErrorRunes runes ("…" marks a cut) without
// reading past the cut.
func ClipError(s string) string {
	n := 0
	for i := range s {
		if n == MaxErrorRunes {
			return s[:i] + "…"
		}
		n++
	}
	return s
}
