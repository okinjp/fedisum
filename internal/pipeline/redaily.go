package pipeline

import (
	"context"
	"errors"
	"sort"

	"github.com/okinjp/fedisum/internal/secret"
	"github.com/okinjp/fedisum/internal/store"
)

// The daily summary is the minimum promise: one summary a day.
// When it fails (a provider outage, a model change), the day is
// simply missing — the scheduler marked the day as started, so it
// never fires again. QueueDailyRemedy is the operator's remedy
// (fedisum redaily): re-queue the failed run over the very same
// period, taking no slot of runs_per_day and leaving the daily
// reservation alone, so the re-send costs the user nothing. The
// running serve picks the queued run up like any other.

// ErrRemedyGone: the account or group of the failed daily run no
// longer exists, so there is nothing to re-send to.
var ErrRemedyGone = errors.New("the account or group of the failed daily run is gone")

// QueueDailyRemedy queues a re-send of the failed daily run f over
// f's own period and target. created is false when the user already
// has an unfinished run (that run is returned and nothing is
// queued, the same rule as every run start). A group run's sources
// are the failed run's own, so the re-send reads what the failed
// run read even if the member list or targets moved since.
func QueueDailyRemedy(ctx context.Context, st *store.Store, f *store.Run) (*store.Run, bool, error) {
	run := store.Run{ID: secret.RandomID(12), AccountID: f.AccountID, SinceMs: f.SinceMs, UntilMs: f.UntilMs,
		TriggerKind: "redaily", OwnerKey: f.OwnerKey, PeriodKind: store.PeriodDaily,
		NoQuota: true, Remedy: true, Target: f.Target, GroupID: f.GroupID}
	if f.GroupID == "" {
		if _, err := st.GetAccount(ctx, f.AccountID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, false, ErrRemedyGone
			}
			return nil, false, err
		}
		return st.CreateRunOnce(ctx, run, 0)
	}
	srcs, err := st.RunSources(ctx, f.ID)
	if err != nil {
		return nil, false, err
	}
	for _, s := range srcs {
		run.Sources = append(run.Sources, store.RunSource{RunID: run.ID, SourceKey: s.SourceKey,
			AccountID: s.AccountID, Kind: s.Kind, State: store.SourcePending})
	}
	if len(run.Sources) == 0 {
		// a run from before sources were recorded: rebuild them
		// from the group's members as they are now
		g, err := st.GetGroup(ctx, f.GroupID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, false, ErrRemedyGone
			}
			return nil, false, err
		}
		members, err := st.GroupMembers(ctx, f.GroupID)
		if err != nil {
			return nil, false, err
		}
		if len(members) == 0 {
			return nil, false, ErrRemedyGone
		}
		for _, m := range members {
			for _, kind := range store.MemberSourceKinds(m.Target) {
				run.Sources = append(run.Sources, store.RunSource{RunID: run.ID,
					SourceKey: groupSourceKey(m.Account.ID, kind), AccountID: m.Account.ID,
					Kind: kind, State: store.SourcePending})
			}
		}
		// owner first, as the specs are built (startGroupRunOf)
		sort.SliceStable(run.Sources, func(i, j int) bool {
			return run.Sources[i].AccountID == g.OwnerAccountID && run.Sources[j].AccountID != g.OwnerAccountID
		})
	}
	return st.CreateRunOnce(ctx, run, 0)
}
