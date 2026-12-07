package admin

import (
	"context"
	"fmt"
	"io"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// GCItem is what one step of the next cleanup would touch.
type GCItem struct {
	Name   string `json:"name"`
	Table  string `json:"table"`
	Action string `json:"action"` // cancel, update, delete
	Rows   int    `json:"rows"`
}

// GC is fedisum gc -dry-run: what the next retention cleanup (the work
// loop runs it every 10 minutes) would cancel, empty and delete.
type GC struct {
	ResultDays  int        `json:"result_days"`
	RunMetaDays int        `json:"run_meta_days"`
	MaxRunHours int        `json:"max_run_hours"`
	LastCleanup *time.Time `json:"last_cleanup,omitempty"`
	Items       []GCItem   `json:"items"`
	Total       int        `json:"total_rows"`

	e *Env
}

// BuildGC counts what store.Cleanup would do with the configured
// retention, writing nothing.
func BuildGC(ctx context.Context, e *Env) (*GC, error) {
	r := e.Cfg.Retention
	keep := store.Retention{
		Result:  time.Duration(r.ResultDays) * 24 * time.Hour,
		RunMeta: time.Duration(r.RunMetaDays) * 24 * time.Hour,
		MaxRun:  time.Duration(r.MaxRunHours) * time.Hour,
	}
	items, err := e.Store.CleanupPlanAt(ctx, keep, e.nowMs())
	if err != nil {
		return nil, err
	}
	g := &GC{e: e, ResultDays: r.ResultDays, RunMetaDays: r.RunMetaDays, MaxRunHours: r.MaxRunHours, Items: []GCItem{}}
	for _, it := range items {
		g.Items = append(g.Items, GCItem{Name: it.Name, Table: it.Table, Action: it.Action, Rows: it.Rows})
		g.Total += it.Rows
	}
	hbs, err := e.Store.Heartbeats(ctx)
	if err != nil {
		return nil, err
	}
	if hb, ok := hbs[store.HeartbeatWorkKey]; ok {
		g.LastCleanup = e.T(hb.CleanMs)
	}
	return g, nil
}

// Text renders the plan.
func (g *GC) Text(w io.Writer) error {
	fmt.Fprintf(w, "gc -dry-run: the next cleanup with result_days %d, run_meta_days %d, max_run_hours %d (nothing is changed)\n",
		g.ResultDays, g.RunMetaDays, g.MaxRunHours)
	fmt.Fprintf(w, "last cleanup: %s (the work loop cleans every 10 minutes; times in %s)\n", fmtT(g.LastCleanup), g.e.Zone())
	tw := table(w)
	fmt.Fprintln(tw, "rows\taction\ttable\twhat")
	for _, it := range g.Items {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", it.Rows, it.Action, it.Table, it.Name)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "total: %d rows (counted now: rows an earlier step would make eligible, such as a passive requester whose last run goes, are not included)\n", g.Total)
	return nil
}
