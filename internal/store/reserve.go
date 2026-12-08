package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The daily both reservation (docs/LTL_DESIGN.md §3): a daily summary
// over home+local takes one extra slot of runs_per_day (the daily
// free slot covers the other). That slot is reserved when the mode is
// set, so manual runs cannot use it up before the daily summary
// fires. The reservation is a run_quota row of kind "reserve" with
// weight 1, counted in the same SUM(weight) as runs, except that it
// counts however old it is (it is a standing hold until consumed or
// released, not a start inside the rolling window).
//
// Lifecycle:
//
//   - set to both (daily on): AcquireDailyReserve. No free slot =
//     ErrLimit, and the caller keeps the old mode.
//   - the daily summary starts: the reserve row becomes the run's
//     quota row (weight 1, created then), and a weight-0 reserve row
//     is left behind whose created_ms is when the next reservation
//     may be taken (one window later, when the consumed row leaves
//     the window). Until then the consumed row itself is the one
//     slot held, so the deduction stays exactly one.
//   - the daily summary fails (or makes no summary): the run's row
//     is refunded as any failed run's is, and the marker is pushed
//     to the next daily slot, so the refunded slot stays usable by
//     hand that day and is re-reserved for the next day.
//   - EnsureDailyReserve (the daily scheduler's tick) re-takes the
//     reservation once the marker's time has come and a slot is
//     free; while the cap is full it waits, retrying each tick.
//   - mode changed away from both, or daily turned off:
//     ReleaseDailyReserve deletes the row (hold or marker).

// txer is the write+read side of a transaction (store.Tx).
type txer interface {
	execer
	querier
}

// ReserveRunID is the run_quota row id of an account's daily both
// reservation (hold or marker). Account ids are 12 characters, so
// this fits run_id's VARCHAR(32).
func ReserveRunID(accountID string) string { return "reserve:" + accountID }

// reserveRow reads the account's reserve row inside q: weight (1 =
// hold, 0 = marker) and created_ms (the hold's start, or the
// marker's not-before time). ok=false when there is no row.
func reserveRow(ctx context.Context, q querier, accountID string) (weight int, createdMs int64, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT weight, created_ms FROM run_quota WHERE run_id=? AND kind=?`,
		ReserveRunID(accountID), QuotaReserve).Scan(&weight, &createdMs)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	return weight, createdMs, err == nil, err
}

// AcquireDailyReserve takes the daily both slot for the account at
// setting time. It reports whether it created the hold (false when
// one was already held). With no free slot in the window it returns
// a *LimitError and holds nothing; limit <= 0 means no cap, and the
// hold is still recorded so a later cap sees it.
func (s *Store) AcquireDailyReserve(ctx context.Context, accountID, ownerKey string, limit int) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// first statement writes (SQLite write lock before the reads)
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE created_ms < ? AND kind<>?`,
		Now()-quotaKeep.Milliseconds(), QuotaReserve); err != nil {
		return false, err
	}
	created, err := acquireReserve(ctx, tx, accountID, ownerKey, limit, Now())
	if err != nil {
		return false, err
	}
	return created, tx.Commit()
}

// acquireReserve is AcquireDailyReserve inside tx, as of nowMs.
func acquireReserve(ctx context.Context, tx txer, accountID, ownerKey string, limit int, nowMs int64) (bool, error) {
	w, _, ok, err := reserveRow(ctx, tx, accountID)
	if err != nil {
		return false, err
	}
	if ok && w > 0 {
		return false, nil // already held
	}
	if limit > 0 {
		used, err := quotaUsed(ctx, tx, ownerKey, nowMs-QuotaWindow.Milliseconds())
		if err != nil {
			return false, err
		}
		if used+1 > limit {
			next, err := quotaNextMs(ctx, tx, ownerKey, nowMs-QuotaWindow.Milliseconds(), used+1-limit)
			if err != nil {
				return false, err
			}
			return false, &LimitError{NextMs: next, Limit: limit}
		}
	}
	if ok { // a marker: turn it into the hold
		_, err = tx.ExecContext(ctx, `UPDATE run_quota SET owner_key=?, created_ms=?, counted=1, weight=1 WHERE run_id=?`,
			ownerKey, nowMs, ReserveRunID(accountID))
		return err == nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,1,?)`,
		ReserveRunID(accountID), ownerKey, nowMs, 1, QuotaReserve)
	return err == nil, err
}

// ReleaseDailyReserve drops the account's reservation (hold or
// marker): the mode left both, or the daily summary was turned off.
func (s *Store) ReleaseDailyReserve(ctx context.Context, accountID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id=? AND kind=?`,
		ReserveRunID(accountID), QuotaReserve)
	return err
}

// EnsureDailyReserve re-takes the reservation when its time has
// come (the marker left by a consumed or refunded daily both, or no
// row at all, as after an import). It reports whether a hold is in
// place. While the marker's time is still ahead, or the cap is
// full, it holds nothing and reports false without an error; the
// scheduler retries on its next tick.
func (s *Store) EnsureDailyReserve(ctx context.Context, accountID, ownerKey string, limit int, nowMs int64) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE created_ms < ? AND kind<>?`,
		nowMs-quotaKeep.Milliseconds(), QuotaReserve); err != nil {
		return false, err
	}
	w, createdMs, ok, err := reserveRow(ctx, tx, accountID)
	if err != nil {
		return false, err
	}
	if ok && w > 0 {
		return true, tx.Commit()
	}
	if ok && createdMs > nowMs {
		return false, tx.Commit() // not yet: the consumed/refunded slot is this day's
	}
	if _, err := acquireReserve(ctx, tx, accountID, ownerKey, limit, nowMs); err != nil {
		if errors.Is(err, ErrLimit) {
			return false, tx.Commit() // cap full for now; retry next tick
		}
		return false, err
	}
	return true, tx.Commit()
}

// DailyAccounts lists the accounts with the daily summary on, for
// the scheduler's reservation upkeep.
func (s *Store) DailyAccounts(ctx context.Context) ([]*Account, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE daily_hour IS NOT NULL ORDER BY id`)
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

// consumeReserve records a starting daily both run's quota inside
// tx: the held reservation becomes the run's row (weight 1), or a
// fresh row is inserted when no hold was in place (an imported
// setting, a cap that never freed: the daily summary still runs,
// one slot over the cap until the window moves). Either way a
// marker is left so the next reservation is taken one window
// later, not at once.
func consumeReserve(ctx context.Context, tx txer, r Run, nowMs int64) error {
	w, _, ok, err := reserveRow(ctx, tx, r.AccountID)
	if err != nil {
		return err
	}
	if ok && w > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE run_quota SET run_id=?, created_ms=?, counted=1, weight=1, kind=? WHERE run_id=?`,
			r.ID, nowMs, QuotaRun, ReserveRunID(r.AccountID)); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,1,?)`,
			r.ID, r.OwnerKey, nowMs, 1, QuotaRun); err != nil {
			return err
		}
	}
	return putReserveMarker(ctx, tx, r.AccountID, r.OwnerKey, nowMs+QuotaWindow.Milliseconds())
}

// putReserveMarker leaves (or moves) the weight-0 reserve row that
// says when the next reservation may be taken.
func putReserveMarker(ctx context.Context, x execer, accountID, ownerKey string, notBeforeMs int64) error {
	// the row may be a hold (a failure path that never consumed) or
	// a marker; either way it becomes the marker
	if _, _, ok, err := reserveRow(ctx, x.(querier), accountID); err != nil {
		return err
	} else if ok {
		_, err = x.ExecContext(ctx, `UPDATE run_quota SET owner_key=?, created_ms=?, counted=0, weight=0 WHERE run_id=? AND kind=?`,
			ownerKey, notBeforeMs, ReserveRunID(accountID), QuotaReserve)
		return err
	}
	_, err := x.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,0,?)`,
		ReserveRunID(accountID), ownerKey, notBeforeMs, 0, QuotaReserve)
	return err
}

// refundDailyBoth is called when a daily both run's slot is given
// back (it failed, or made no summary): the marker moves to the
// next daily slot, so the refunded slot is not re-reserved that
// day. Other runs are untouched.
func refundDailyBoth(ctx context.Context, x execer, runID string) error {
	var accountID, ownerKey, periodKind, target string
	err := x.(querier).QueryRowContext(ctx, `SELECT account_id, COALESCE(owner_key,''), COALESCE(period_kind,''), COALESCE(target,'') FROM runs WHERE id=?`, runID).
		Scan(&accountID, &ownerKey, &periodKind, &target)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if periodKind != PeriodDaily || target != TargetBoth {
		return nil
	}
	now := time.Now()
	notBefore := now.Add(QuotaWindow)
	var hour sql.NullInt64
	if err := x.(querier).QueryRowContext(ctx, `SELECT daily_hour FROM accounts WHERE id=?`, accountID).Scan(&hour); err == nil && hour.Valid {
		slot := time.Date(now.Year(), now.Month(), now.Day(), int(hour.Int64), 0, 0, 0, now.Location())
		if !slot.After(now) {
			slot = slot.AddDate(0, 0, 1)
		}
		notBefore = slot
	}
	return putReserveMarker(ctx, x, accountID, ownerKey, notBefore.UnixMilli())
}
