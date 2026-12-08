package store

import (
	"context"
	"database/sql"
	"errors"
)

// Groups (docs/GROUP_DESIGN.md): one person's several accounts,
// linked by proving ownership of each (the web layer's linking
// login), summarized together as one run over each member's
// chosen timelines (group_members.target: home / local / both,
// so accounts on different servers can each bring their local
// timeline). The tables arrived with schema version 5; this file
// is their first use.
//
//   - one account belongs to at most one group (UNIQUE on
//     group_members.account_id), which keeps "the daily summary
//     fires on the group side only" decidable;
//   - the group has one owner account (主アカウント): the bot DM
//     goes there, and its settings are the fallback for the
//     group's own;
//   - there is no cap on the member count. The costs that grow
//     with it (serial fetching, LLM volume, mention and mute
//     lists) are the design's accepted trade
//     (docs/COMMON_COMPONENTS_DESIGN.md §4); a cap could be
//     added later as a config key that only stops new joins.
//
// Leaving is not unregistering: the account and its own summaries
// stay, the group's summaries stay with the group (a former
// member no longer sees them), and when the owner leaves, the
// longest-standing remaining member becomes the owner. The last
// member leaving dissolves the group.

// ErrInGroup: the account already belongs to a group.
var ErrInGroup = errors.New("account already in a group")

// ErrGroupFull: the group is at the configured member cap; the
// group itself keeps working, only the join is refused.
var ErrGroupFull = errors.New("group is full")

// Group is one row of `groups`.
type Group struct {
	ID             string
	OwnerAccountID string
	// DailyHour / DailyLastMs: the group daily summary's hour
	// (NULL = off) and when it last started.
	DailyHour   sql.NullInt64
	DailyLastMs sql.NullInt64
	// LastUntilMs is the group run's own "since the previous
	// summary" mark; the members' individual marks never move
	// for a group run.
	LastUntilMs  sql.NullInt64
	SettingsJSON string
	CreatedMs    int64
}

const groupCols = `id,owner_account_id,daily_hour,daily_last_ms,last_until_ms,settings_json,created_ms`

func scanGroup(sc interface{ Scan(...any) error }) (*Group, error) {
	var g Group
	err := sc.Scan(&g.ID, &g.OwnerAccountID, &g.DailyHour, &g.DailyLastMs, &g.LastUntilMs, &g.SettingsJSON, &g.CreatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// GroupMember is one member account of a group, with when it
// joined and which of its timelines the group summary reads
// (Target: "htl" / "ltl" / "both", default "htl").
type GroupMember struct {
	Account  *Account
	JoinedMs int64
	Target   string
}

// GroupOf returns the group the account belongs to and its
// members (owner first, then by joining time), or ErrNotFound
// when the account is in no group.
func (s *Store) GroupOf(ctx context.Context, accountID string) (*Group, []GroupMember, error) {
	g, err := scanGroup(s.DB.QueryRowContext(ctx,
		"SELECT "+groupCols+" FROM `groups` g JOIN group_members m ON m.group_id=g.id WHERE m.account_id=?", accountID))
	if err != nil {
		return nil, nil, err
	}
	members, err := s.GroupMembers(ctx, g.ID)
	return g, members, err
}

// GetGroup returns one group by id.
func (s *Store) GetGroup(ctx context.Context, id string) (*Group, error) {
	return scanGroup(s.DB.QueryRowContext(ctx, "SELECT "+groupCols+" FROM `groups` WHERE id=?", id))
}

// GroupMembers lists a group's member accounts, owner first, then
// by joining time.
func (s *Store) GroupMembers(ctx context.Context, groupID string) ([]GroupMember, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT `+accountColsPrefixed()+`, m.joined_ms, m.target FROM group_members m JOIN accounts a ON a.id=m.account_id
		 JOIN `+"`groups`"+` g ON g.id=m.group_id WHERE m.group_id=?
		 ORDER BY (a.id=g.owner_account_id) DESC, m.joined_ms, a.id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupMember
	for rows.Next() {
		var a Account
		var joined int64
		var target string
		if err := rows.Scan(&a.ID, &a.Host, &a.RemoteUserID, &a.Username, &a.TokenEnc, &a.SettingsJSON,
			&a.LastUntilMs, &a.DailyHour, &a.DailyLastMs, &a.API, &joined, &target); err != nil {
			return nil, err
		}
		out = append(out, GroupMember{Account: &a, JoinedMs: joined, Target: NormalizeMemberTarget(target)})
	}
	return out, rows.Err()
}

// accountColsPrefixed is accountCols with the a. prefix, for joins.
func accountColsPrefixed() string {
	return "a.id,a.host,a.remote_user_id,a.username,a.token_enc,a.settings_json,a.last_until_ms,a.daily_hour,a.daily_last_ms,a.api"
}

// InGroup reports whether the account belongs to any group.
func (s *Store) InGroup(ctx context.Context, accountID string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_members WHERE account_id=?`, accountID).Scan(&n)
	return n > 0, err
}

// SameGroup reports whether two accounts belong to the same group
// (the instant-switch rule: linked accounts switch without
// authorization again).
func (s *Store) SameGroup(ctx context.Context, a, b string) (bool, error) {
	if a == b {
		return false, nil
	}
	var n int
	err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_members x JOIN group_members y ON y.group_id=x.group_id
		 WHERE x.account_id=? AND y.account_id=?`, a, b).Scan(&n)
	return n > 0, err
}

// CreateGroup makes a group owned by ownerID, with the owner as
// its first member. ErrInGroup when the owner already belongs to
// a group.
func (s *Store) CreateGroup(ctx context.Context, id, ownerID string) (*Group, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := createGroupTx(ctx, tx, id, ownerID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetGroup(ctx, id)
}

func createGroupTx(ctx context.Context, tx txer, id, ownerID string) error {
	// first statement writes (SQLite write lock before the reads)
	now := Now()
	if _, err := tx.ExecContext(ctx, "INSERT INTO `groups`(id,owner_account_id,settings_json,created_ms) VALUES(?,?,?,?)",
		id, ownerID, "{}", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO group_members(group_id,account_id,joined_ms) VALUES(?,?,?)`,
		id, ownerID, now); err != nil {
		if isUniqueViolation(err) {
			return ErrInGroup
		}
		return err
	}
	return nil
}

// JoinGroup adds an account to a group. ErrInGroup when the
// account already belongs to a group (this one included),
// ErrNotFound when the group or the account does not exist. The
// caller has proved the account is the same person's (the
// linking login); this only records it.
func (s *Store) JoinGroup(ctx context.Context, groupID, accountID string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := joinGroupTx(ctx, tx, groupID, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

func joinGroupTx(ctx context.Context, tx txer, groupID, accountID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM `groups` WHERE id=?", groupID).Scan(&n); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE id=?`, accountID).Scan(&n); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO group_members(group_id,account_id,joined_ms) VALUES(?,?,?)`,
		groupID, accountID, Now()); err != nil {
		if isUniqueViolation(err) {
			return ErrInGroup
		}
		return err
	}
	return nil
}

// LinkAccount records a proved-ownership link: otherID joins
// initiatorID's group, creating the group (initiator as owner)
// when the initiator is in none. It returns the group. When the
// initiator is already in a group, otherID joins that one;
// ErrInGroup when otherID already belongs to a group. Linking
// the initiator to itself is ErrInGroup too (already a member).
// maxMembers <= 0 means no cap (config group_max_members).
func (s *Store) LinkAccount(ctx context.Context, newGroupID, initiatorID, otherID string, maxMembers int) (*Group, error) {
	if initiatorID == otherID {
		return nil, ErrInGroup
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var groupID string
	err = tx.QueryRowContext(ctx, `SELECT group_id FROM group_members WHERE account_id=?`, initiatorID).Scan(&groupID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := createGroupTx(ctx, tx, newGroupID, initiatorID); err != nil {
			return nil, err
		}
		groupID = newGroupID
	case err != nil:
		return nil, err
	}
	if maxMembers > 0 {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_members WHERE group_id=?`, groupID).Scan(&n); err != nil {
			return nil, err
		}
		if n >= maxMembers {
			return nil, ErrGroupFull
		}
	}
	if err := joinGroupTx(ctx, tx, groupID, otherID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetGroup(ctx, groupID)
}

// LeaveGroup removes the account from its group. The owner
// leaving hands ownership to the longest-standing remaining
// member; the last member leaving dissolves the group (its
// summaries go with it: they belong to the group). ErrNotFound
// when the account is in no group.
func (s *Store) LeaveGroup(ctx context.Context, accountID string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := leaveGroupTx(ctx, tx, accountID, false); err != nil {
		return err
	}
	return tx.Commit()
}

// leaveGroupTx is LeaveGroup inside tx. dissolving runs (the
// account itself is being deleted) skip deleting the group's
// summaries here: DeleteAccount reassigns or deletes them.
func leaveGroupTx(ctx context.Context, tx txer, accountID string, deleting bool) error {
	var groupID, ownerID string
	err := tx.QueryRowContext(ctx,
		"SELECT m.group_id, g.owner_account_id FROM group_members m JOIN `groups` g ON g.id=m.group_id WHERE m.account_id=?",
		accountID).Scan(&groupID, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_members WHERE group_id=? AND account_id=?`, groupID, accountID); err != nil {
		return err
	}
	var next string
	err = tx.QueryRowContext(ctx,
		`SELECT account_id FROM group_members WHERE group_id=? ORDER BY joined_ms, account_id LIMIT 1`, groupID).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		// the last member left: the group and its summaries go
		if !deleting {
			if err := deleteGroupRuns(ctx, tx, groupID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM `groups` WHERE id=?", groupID); err != nil {
			return err
		}
		// the group daily reservation goes with the group
		_, err = tx.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id=? AND kind=?`,
			GroupReserveRunID(groupID), QuotaReserve)
		return err
	}
	if err != nil {
		return err
	}
	if ownerID == accountID {
		// ownership passes to the longest-standing member; the
		// group's runs follow it (their account_id is the owner)
		if _, err := tx.ExecContext(ctx, "UPDATE `groups` SET owner_account_id=? WHERE id=?", next, groupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET account_id=? WHERE group_id=?`, next, groupID); err != nil {
			return err
		}
	}
	return nil
}

// deleteGroupRuns deletes a dissolved group's runs with their
// intermediate rows.
func deleteGroupRuns(ctx context.Context, x execer, groupID string) error {
	for _, q := range []string{
		`DELETE FROM run_notes WHERE run_id IN (SELECT id FROM runs WHERE group_id=?)`,
		`DELETE FROM run_chunks WHERE run_id IN (SELECT id FROM runs WHERE group_id=?)`,
		`DELETE FROM run_sources WHERE run_id IN (SELECT id FROM runs WHERE group_id=?)`,
		`DELETE FROM runs WHERE group_id=?`,
	} {
		if _, err := x.ExecContext(ctx, q, groupID); err != nil {
			return err
		}
	}
	return nil
}

// SetGroupMemberTarget records which of a member's timelines
// the group summary reads ("htl" / "ltl" / "both"; anything
// else is stored as "htl"). ErrNotFound when the account is not
// a member of the group.
func (s *Store) SetGroupMemberTarget(ctx context.Context, groupID, accountID, target string) error {
	// existence first: a same-value UPDATE reports 0 rows on
	// MySQL without clientFoundRows, which must not read as
	// "not a member"
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_members WHERE group_id=? AND account_id=?`,
		groupID, accountID).Scan(&n); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE group_members SET target=? WHERE group_id=? AND account_id=?`,
		NormalizeMemberTarget(target), groupID, accountID)
	return err
}

// SetGroupSettingsJSON replaces the group's settings blob (the
// web layer owns its shape, like accounts.settings_json).
func (s *Store) SetGroupSettingsJSON(ctx context.Context, groupID, settings string) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE `groups` SET settings_json=? WHERE id=?", settings, groupID)
	return err
}

// SetGroupLastUntil moves the group's "previous summary" end to
// ms; it never moves it back.
func (s *Store) SetGroupLastUntil(ctx context.Context, groupID string, ms int64) error {
	_, err := s.DB.ExecContext(ctx,
		"UPDATE `groups` SET last_until_ms=? WHERE id=? AND (last_until_ms IS NULL OR last_until_ms < ?)", ms, groupID, ms)
	return err
}

// GroupReserveRunID is the run_quota row id of a group's daily
// reservation (reserve.go, group daily). Group ids are 12
// characters, so this fits run_id's VARCHAR(32).
func GroupReserveRunID(groupID string) string { return "greserve:" + groupID }

// IsGroupMember reports whether accountID is in group groupID.
func (s *Store) IsGroupMember(ctx context.Context, groupID, accountID string) bool {
	var n int
	err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_members WHERE group_id=? AND account_id=?`, groupID, accountID).Scan(&n)
	return err == nil && n > 0
}

// SetGroupDailyHour sets the group daily summary's hour (-1 = off).
func (s *Store) SetGroupDailyHour(ctx context.Context, groupID string, hour int) error {
	var v any
	if hour >= 0 {
		v = hour
	}
	_, err := s.DB.ExecContext(ctx, "UPDATE `groups` SET daily_hour=? WHERE id=?", v, groupID)
	return err
}

// MarkGroupDaily records when the group's daily summary last started.
func (s *Store) MarkGroupDaily(ctx context.Context, groupID string, ms int64) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE `groups` SET daily_last_ms=? WHERE id=?", ms, groupID)
	return err
}

// DailyGroups lists the groups with the daily summary on, for the
// scheduler's reservation upkeep.
func (s *Store) DailyGroups(ctx context.Context) ([]*Group, error) {
	return s.queryGroups(ctx, "SELECT "+groupCols+" FROM `groups` WHERE daily_hour IS NOT NULL ORDER BY id")
}

// DueGroupDaily lists the groups whose daily hour is hour and
// that have not had one started since the slot began.
func (s *Store) DueGroupDaily(ctx context.Context, hour int, slotStartMs int64) ([]*Group, error) {
	return s.queryGroups(ctx, "SELECT "+groupCols+" FROM `groups` WHERE daily_hour=? AND (daily_last_ms IS NULL OR daily_last_ms < ?) ORDER BY id", hour, slotStartMs)
}

func (s *Store) queryGroups(ctx context.Context, q string, args ...any) ([]*Group, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Group
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
