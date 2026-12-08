package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// RunsOptions filter fedisum runs.
type RunsOptions struct {
	Since time.Duration // ended runs from this far back (unfinished runs always)
	// State: "" (all), "unfinished", "done", "failed", or one run state
	// ("mapping", ...).
	State string
	Limit int
}

// RunRow is one run in the list.
type RunRow struct {
	ID          string     `json:"id"`
	Owner       string     `json:"owner"`
	Kind        string     `json:"kind"`  // web, bot, daily, passive
	State       string     `json:"state"` // the step, or done / failed
	Phase       string     `json:"phase"` // running, due, deferred, done, failed
	Attempts    int        `json:"attempts"`
	Created     *time.Time `json:"created"`
	Finished    *time.Time `json:"finished,omitempty"`
	Next        *time.Time `json:"next,omitempty"`
	DurationSec int64      `json:"duration_sec"`
	ErrorKind   string     `json:"error_kind,omitempty"`
	DM          string     `json:"dm,omitempty"`
}

// Runs is fedisum runs.
type Runs struct {
	Since     *time.Time `json:"since"`
	State     string     `json:"state,omitempty"`
	Runs      []RunRow   `json:"runs"`
	Truncated bool       `json:"truncated,omitempty"`

	e *Env
}

func (e *Env) runRow(o *owners, r *store.RunInfo) RunRow {
	row := RunRow{ID: r.ID, Owner: o.name(r), Kind: runKind(r), State: r.State, Phase: e.phase(r), Attempts: r.Attempts,
		Created: e.T(r.CreatedMs), Finished: e.T(r.FinishedMs), ErrorKind: apierr.Kind(r.Error), DM: r.DMState}
	end := r.FinishedMs
	if end == 0 {
		end = e.nowMs()
		if r.NextMs > end {
			row.Next = e.T(r.NextMs)
		}
	}
	row.DurationSec = (end - r.CreatedMs) / 1000
	return row
}

// BuildRuns lists the unfinished runs and the runs that ended in the
// window, newest first.
func BuildRuns(ctx context.Context, e *Env, o RunsOptions) (*Runs, error) {
	if o.Limit <= 0 {
		o.Limit = 50
	}
	since := e.nowMs() - o.Since.Milliseconds()
	out := &Runs{e: e, Since: e.T(since), State: o.State, Runs: []RunRow{}}
	var rs []*store.RunInfo
	want := func(r *store.RunInfo) bool {
		switch o.State {
		case "":
			return true
		case "unfinished":
			return isUnfinished(r.State)
		}
		return r.State == o.State
	}
	if o.State != store.StateDone && o.State != store.StateFailed {
		open, err := e.Store.UnfinishedRuns(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range open {
			if want(r) {
				rs = append(rs, r)
			}
		}
	}
	if o.State == "" || o.State == store.StateDone || o.State == store.StateFailed {
		ended, err := e.Store.FinishedRuns(ctx, since, o.State, o.Limit+1)
		if err != nil {
			return nil, err
		}
		rs = append(rs, ended...)
	}
	slices.SortStableFunc(rs, func(a, b *store.RunInfo) int {
		if a.CreatedMs != b.CreatedMs {
			if a.CreatedMs > b.CreatedMs {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	if len(rs) > o.Limit {
		rs, out.Truncated = rs[:o.Limit], true
	}
	ow := e.owners(ctx)
	for _, r := range rs {
		out.Runs = append(out.Runs, e.runRow(ow, r))
	}
	return out, nil
}

// Text renders the list.
func (r *Runs) Text(w io.Writer) error {
	e := r.e
	fmt.Fprintf(w, "runs: unfinished, and ended since %s (times in %s)\n", fmtT(r.Since), e.Zone())
	tw := table(w)
	fmt.Fprintln(tw, "id\towner\tkind\tstate\tphase\ttries\tcreated\ttook\terror\tdm")
	for _, x := range r.Runs {
		took := Dur(time.Duration(x.DurationSec) * time.Second)
		if x.Next != nil {
			took += " (next " + x.Next.Format("15:04") + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", x.ID, x.Owner, x.Kind, x.State, x.Phase, x.Attempts,
			fmtT(x.Created), took, dash(x.ErrorKind), dash(x.DM))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(r.Runs) == 0 {
		fmt.Fprintln(w, "(none)")
	}
	if r.Truncated {
		fmt.Fprintln(w, "(more: raise -limit or narrow -since / -state)")
	}
	return nil
}

// RunDetail is fedisum runs show.
type RunDetail struct {
	RunRow
	Mode        string         `json:"mode"`
	PeriodKind  string         `json:"period_kind,omitempty"`
	PeriodSince *time.Time     `json:"period_since"`
	PeriodUntil *time.Time     `json:"period_until"`
	Lang        string         `json:"lang,omitempty"`
	Updated     *time.Time     `json:"updated"`
	LeaseUntil  *time.Time     `json:"lease_until,omitempty"`
	Error       string         `json:"error,omitempty"` // the reply excerpt left out
	Notice      string         `json:"notice,omitempty"`
	FeedShort   bool           `json:"feed_short,omitempty"`
	HasResult   bool           `json:"has_result"`
	Counted     *bool          `json:"counts_toward_cap,omitempty"`
	Stats       map[string]any `json:"stats,omitempty"`
	Notes       map[string]int `json:"notes_stored,omitempty"`
	Excluded    int            `json:"notes_excluded,omitempty"`
	Chunks      *ChunkSummary  `json:"chunks,omitempty"`
	Followees   *Followees     `json:"followees,omitempty"`

	e *Env
}

// Followees is a passive run's progress over the follow graph.
type Followees struct {
	Total   int `json:"total"`
	Local   int `json:"local"`
	Remote  int `json:"remote"`
	Fetched int `json:"fetched"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

// ChunkSummary is the map step's progress.
type ChunkSummary struct {
	Total   int               `json:"total"`
	Done    int               `json:"done"`
	Pending int               `json:"pending"`
	Notes   int               `json:"notes"`
	List    []store.ChunkInfo `json:"list"`
}

// maxErrorChars bounds the error shown by runs show.
const maxErrorChars = 300

// BuildRunDetail reads one run with its progress.
func BuildRunDetail(ctx context.Context, e *Env, id string) (*RunDetail, error) {
	r, err := e.Store.RunInfoByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", id, err)
	}
	d := &RunDetail{e: e, RunRow: e.runRow(e.owners(ctx), r), Mode: r.Mode, PeriodKind: r.PeriodKind,
		PeriodSince: e.T(r.SinceMs), PeriodUntil: e.T(r.UntilMs), Lang: r.Lang, Updated: e.T(r.UpdatedMs),
		Notice: r.Notice, FeedShort: r.FeedShort, HasResult: r.HasResult}
	if r.LeaseUntil > e.nowMs() && isUnfinished(r.State) {
		d.LeaseUntil = e.T(r.LeaseUntil)
	}
	if r.Error != "" {
		msg := apierr.Redact(r.Error)
		if utf8.RuneCountInString(msg) > maxErrorChars {
			msg = string([]rune(msg)[:maxErrorChars]) + "…"
		}
		d.Error = msg
	}
	if c, known, err := e.Store.RunCounted(ctx, r.ID); err != nil {
		return nil, err
	} else if known {
		d.Counted = &c
	}
	if r.StatsJSON != "" {
		// stats_json holds counts and flags only; keep numbers and booleans
		var m map[string]any
		if json.Unmarshal([]byte(r.StatsJSON), &m) == nil {
			d.Stats = map[string]any{}
			for k, v := range m {
				switch v.(type) {
				case float64, bool:
					d.Stats[k] = v
				}
			}
		}
	}
	if isUnfinished(r.State) {
		if d.Notes, d.Excluded, err = e.Store.RunNoteCounts(ctx, r.ID); err != nil {
			return nil, err
		}
		chunks, err := e.Store.RunChunks(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		if len(chunks) > 0 {
			cs := &ChunkSummary{List: chunks}
			for _, c := range chunks {
				cs.Total++
				cs.Notes += c.Notes
				if c.State == "done" {
					cs.Done++
				} else {
					cs.Pending++
				}
			}
			d.Chunks = cs
		}
		if r.Mode == store.ModePassive {
			fs, err := e.Store.FolloweeStats(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			if fs.Total > 0 {
				d.Followees = &Followees{fs.Total, fs.Local, fs.Remote, fs.Fetched, fs.Skipped, fs.Errors}
			}
		}
	}
	return d, nil
}

// Text renders one run.
func (d *RunDetail) Text(w io.Writer) error {
	tw := table(w)
	line := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	line("run", d.ID)
	line("owner", d.Owner)
	line("kind", d.Kind+" ("+d.Mode+")")
	line("state", d.State+" / "+d.Phase)
	line("attempts", fmt.Sprint(d.Attempts))
	line("period", fmtT(d.PeriodSince)+" – "+fmtT(d.PeriodUntil)+" ("+dash(d.PeriodKind)+")")
	line("lang", dash(d.Lang))
	line("created", fmtT(d.Created))
	line("updated", fmtT(d.Updated))
	if d.Finished != nil {
		line("finished", fmtT(d.Finished)+" (took "+Dur(time.Duration(d.DurationSec)*time.Second)+")")
	} else {
		line("running for", Dur(time.Duration(d.DurationSec)*time.Second))
	}
	if d.Next != nil {
		line("next step", fmtT(d.Next))
	}
	if d.LeaseUntil != nil {
		line("lease until", fmtT(d.LeaseUntil))
	}
	if d.ErrorKind != "" {
		line("error", d.ErrorKind+": "+d.Error)
	}
	line("delivery dm", dash(d.DM))
	if d.Notice != "" {
		line("notice sent", d.Notice)
	}
	line("result stored", fmt.Sprint(d.HasResult))
	if d.Counted != nil {
		line("counts toward cap", fmt.Sprint(*d.Counted))
	}
	if d.FeedShort {
		line("feed short", "the home timeline ended before the period's start")
	}
	if len(d.Stats) > 0 {
		keys := make([]string, 0, len(d.Stats))
		for k := range d.Stats {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var p []string
		for _, k := range keys {
			p = append(p, fmt.Sprintf("%s=%v", k, d.Stats[k]))
		}
		line("stats", strings.Join(p, " "))
	}
	if d.Notes != nil {
		line("notes stored", fmt.Sprintf("timeline %d, mentions %d, excluded %d", d.Notes["tl"], d.Notes["mention"], d.Excluded))
	}
	if d.Followees != nil {
		f := d.Followees
		line("followees", fmt.Sprintf("%d (local %d, remote %d): fetched %d, skipped %d, errors %d", f.Total, f.Local, f.Remote, f.Fetched, f.Skipped, f.Errors))
	}
	if d.Chunks != nil {
		c := d.Chunks
		line("map chunks", fmt.Sprintf("%d/%d done, %d pending, %d notes", c.Done, c.Total, c.Pending, c.Notes))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if d.Chunks != nil {
		tw = table(w)
		fmt.Fprintln(tw, "  chunk\tstate\tnotes")
		for _, c := range d.Chunks.List {
			fmt.Fprintf(tw, "  %d\t%s\t%d\n", c.Idx, c.State, c.Notes)
		}
		return tw.Flush()
	}
	return nil
}
