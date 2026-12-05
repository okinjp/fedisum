package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"
)

// Maintenance (freeze, spec §22.2): while the bot_state key MaintenanceKey
// exists, workers claim no run, the bot reads no mentions, daily summaries
// are not started and the web answers changes with 503, so an export taken
// then is the final state of this server. The value is when it was set
// (Unix ms). It is per server: export leaves it behind, as it does the
// administrator's message (MaintenanceMessageKey).

// notFrozenCond holds while the server is not frozen. Statements that claim
// work or create it check it themselves (in their WHERE, or as the
// condition of an INSERT ... SELECT), so nothing slips in between a
// caller's own check of the flag and its write.
const notFrozenCond = `NOT EXISTS (SELECT 1 FROM bot_state WHERE k='` + MaintenanceKey + `')`

// notFrozen is notFrozenCond to append to a WHERE.
const notFrozen = ` AND ` + notFrozenCond

// ErrFrozen is returned when a run would be created while the server is
// frozen.
var ErrFrozen = errors.New("store: the server is frozen for maintenance")

// MaxMaintenanceMessage is the longest administrator's message, in
// characters (runes).
const MaxMaintenanceMessage = 200

// SetMaintenance sets (on) or clears the freeze flag. Setting it again
// keeps the time it was first set. Clearing it also deletes the
// administrator's message.
func (s *Store) SetMaintenance(ctx context.Context, on bool) error {
	if !on {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM bot_state WHERE k IN (?,?)`, MaintenanceKey, MaintenanceMessageKey)
		return err
	}
	_, err := s.DB.ExecContext(ctx, s.Dialect.Upsert("bot_state", []string{"k", "v"}, []string{"k"}), MaintenanceKey, strconv.FormatInt(Now(), 10))
	return err
}

// CheckMaintenanceMessage validates an administrator's message: valid
// UTF-8 of at most MaxMaintenanceMessage characters.
func CheckMaintenanceMessage(msg string) error {
	if !utf8.ValidString(msg) {
		return errors.New("maintenance message: not valid UTF-8")
	}
	if n := utf8.RuneCountInString(msg); n > MaxMaintenanceMessage {
		return fmt.Errorf("maintenance message: %d characters, at most %d", n, MaxMaintenanceMessage)
	}
	return nil
}

// SetMaintenanceMessage stores the administrator's message shown with the
// maintenance banner; "" deletes it.
func (s *Store) SetMaintenanceMessage(ctx context.Context, msg string) error {
	if err := CheckMaintenanceMessage(msg); err != nil {
		return err
	}
	if msg == "" {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM bot_state WHERE k=?`, MaintenanceMessageKey)
		return err
	}
	return s.SetKV(ctx, MaintenanceMessageKey, msg)
}

// MaintenanceState is the freeze flag as the web shows it.
type MaintenanceState struct {
	On      bool
	SinceMs int64  // when the flag was set (Unix ms)
	Message string // the administrator's message, "" if none
}

// MaintenanceInfo reads the flag and the administrator's message.
func (s *Store) MaintenanceInfo(ctx context.Context) (MaintenanceState, error) {
	var m MaintenanceState
	rows, err := s.DB.QueryContext(ctx, `SELECT k, v FROM bot_state WHERE k IN (?,?)`, MaintenanceKey, MaintenanceMessageKey)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return m, err
		}
		if k == MaintenanceKey {
			m.On = true
			m.SinceMs, _ = strconv.ParseInt(v, 10, 64)
		} else {
			m.Message = v
		}
	}
	if err := rows.Err(); err != nil {
		return m, err
	}
	if !m.On {
		m.Message = "" // a message is only shown while frozen
	}
	return m, nil
}

// Maintenance reports whether the server is frozen.
func (s *Store) Maintenance(ctx context.Context) (bool, error) {
	v, err := s.GetKV(ctx, MaintenanceKey)
	return v != "", err
}

// Busy counts the work in progress: run steps whose lease has not expired
// and mentions being handled. freeze waits for both to reach 0.
func (s *Store) Busy(ctx context.Context) (runs, mentions int, err error) {
	now := Now()
	if err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE lease_until >= ? AND state NOT IN ('done','failed')`, now).Scan(&runs); err != nil {
		return
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM bot_seen WHERE done=0 AND lease_ms >= ?`, now).Scan(&mentions)
	return
}

// WaitIdle polls Busy every interval until nothing is in progress or max
// has passed; it returns what was still busy at the end.
func (s *Store) WaitIdle(ctx context.Context, max, interval time.Duration) (runs, mentions int, err error) {
	deadline := time.Now().Add(max)
	for {
		runs, mentions, err = s.Busy(ctx)
		if err != nil || runs+mentions == 0 || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return runs, mentions, ctx.Err()
		case <-time.After(min(interval, time.Until(deadline))):
		}
	}
}
