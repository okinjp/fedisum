package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// DailyHeader heads the daily summary's DM (or notification).
const DailyHeader = "毎日のまとめ"

// ScheduleDaily starts the daily summaries due in now's hour (server local
// time): the accounts whose daily_hour is that hour and that have not had
// one started since the hour began. A user with a run still going is
// tried again on the next call within the hour; when the hour passes
// first, that day is skipped. Arrival within the hour is not promised: the
// run waits for the LLM's rate limits like any other. allowed says whether
// the account's server is still in allowed_hosts (nil = all). It returns
// how many runs it queued. Nothing starts while the server is frozen.
func ScheduleDaily(ctx context.Context, st *store.Store, now time.Time, allowed func(host string) bool, log *slog.Logger) (int, error) {
	if frozen, err := st.Maintenance(ctx); err != nil || frozen {
		return 0, err // fedisum freeze: the server taking over starts them
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, now.Location())
	due, err := st.DueDaily(ctx, now.Hour(), slot.UnixMilli())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range due {
		if allowed != nil && !allowed(a.Host) {
			if err := st.MarkDaily(ctx, a.ID, now.UnixMilli()); err != nil {
				return n, err
			}
			continue
		}
		_, created, err := StartDaily(ctx, st, a, now.UnixMilli())
		if errors.Is(err, store.ErrFrozen) {
			return n, nil // frozen meanwhile: the server taking over starts the rest
		}
		if err != nil {
			if log != nil {
				log.Error("daily: start", "account", a.ID, "err", err)
			}
			continue
		}
		if !created {
			continue // a run is still going: try again later this hour
		}
		if err := st.MarkDaily(ctx, a.ID, now.UnixMilli()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
