package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The daily reservation (docs/LTL_DESIGN.md §3, GROUP_DESIGN.md):
// a daily summary over home+local takes one extra slot of
// runs_per_day, and a group daily takes N-1 (the daily free slot
// covers one source). Those slots are reserved when the mode is
// set, so manual runs cannot use them up before the daily summary
// fires. The reservation is a run_quota row of kind "reserve"
// (unique row id per account / group, taken and released inside a
// transaction), counted in the same SUM(weight) as runs, except
// that it counts however old it is: quota's "day" is a rolling
// 24-hour window, and the hold is deliberately not part of it —
// it stands from setting until release, occupying its slots the
// whole time (2026-12-08).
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
func reserveRow(ctx context.Context, q querier, rowID string) (weight int, createdMs int64, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT weight, created_ms FROM run_quota WHERE run_id=? AND kind=?`,
		rowID, QuotaReserve).Scan(&weight, &createdMs)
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
	created, err := acquireReserve(ctx, tx, ReserveRunID(accountID), ownerKey, limit, 1, Now())
	if err != nil {
		return false, err
	}
	return created, tx.Commit()
}

// AcquireGroupReserve is AcquireDailyReserve for a group daily
// summary: weight N-1 slots on the owner account's cap, held
// under the group's reserve row. Re-acquiring with a different
// weight (the group grew or shrank) adjusts the hold: growing
// needs the extra slots free, shrinking always succeeds.
func (s *Store) AcquireGroupReserve(ctx context.Context, groupID, ownerKey string, limit, weight int) (bool, error) {
	if weight <= 0 {
		return false, s.ReleaseGroupReserve(ctx, groupID)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE created_ms < ? AND kind<>?`,
		Now()-quotaKeep.Milliseconds(), QuotaReserve); err != nil {
		return false, err
	}
	created, err := acquireReserve(ctx, tx, GroupReserveRunID(groupID), ownerKey, limit, weight, Now())
	if err != nil {
		return false, err
	}
	return created, tx.Commit()
}

// acquireReserve is AcquireDailyReserve inside tx, as of nowMs.
func acquireReserve(ctx context.Context, tx txer, rowID, ownerKey string, limit, weight int, nowMs int64) (bool, error) {
	w, _, ok, err := reserveRow(ctx, tx, rowID)
	if err != nil {
		return false, err
	}
	if ok && w >= weight {
		if w > weight { // the group shrank: give the difference back
			_, err = tx.ExecContext(ctx, `UPDATE run_quota SET owner_key=?, weight=? WHERE run_id=?`, ownerKey, weight, rowID)
			return false, err
		}
		// already held; keep the owner current (ownership may
		// have passed to another member)
		_, err = tx.ExecContext(ctx, `UPDATE run_quota SET owner_key=? WHERE run_id=? AND owner_key<>?`, ownerKey, rowID, ownerKey)
		return false, err
	}
	extra := weight - w // w is 0 for a marker or no row
	if limit > 0 {
		used, err := quotaUsed(ctx, tx, ownerKey, nowMs-QuotaWindow.Milliseconds())
		if err != nil {
			return false, err
		}
		if used+extra > limit {
			next, err := quotaNextMs(ctx, tx, ownerKey, nowMs-QuotaWindow.Milliseconds(), used+extra-limit)
			if err != nil {
				return false, err
			}
			return false, &LimitError{NextMs: next, Limit: limit}
		}
	}
	if ok { // a marker (or a smaller hold): turn it into the hold
		_, err = tx.ExecContext(ctx, `UPDATE run_quota SET owner_key=?, created_ms=?, counted=1, weight=? WHERE run_id=?`,
			ownerKey, nowMs, weight, rowID)
		return err == nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,?,?)`,
		rowID, ownerKey, nowMs, 1, weight, QuotaReserve)
	return err == nil, err
}

// ReleaseDailyReserve drops the account's reservation (hold or
// marker): the mode left both, or the daily summary was turned off.
func (s *Store) ReleaseDailyReserve(ctx context.Context, accountID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id=? AND kind=?`,
		ReserveRunID(accountID), QuotaReserve)
	return err
}

// ReleaseGroupReserve drops a group's daily reservation.
func (s *Store) ReleaseGroupReserve(ctx context.Context, groupID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id=? AND kind=?`,
		GroupReserveRunID(groupID), QuotaReserve)
	return err
}

// EnsureDailyReserve re-takes the reservation when its time has
// come (the marker left by a consumed or refunded daily both, or no
// row at all, as after an import). It reports whether a hold is in
// place. While the marker's time is still ahead, or the cap is
// full, it holds nothing and reports false without an error; the
// scheduler retries on its next tick.
func (s *Store) EnsureDailyReserve(ctx context.Context, accountID, ownerKey string, limit int, nowMs int64) (bool, error) {
	return s.ensureReserve(ctx, ReserveRunID(accountID), ownerKey, limit, 1, nowMs)
}

// EnsureGroupReserve is EnsureDailyReserve for a group: it also
// adjusts the hold's weight to the current member count.
func (s *Store) EnsureGroupReserve(ctx context.Context, groupID, ownerKey string, limit, weight int, nowMs int64) (bool, error) {
	if weight <= 0 {
		return false, s.ReleaseGroupReserve(ctx, groupID)
	}
	return s.ensureReserve(ctx, GroupReserveRunID(groupID), ownerKey, limit, weight, nowMs)
}

func (s *Store) ensureReserve(ctx context.Context, rowID, ownerKey string, limit, weight int, nowMs int64) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_quota WHERE created_ms < ? AND kind<>?`,
		nowMs-quotaKeep.Milliseconds(), QuotaReserve); err != nil {
		return false, err
	}
	w, createdMs, ok, err := reserveRow(ctx, tx, rowID)
	if err != nil {
		return false, err
	}
	if ok && w >= weight {
		// held; shrink / re-owner if the group changed
		if _, err := acquireReserve(ctx, tx, rowID, ownerKey, limit, weight, nowMs); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if ok && w == 0 && createdMs > nowMs {
		return false, tx.Commit() // not yet: the consumed/refunded slot is this day's
	}
	if _, err := acquireReserve(ctx, tx, rowID, ownerKey, limit, weight, nowMs); err != nil {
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

// consumeReserve records a starting daily run's extra quota
// inside tx (both: weight 1 under the account's reserve row;
// group: weight N-1 under the group's): the held reservation
// becomes the run's row, or a fresh row is inserted when no
// hold was in place (an imported setting, a cap that never
// freed: the daily summary still runs, over the cap until the
// window moves). Either way a marker is left so the next
// reservation is taken one window later, not at once. The
// marker's expiry is that not-before time; after it, the
// scheduler's ensure re-takes the hold.
func consumeReserve(ctx context.Context, tx txer, r Run, nowMs int64) error {
	rowID := ReserveRunID(r.AccountID)
	if r.Target == TargetGroup {
		rowID = GroupReserveRunID(r.GroupID)
	}
	weight := r.weight()
	w, _, ok, err := reserveRow(ctx, tx, rowID)
	if err != nil {
		return err
	}
	if ok && w > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE run_quota SET run_id=?, owner_key=?, created_ms=?, counted=1, weight=?, kind=? WHERE run_id=?`,
			r.ID, r.OwnerKey, nowMs, weight, QuotaRun, rowID); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,?,?)`,
			r.ID, r.OwnerKey, nowMs, 1, weight, QuotaRun); err != nil {
			return err
		}
	}
	return putReserveMarker(ctx, tx, rowID, r.OwnerKey, nowMs+QuotaWindow.Milliseconds())
}

// putReserveMarker leaves (or moves) the weight-0 reserve row that
// says when the next reservation may be taken.
func putReserveMarker(ctx context.Context, x execer, rowID, ownerKey string, notBeforeMs int64) error {
	// the row may be a hold (a failure path that never consumed) or
	// a marker; either way it becomes the marker
	if _, _, ok, err := reserveRow(ctx, x.(querier), rowID); err != nil {
		return err
	} else if ok {
		_, err = x.ExecContext(ctx, `UPDATE run_quota SET owner_key=?, created_ms=?, counted=0, weight=0 WHERE run_id=? AND kind=?`,
			ownerKey, notBeforeMs, rowID, QuotaReserve)
		return err
	}
	_, err := x.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES(?,?,?,?,0,?)`,
		rowID, ownerKey, notBeforeMs, 0, QuotaReserve)
	return err
}

// refundDailyBoth is called when a daily run's extra slots are
// given back (it failed, or made no summary): the marker moves
// to the next daily slot, so the refunded slots are not
// re-reserved that day and stay usable by hand. Other runs are
// untouched.
func refundDailyBoth(ctx context.Context, x execer, runID string) error {
	var accountID, ownerKey, periodKind, target, groupID string
	err := x.(querier).QueryRowContext(ctx, `SELECT account_id, COALESCE(owner_key,''), COALESCE(period_kind,''), COALESCE(target,''), COALESCE(group_id,'') FROM runs WHERE id=?`, runID).
		Scan(&accountID, &ownerKey, &periodKind, &target, &groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if periodKind != PeriodDaily || (target != TargetBoth && target != TargetGroup) {
		return nil
	}
	rowID := ReserveRunID(accountID)
	hourQuery, hourArg := `SELECT daily_hour FROM accounts WHERE id=?`, accountID
	if target == TargetGroup {
		rowID = GroupReserveRunID(groupID)
		hourQuery, hourArg = "SELECT daily_hour FROM `groups` WHERE id=?", groupID
	}
	now := time.Now()
	notBefore := now.Add(QuotaWindow)
	var hour sql.NullInt64
	if err := x.(querier).QueryRowContext(ctx, hourQuery, hourArg).Scan(&hour); err == nil && hour.Valid {
		slot := time.Date(now.Year(), now.Month(), now.Day(), int(hour.Int64), 0, 0, 0, now.Location())
		if !slot.After(now) {
			slot = slot.AddDate(0, 0, 1)
		}
		notBefore = slot
	}
	return putReserveMarker(ctx, x, rowID, ownerKey, notBefore.UnixMilli())
}
