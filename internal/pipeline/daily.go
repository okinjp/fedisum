package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/okinjp/fedisum/internal/store"
)

// DailyHeader heads the daily summary's DM (or notification).
const DailyHeader = "毎日のまとめ"

// DailyRemedyHeader heads the DM of a daily summary re-sent by the
// redaily remedy, so the reader can tell it is a re-send.
const DailyRemedyHeader = "毎日のまとめ（再送）"

// DailyTargetOf is the account's daily summary target
// (settings_json daily_target: "htl" / "ltl" / "both", default htl).
func DailyTargetOf(a *store.Account) string {
	if a == nil {
		return store.TargetHTL
	}
	var st struct {
		DailyTarget string `json:"daily_target"`
	}
	_ = json.Unmarshal([]byte(a.SettingsJSON), &st)
	switch st.DailyTarget {
	case store.TargetLTL, store.TargetBoth:
		return st.DailyTarget
	}
	return store.TargetHTL
}

// ScheduleDaily starts the daily summaries due in now's hour (server local
// time): the accounts whose daily_hour is that hour and that have not had
// one started since the hour began. A user with a run still going is
// tried again on the next call within the hour; when the hour passes
// first, that day is skipped. Arrival within the hour is not promised: the
// run waits for the LLM's rate limits like any other. allowed says whether
// the account's server is still in allowed_hosts (nil = all). limit is
// runs_per_day, for re-taking daily both reservations (<= 0 = no cap).
// It returns how many runs it queued. Nothing starts while the server is
// frozen.
func ScheduleDaily(ctx context.Context, st *store.Store, now time.Time, allowed func(host string) bool, limit int, log *slog.Logger) (int, error) {
	return ScheduleDailyGroups(ctx, st, now, allowed, limit, true, log)
}

// ScheduleDailyGroups is ScheduleDaily with the group feature's
// server switch (config group_enabled). Off: group daily
// summaries do not fire and their reservations are released,
// and members' individual daily summaries fire again (their
// settings were kept). Existing groups and summaries are
// untouched, so turning it back on restores the group side.
func ScheduleDailyGroups(ctx context.Context, st *store.Store, now time.Time, allowed func(host string) bool, limit int, groupEnabled bool, log *slog.Logger) (int, error) {
	if frozen, err := st.Maintenance(ctx); err != nil || frozen {
		return 0, err // fedisum freeze: the server taking over starts them
	}
	// Reservation upkeep for daily both accounts, before the due
	// ones fire: re-take the extra slot once the previous day's
	// consumed (or refunded) slot has had its day. A full cap just
	// waits for the next tick; the daily summary itself still runs
	// when its hour comes (the slot was the setting's promise).
	if accs, err := st.DailyAccounts(ctx); err == nil {
		for _, a := range accs {
			if DailyTargetOf(a) != store.TargetBoth {
				continue
			}
			// a group member's individual daily summary does
			// not fire (the group's does); its reservation was
			// released at linking and is re-taken on leaving
			// or when the group feature is turned off
			if groupEnabled {
				if in, _ := st.InGroup(ctx, a.ID); in {
					continue
				}
			}
			if allowed != nil && !allowed(a.Host) {
				continue
			}
			if _, err := st.EnsureDailyReserve(ctx, a.ID, store.OwnerKey(a.Host, a.RemoteUserID), limit, now.UnixMilli()); err != nil && log != nil {
				log.Error("daily: reserve", "account", a.ID, "err", err)
			}
		}
	} else if log != nil {
		log.Error("daily: list accounts", "err", err)
	}
	// Group daily reservation upkeep, same shape: the hold
	// stands at weight sources-1 on the owner's cap, adjusting
	// as members join and leave and as their targets change.
	if groups, err := st.DailyGroups(ctx); err == nil {
		for _, g := range groups {
			if !groupEnabled {
				// the feature is off: the hold goes, the
				// setting stays for when it returns
				_ = st.ReleaseGroupReserve(ctx, g.ID)
				continue
			}
			members, err := st.GroupMembers(ctx, g.ID)
			if err != nil || len(members) == 0 {
				continue
			}
			owner := members[0].Account
			for _, m := range members {
				if m.Account.ID == g.OwnerAccountID {
					owner = m.Account
				}
			}
			if allowed != nil && !allowed(owner.Host) {
				continue
			}
			if _, err := st.EnsureGroupReserve(ctx, g.ID, store.OwnerKey(owner.Host, owner.RemoteUserID), limit, GroupSourceCount(members)-1, now.UnixMilli()); err != nil && log != nil {
				log.Error("daily: group reserve", "group", g.ID, "err", err)
			}
		}
	} else if log != nil {
		log.Error("daily: list groups", "err", err)
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, now.Location())
	due, err := st.DueDaily(ctx, now.Hour(), slot.UnixMilli())
	if err != nil {
		return 0, err
	}
	n := 0
	// Group daily summaries due this hour fire instead of their
	// members' individual ones.
	if groups, err := st.DueGroupDaily(ctx, now.Hour(), slot.UnixMilli()); groupEnabled && err == nil {
		for _, g := range groups {
			members, err := st.GroupMembers(ctx, g.ID)
			if err != nil || len(members) == 0 {
				continue
			}
			owner := members[0].Account
			for _, m := range members {
				if m.Account.ID == g.OwnerAccountID {
					owner = m.Account
				}
			}
			if allowed != nil && !allowed(owner.Host) {
				if err := st.MarkGroupDaily(ctx, g.ID, now.UnixMilli()); err != nil {
					return n, err
				}
				_ = st.ReleaseGroupReserve(ctx, g.ID)
				continue
			}
			_, created, err := StartGroupDaily(ctx, st, g, members, now.UnixMilli())
			if errors.Is(err, store.ErrFrozen) {
				return n, nil
			}
			if err != nil {
				if log != nil {
					log.Error("daily: group start", "group", g.ID, "err", err)
				}
				continue
			}
			if !created {
				continue // a run is still going: try again later this hour
			}
			if err := st.MarkGroupDaily(ctx, g.ID, now.UnixMilli()); err != nil {
				return n, err
			}
			n++
		}
	} else if groupEnabled && log != nil {
		log.Error("daily: due groups", "err", err)
	}
	for _, a := range due {
		// in a group, the group's daily summary fires instead;
		// the individual setting is kept and returns on leaving
		// or when the group feature is turned off
		if groupEnabled {
			if in, _ := st.InGroup(ctx, a.ID); in {
				continue
			}
		}
		if allowed != nil && !allowed(a.Host) {
			if err := st.MarkDaily(ctx, a.ID, now.UnixMilli()); err != nil {
				return n, err
			}
			// the daily summary will not fire for this server; do
			// not keep holding its extra slot
			if DailyTargetOf(a) == store.TargetBoth {
				_ = st.ReleaseDailyReserve(ctx, a.ID)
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
