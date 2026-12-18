package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/okinjp/fedisum/internal/admin"
	"github.com/okinjp/fedisum/internal/pipeline"
	"github.com/okinjp/fedisum/internal/store"
)

// fedisum redaily re-queues the daily summaries that failed today
// (a provider outage, a model change), over the failed runs' own
// periods, taking no slot of runs_per_day and leaving the daily
// reservations alone: the daily summary is the minimum promise, so
// its re-send is on the house. It only writes the queued runs; the
// running serve picks them up, so no restart is needed. Unlike the
// status commands in admin.go this is a write command, and it does
// not open the database read-only.
//
//	redaily [-dry-run] [-account @user@host]
//
// -dry-run lists today's failed daily summaries without queueing.
// -account limits the remedy to one account (a group daily summary
// matches any of its members).

func runRedaily(ctx context.Context, st *store.Store, acct string, dryRun bool, out io.Writer) error {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	failed, err := st.FailedDailyRuns(ctx, dayStart.UnixMilli())
	if err != nil {
		return err
	}
	var only *store.Account
	if acct != "" {
		user, host, err := admin.ParseAcct(acct)
		if err != nil {
			return err
		}
		a, err := st.FindAccountByAcct(ctx, host, user)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("redaily: no account %s", acct)
			}
			return err
		}
		only = a
	}
	targets := make([]*store.Run, 0, len(failed))
	for _, f := range failed {
		if only != nil && !redailyMatch(ctx, st, f, only) {
			continue
		}
		targets = append(targets, f)
	}
	if len(targets) == 0 {
		if only != nil {
			fmt.Fprintf(out, "no failed daily summary for @%s@%s today\n", only.Username, only.Host)
		} else {
			fmt.Fprintln(out, "no failed daily summaries today")
		}
		return nil
	}
	failures := 0
	for _, f := range targets {
		label := redailyLabel(ctx, st, f)
		period := fmt.Sprintf("%s .. %s",
			time.UnixMilli(f.SinceMs).In(time.Local).Format("2006-01-02 15:04"),
			time.UnixMilli(f.UntilMs).In(time.Local).Format("2006-01-02 15:04"))
		if dryRun {
			fmt.Fprintf(out, "%s  daily %s  %s  failed run %s: would re-queue\n", label, f.Target, period, f.ID)
			continue
		}
		run, created, err := pipeline.QueueDailyRemedy(ctx, st, f)
		switch {
		case errors.Is(err, pipeline.ErrRemedyGone):
			fmt.Fprintf(out, "%s  daily %s  %s  skipped: the account or group is gone\n", label, f.Target, period)
			continue
		case errors.Is(err, store.ErrFrozen):
			fmt.Fprintf(out, "%s  daily %s  %s  skipped: the server is frozen\n", label, f.Target, period)
			failures++
			continue
		case err != nil:
			fmt.Fprintf(out, "%s  daily %s  %s  error: %v\n", label, f.Target, period, err)
			failures++
			continue
		case !created:
			fmt.Fprintf(out, "%s  daily %s  %s  skipped: run %s is still going\n", label, f.Target, period, run.ID)
			continue
		}
		// the day counts as started at the remedy, so the scheduler
		// leaves it alone; tomorrow's slot is after now either way,
		// so the next day still fires
		if f.GroupID != "" {
			err = st.MarkGroupDaily(ctx, f.GroupID, store.Now())
		} else {
			err = st.MarkDaily(ctx, f.AccountID, store.Now())
		}
		if err != nil {
			fmt.Fprintf(out, "%s  daily %s  %s  queued as run %s, but marking the day failed: %v\n", label, f.Target, period, run.ID, err)
			failures++
			continue
		}
		fmt.Fprintf(out, "%s  daily %s  %s  re-queued as run %s\n", label, f.Target, period, run.ID)
	}
	if failures > 0 {
		return fmt.Errorf("redaily: %d of %d failed", failures, len(targets))
	}
	return nil
}

// redailyMatch says whether the failed daily run f belongs to the
// account: its own run, or a group run of a group the account is in.
func redailyMatch(ctx context.Context, st *store.Store, f *store.Run, a *store.Account) bool {
	if f.AccountID == a.ID {
		return true
	}
	if f.GroupID == "" {
		return false
	}
	members, err := st.GroupMembers(ctx, f.GroupID)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.Account.ID == a.ID {
			return true
		}
	}
	return false
}

// redailyLabel names a failed daily run for the report: the account
// as @user@host, a group as its owner's handle plus the member
// count.
func redailyLabel(ctx context.Context, st *store.Store, f *store.Run) string {
	a, err := st.GetAccount(ctx, f.AccountID)
	if err != nil {
		return f.AccountID
	}
	label := fmt.Sprintf("@%s@%s", a.Username, a.Host)
	if f.GroupID != "" {
		if members, err := st.GroupMembers(ctx, f.GroupID); err == nil && len(members) > 0 {
			label = fmt.Sprintf("group %s (%d accounts)", label, len(members))
		} else {
			label = "group " + label
		}
	}
	return label
}
