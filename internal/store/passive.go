package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// PassiveUser is a requester who used Bot mode without registering. No token
// is stored: passive runs read only what the bot account can see on its own
// server. The row exists so runs have an owner (daily limit, page gating).
type PassiveUser struct {
	ID             string
	Host           string // the requester's home server
	Username       string
	BotUserID      string        // the requester's id on the bot's server
	FollowingCount sql.NullInt64 // followingCount as the bot's server reports it
}

// UpsertPassiveUser returns the passive user for p.BotUserID, creating it (with
// p.ID) if needed and refreshing username / host / following count.
func (s *Store) UpsertPassiveUser(ctx context.Context, p PassiveUser) (*PassiveUser, error) {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM passive_users WHERE bot_user_id=?`, p.BotUserID).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO passive_users(id,host,username,bot_user_id,following_count,created_ms) VALUES(?,?,?,?,?,?)`,
			p.ID, p.Host, p.Username, p.BotUserID, p.FollowingCount, Now()); err != nil {
			return nil, err
		}
		id = p.ID
	case err != nil:
		return nil, err
	default:
		if _, err := s.DB.ExecContext(ctx, `UPDATE passive_users SET host=?, username=?, following_count=? WHERE id=?`,
			p.Host, p.Username, p.FollowingCount, id); err != nil {
			return nil, err
		}
	}
	return s.GetPassiveUser(ctx, id)
}

func (s *Store) GetPassiveUser(ctx context.Context, id string) (*PassiveUser, error) {
	var p PassiveUser
	err := s.DB.QueryRowContext(ctx, `SELECT id,host,username,bot_user_id,following_count FROM passive_users WHERE id=?`, id).
		Scan(&p.ID, &p.Host, &p.Username, &p.BotUserID, &p.FollowingCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// DeletePassiveUser removes a passive requester (by their id on the bot's
// server) and all their runs, results and intermediate data, unfinished
// runs included (see DeleteAccount). It reports whether anything was deleted.
func (s *Store) DeletePassiveUser(ctx context.Context, botUserID string) (bool, error) {
	return s.deletePassive(ctx, `SELECT id FROM passive_users WHERE bot_user_id=?`, botUserID)
}

// DeletePassiveUserByAcct is DeletePassiveUser by the requester's home
// server and username (case-insensitive), for unregistering on the web.
func (s *Store) DeletePassiveUserByAcct(ctx context.Context, host, username string) (bool, error) {
	return s.deletePassive(ctx, `SELECT id FROM passive_users WHERE host=? AND LOWER(username)=LOWER(?)`, strings.ToLower(host), username)
}

func (s *Store) deletePassive(ctx context.Context, q string, args ...any) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// write first: SQLite takes its write lock before the read below
	if _, err := tx.ExecContext(ctx, `DELETE FROM passive_users WHERE 1=0`); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, id := range ids {
		if err := deleteRunsOf(ctx, tx, id); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM passive_users WHERE id=?`, id); err != nil {
			return false, err
		}
	}
	return len(ids) > 0, tx.Commit()
}

// ---- per-followee progress of a passive run ----

// Followee states.
const (
	FolloweePending = "pending"
	FolloweeDone    = "done"
	FolloweeError   = "error" // users/notes refused (suspended, deleted ...)
)

type Followee struct {
	UserID  string
	Acct    string // "@user" (bot's server) or "@user@host"
	IsLocal bool   // on the bot's server
	Skip    sql.NullString
	State   string
	Cursor  sql.NullString
	Notes   int
	// FrontierMs is the timeline time of the last note read from this
	// followee (NULL until their first page is read). Later pages hold only
	// older notes, so it bounds what reading them can still add.
	FrontierMs sql.NullInt64
}

// PutFollowees records followees; rows that already exist are left as they
// are, so re-running a following page after a crash is harmless.
func (s *Store) PutFollowees(ctx context.Context, runID string, fs []Followee) error {
	_, _, err := s.PutFolloweesUpTo(ctx, runID, fs, 0)
	return err
}

// PutFolloweesUpTo is PutFollowees that stops once the run has max followees
// (0 = no cap). Followees already stored do not count as new, so a page read
// twice (a step re-run after a crash) neither duplicates rows nor fills the
// cap early. It returns the run's followee count and whether the cap was
// reached.
func (s *Store) PutFolloweesUpTo(ctx context.Context, runID string, fs []Followee, max int) (int, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	if err := s.runAlive(ctx, tx, runID); err != nil {
		return 0, false, err
	}
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_followees WHERE run_id=?`, runID).Scan(&total); err != nil {
		return 0, false, err
	}
	full := max > 0 && total >= max
	for _, f := range fs {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_followees WHERE run_id=? AND user_id=?`, runID, f.UserID).Scan(&n); err != nil {
			return 0, false, err
		}
		if n > 0 {
			continue
		}
		if max > 0 && total >= max {
			full = true
			break
		}
		local := 0
		if f.IsLocal {
			local = 1
		}
		state := FolloweePending
		if f.Skip.Valid {
			state = FolloweeDone
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_followees(run_id,user_id,acct,is_local,skip,state,notes) VALUES(?,?,?,?,?,?,0)`,
			runID, f.UserID, f.Acct, local, f.Skip, state); err != nil {
			return 0, false, err
		}
		total++
	}
	if max > 0 && total >= max {
		full = true
	}
	return total, full, tx.Commit()
}

// NextFollowee returns the next followee to read a page from: first every
// followee whose first page is unread, then (a k-way merge over the
// followees' newest-first streams) the pending followee whose frontier is the
// newest, i.e. whose next page can hold the newest notes not yet read.
func (s *Store) NextFollowee(ctx context.Context, runID string) (*Followee, error) {
	var f Followee
	var local int
	err := s.DB.QueryRowContext(ctx, `SELECT user_id,acct,is_local,skip,state,`+"`cursor`"+`,notes,frontier_ms FROM run_followees
	  WHERE run_id=? AND state='pending'
	  ORDER BY CASE WHEN frontier_ms IS NULL THEN 0 ELSE 1 END, frontier_ms DESC, user_id LIMIT 1`, runID).
		Scan(&f.UserID, &f.Acct, &local, &f.Skip, &f.State, &f.Cursor, &f.Notes, &f.FrontierMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.IsLocal = local == 1
	return &f, nil
}

// UpdateFollowee saves a followee's paging progress. frontierMs (nil = leave
// as is) is the timeline time of the last note read.
func (s *Store) UpdateFollowee(ctx context.Context, runID, userID, state string, cursor *string, frontierMs *int64, addNotes int) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE run_followees SET state=?, `+"`cursor`"+`=?, frontier_ms=COALESCE(?, frontier_ms), notes=notes+? WHERE run_id=? AND user_id=?`,
		state, cursor, frontierMs, addNotes, runID, userID)
	return err
}

// CloseFollowees marks every followee still pending after their first page
// as done: the run stopped paging because nothing they still have can be
// among the newest notes kept.
func (s *Store) CloseFollowees(ctx context.Context, runID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE run_followees SET state='done' WHERE run_id=? AND state='pending' AND frontier_ms IS NOT NULL`, runID)
	return err
}

// FolloweeStats summarizes a run's followees for the coverage report.
type FolloweeStats struct {
	Total, Local, Remote, Fetched, Skipped, Errors int
}

func (s *Store) FolloweeStats(ctx context.Context, runID string) (FolloweeStats, error) {
	var st FolloweeStats
	rows, err := s.DB.QueryContext(ctx, `SELECT is_local, skip, state FROM run_followees WHERE run_id=?`, runID)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var local int
		var skip sql.NullString
		var state string
		if err := rows.Scan(&local, &skip, &state); err != nil {
			return st, err
		}
		st.Total++
		if local == 1 {
			st.Local++
		} else {
			st.Remote++
		}
		switch {
		case skip.Valid:
			st.Skipped++
		case state == FolloweeError:
			st.Errors++
		case state == FolloweeDone:
			st.Fetched++
		}
	}
	return st, rows.Err()
}
