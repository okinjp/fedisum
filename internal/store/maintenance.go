package store

import (
	"context"
	"strconv"
	"time"
)

// Maintenance (freeze, spec §22.2): while the bot_state key MaintenanceKey
// exists, workers claim no run, the bot reads no mentions, daily summaries
// are not started and the web answers changes with 503, so an export taken
// then is the final state of this server. The value is when it was set
// (Unix ms). It is per server: export leaves it behind.

// notFrozen is appended to a claim's WHERE: the flag is checked in the same
// statement that takes the lease, so no claim slips in after a freeze.
const notFrozen = ` AND NOT EXISTS (SELECT 1 FROM bot_state WHERE k='` + MaintenanceKey + `')`

// SetMaintenance sets (on) or clears the freeze flag.
func (s *Store) SetMaintenance(ctx context.Context, on bool) error {
	if !on {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM bot_state WHERE k=?`, MaintenanceKey)
		return err
	}
	_, err := s.DB.ExecContext(ctx, s.Dialect.Upsert("bot_state", []string{"k", "v"}, []string{"k"}), MaintenanceKey, strconv.FormatInt(Now(), 10))
	return err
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
