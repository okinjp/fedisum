package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Levels of a status check, and the exit codes of fedisum status.
const (
	OK   = "ok"
	Warn = "warn"
	Crit = "crit"
)

// ExitCode is 0 for ok, 1 for warn, 2 for crit.
func ExitCode(level string) int {
	switch level {
	case Warn:
		return 1
	case Crit:
		return 2
	}
	return 0
}

func worse(a, b string) string {
	if ExitCode(b) > ExitCode(a) {
		return b
	}
	return a
}

// StatusOptions are the thresholds of fedisum status (0 turns one off).
type StatusOptions struct {
	Since                time.Duration // the window of run counts (24h)
	WorkWarn, WorkCrit   time.Duration // age of the work loop's heartbeat
	BotWarn, BotCrit     time.Duration // age of the last bot poll that reached its server
	FailedWarn           int           // failed runs in the window
	FailedCrit           int
	StuckWarn, StuckCrit time.Duration // age of the oldest unfinished run
	QueueWarn, QueueCrit int           // unfinished runs not running (due or deferred)
}

// DefaultStatusOptions are the flags' defaults.
func DefaultStatusOptions() StatusOptions {
	return StatusOptions{Since: 24 * time.Hour, WorkWarn: 3 * time.Minute, WorkCrit: 15 * time.Minute,
		BotWarn: 5 * time.Minute, BotCrit: 30 * time.Minute, FailedWarn: 1, StuckWarn: time.Hour, StuckCrit: 6 * time.Hour}
}

// Check is one line of the status verdict.
type Check struct {
	Name   string `json:"name"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// Status is fedisum status.
type Status struct {
	Level    string    `json:"level"`
	ExitCode int       `json:"exit_code"`
	Checks   []Check   `json:"checks"`
	Now      time.Time `json:"now"`
	Version  string    `json:"version"`

	DB struct {
		Dialect   string           `json:"dialect"`
		Path      string           `json:"path,omitempty"`
		SizeBytes int64            `json:"size_bytes,omitempty"`
		Schema    int              `json:"schema_version"`
		Target    int              `json:"target_version"`
		Pending   []string         `json:"pending_steps,omitempty"`
		Rows      map[string]int64 `json:"approx_rows"`
	} `json:"db"`
	Frozen *struct {
		Since   *time.Time `json:"since"`
		Message string     `json:"message,omitempty"`
	} `json:"frozen,omitempty"`
	Work struct {
		Last        *time.Time `json:"last,omitempty"`
		AgeSec      int64      `json:"age_sec,omitempty"`
		Cmd         string     `json:"cmd,omitempty"`
		Version     string     `json:"version,omitempty"`
		PID         int        `json:"pid,omitempty"`
		LastCleanup *time.Time `json:"last_cleanup,omitempty"`
	} `json:"work"`
	Runs struct {
		WindowSec      int64      `json:"window_sec"`
		Done           int        `json:"done"`
		Failed         int        `json:"failed"`
		FailedKinds    []KindN    `json:"failed_kinds,omitempty"`
		Running        int        `json:"running"`
		Due            int        `json:"due"`
		Deferred       int        `json:"deferred"`
		WaitingLLM     int        `json:"waiting_llm"`
		OldestCreated  *time.Time `json:"oldest_unfinished_created,omitempty"`
		OldestAgeSec   int64      `json:"oldest_unfinished_age_sec,omitempty"`
		LLMBacklogReqs int        `json:"llm_backlog_requests"`
	} `json:"runs"`
	Revocations struct {
		Pending  int        `json:"pending"`
		Retrying int        `json:"retrying"`
		Oldest   *time.Time `json:"oldest,omitempty"`
	} `json:"revocations"`
	Bot       *BotBeat        `json:"bot,omitempty"`
	Providers []ProviderState `json:"providers"`

	e *Env
}

// KindN is a count per error kind.
type KindN struct {
	Kind string `json:"kind"`
	N    int    `json:"n"`
}

// BotBeat is the bot's polling as the heartbeats record it.
type BotBeat struct {
	Host       string     `json:"host"`
	LastOK     *time.Time `json:"last_ok,omitempty"`
	LastOKAge  int64      `json:"last_ok_age_sec,omitempty"`
	LastErr    *time.Time `json:"last_error,omitempty"`
	LastErrKnd string     `json:"last_error_kind,omitempty"`
	InProgress int        `json:"mentions_in_progress"`
	Stale      int        `json:"mentions_stale"`
}

// ProviderState is an LLM provider's stop as llm_state records it.
type ProviderState struct {
	Name     string     `json:"name"`
	Model    string     `json:"model"`
	Stages   []string   `json:"stages"`
	Blocked  bool       `json:"blocked"`
	Until    *time.Time `json:"until,omitempty"`
	Fails    int        `json:"consecutive_429,omitempty"`
	Disabled bool       `json:"disabled,omitempty"`
	Corrupt  bool       `json:"state_unreadable,omitempty"`
}

func stagesOf(c llm.ProviderConfig) []string {
	if len(c.Stages) == 0 {
		return []string{llm.StageMap, llm.StageReduce}
	}
	return c.Stages
}

// providerStates reads the stored stop of every configured provider.
func (e *Env) providerStates(ctx context.Context) ([]ProviderState, error) {
	raw, err := e.Store.LLMStates(ctx)
	if err != nil {
		return nil, err
	}
	out := []ProviderState{}
	for _, c := range e.Cfg.Providers {
		p := ProviderState{Name: c.Name, Model: c.Model, Stages: stagesOf(c)}
		if v, ok := raw[c.Name]; ok {
			st, err := llm.ParseState(v)
			if err != nil {
				p.Corrupt = true
			}
			until := int64(st.Until * 1000)
			p.Fails, p.Disabled = st.Fails, st.Disabled
			if until > e.nowMs() {
				p.Blocked, p.Until = true, e.T(until)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// BuildStatus reads everything fedisum status shows and judges it.
func BuildStatus(ctx context.Context, e *Env, o StatusOptions) (*Status, error) {
	s := &Status{e: e, Now: e.Now.In(e.Loc).Truncate(time.Second), Version: e.Version, Level: OK}
	add := func(name, level, format string, args ...any) {
		s.Checks = append(s.Checks, Check{Name: name, Level: level, Detail: fmt.Sprintf(format, args...)})
		s.Level = worse(s.Level, level)
	}
	now := e.nowMs()

	// database and schema
	s.DB.Dialect = e.Store.Dialect.String()
	s.DB.Path = e.DBPath
	if e.DBPath != "" && e.Store.Dialect == store.SQLite {
		for _, suf := range []string{"", "-wal"} {
			if fi, err := os.Stat(e.DBPath + suf); err == nil {
				s.DB.SizeBytes += fi.Size()
			}
		}
	}
	plan, perr := e.Store.PlanMigration(ctx)
	s.DB.Schema, s.DB.Target = plan.Current, plan.Target
	for _, st := range plan.Steps {
		s.DB.Pending = append(s.DB.Pending, fmt.Sprintf("%d %s", st.Version, st.Name))
	}
	switch {
	case errors.Is(perr, store.ErrSchemaTooNew):
		add("schema", Crit, "database schema %d is newer than this fedisum (%d): use the fedisum that upgraded it", plan.Current, plan.Target)
		s.ExitCode = ExitCode(s.Level)
		return s, nil
	case perr != nil:
		return nil, perr
	case plan.Current == 0:
		add("schema", Crit, "no schema recorded: not a fedisum database, or never migrated")
		s.ExitCode = ExitCode(s.Level)
		return s, nil
	case len(plan.Steps) > 0:
		add("schema", Warn, "schema %d, this fedisum expects %d: %d step(s) pending (serve / work / fedisum migrate apply them)", plan.Current, plan.Target, len(plan.Steps))
	default:
		add("schema", OK, "schema %d", plan.Current)
	}
	s.DB.Rows = map[string]int64{}
	for _, t := range store.StatusTables {
		n, err := e.Store.ApproxRows(ctx, t)
		if err != nil {
			return nil, fmt.Errorf("rows of %s: %w", t, err)
		}
		s.DB.Rows[t] = n
	}

	// freeze
	m, err := e.Store.MaintenanceInfo(ctx)
	if err != nil {
		return nil, err
	}
	if m.On {
		s.Frozen = &struct {
			Since   *time.Time `json:"since"`
			Message string     `json:"message,omitempty"`
		}{e.T(m.SinceMs), m.Message}
		add("freeze", Warn, "frozen for maintenance since %s (fedisum unfreeze ends it)", e.F(m.SinceMs))
	}

	// the work loop
	hbs, err := e.Store.Heartbeats(ctx)
	if err != nil {
		return nil, err
	}
	if hb, ok := hbs[store.HeartbeatWorkKey]; ok {
		age := time.Duration(now-hb.Ms) * time.Millisecond
		s.Work.Last, s.Work.AgeSec = e.T(hb.Ms), int64(age/time.Second)
		s.Work.Cmd, s.Work.Version, s.Work.PID, s.Work.LastCleanup = hb.Cmd, hb.Version, hb.PID, e.T(hb.CleanMs)
		lvl := OK
		if o.WorkWarn > 0 && age > o.WorkWarn {
			lvl = Warn
		}
		if o.WorkCrit > 0 && age > o.WorkCrit {
			lvl = Crit
		}
		add("work", lvl, "last heartbeat %s (%s, pid %d, %s)", e.Ago(hb.Ms), dash(hb.Cmd), hb.PID, dash(hb.Version))
	} else {
		// Not recorded yet is no data, like any other missing key: a fresh
		// database, or a serve older than this fedisum (restarted together
		// in production). Only a heartbeat that went stale is judged.
		add("work", OK, "not recorded yet (serve / work not started since this fedisum)")
	}

	// runs
	since := now - o.Since.Milliseconds()
	s.Runs.WindowSec = int64(o.Since / time.Second)
	counts, err := e.Store.FinishedCounts(ctx, since)
	if err != nil {
		return nil, err
	}
	s.Runs.Done, s.Runs.Failed = counts[store.StateDone], counts[store.StateFailed]
	if s.Runs.Failed > 0 {
		failed, err := e.Store.FinishedRuns(ctx, since, store.StateFailed, s.Runs.Failed)
		if err != nil {
			return nil, err
		}
		s.Runs.FailedKinds = countKinds(failed)
	}
	open, err := e.Store.UnfinishedRuns(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range open {
		switch e.phase(r) {
		case "running":
			s.Runs.Running++
		case "deferred":
			s.Runs.Deferred++
		default:
			s.Runs.Due++
		}
		if apierr.Kind(r.Error) == apierr.KindLLMBudget {
			s.Runs.WaitingLLM++
		}
	}
	if len(open) > 0 {
		s.Runs.OldestCreated = e.T(open[0].CreatedMs)
		s.Runs.OldestAgeSec = (now - open[0].CreatedMs) / 1000
	}
	if s.Runs.LLMBacklogReqs, err = e.Store.LLMBacklog(ctx); err != nil {
		return nil, err
	}
	lvl := OK
	if o.FailedWarn > 0 && s.Runs.Failed >= o.FailedWarn {
		lvl = Warn
	}
	if o.FailedCrit > 0 && s.Runs.Failed >= o.FailedCrit {
		lvl = Crit
	}
	add("failed runs", lvl, "%d failed, %d done in the last %s%s", s.Runs.Failed, s.Runs.Done, Dur(o.Since), kindsSuffix(s.Runs.FailedKinds))
	lvl = OK
	waiting := s.Runs.Due + s.Runs.Deferred
	if o.QueueWarn > 0 && waiting >= o.QueueWarn {
		lvl = Warn
	}
	if o.QueueCrit > 0 && waiting >= o.QueueCrit {
		lvl = Crit
	}
	oldest := time.Duration(s.Runs.OldestAgeSec) * time.Second
	if len(open) > 0 && o.StuckWarn > 0 && oldest > o.StuckWarn {
		lvl = worse(lvl, Warn)
	}
	if len(open) > 0 && o.StuckCrit > 0 && oldest > o.StuckCrit {
		lvl = Crit
	}
	detail := fmt.Sprintf("%d running, %d due, %d deferred (%d waiting for an LLM)", s.Runs.Running, s.Runs.Due, s.Runs.Deferred, s.Runs.WaitingLLM)
	if len(open) > 0 {
		detail += "; oldest started " + e.Ago(open[0].CreatedMs)
	}
	add("queue", lvl, "%s", detail)

	// LLM providers
	if s.Providers, err = e.providerStates(ctx); err != nil {
		return nil, err
	}
	n, l, d := llmCheck(s.Providers)
	add(n, l, "%s", d)

	// bot
	if e.Cfg.Bot != nil {
		b := &BotBeat{Host: e.Cfg.Bot.Host}
		okHB, hasOK := hbs[store.HeartbeatBotOKKey]
		errHB, hasErr := hbs[store.HeartbeatBotErrKey]
		if hasOK {
			b.LastOK, b.LastOKAge = e.T(okHB.Ms), (now-okHB.Ms)/1000
		}
		if hasErr {
			b.LastErr, b.LastErrKnd = e.T(errHB.Ms), errHB.Kind
		}
		if b.InProgress, b.Stale, err = e.Store.MentionCounts(ctx, now); err != nil {
			return nil, err
		}
		s.Bot = b
		lvl, d := OK, ""
		switch {
		case !hasOK && !hasErr:
			// no data yet, like the work heartbeat: not judged
			d = "not recorded yet (no poll since this fedisum)"
		case !hasOK:
			lvl, d = Warn, "no successful poll recorded"
		default:
			age := time.Duration(now-okHB.Ms) * time.Millisecond
			if o.BotWarn > 0 && age > o.BotWarn {
				lvl = Warn
			}
			if o.BotCrit > 0 && age > o.BotCrit {
				lvl = Crit
			}
			d = "last poll " + e.Ago(okHB.Ms)
		}
		if hasErr && (!hasOK || errHB.Ms > okHB.Ms) {
			d += fmt.Sprintf("; failing since %s (%s)", e.F(errHB.Ms), errHB.Kind)
		}
		if s.Frozen != nil && lvl != OK {
			lvl, d = OK, d+" (frozen: mentions are not read)"
		}
		add("bot", lvl, "%s", d)
	}

	// token revocations
	rv, err := e.Store.RevocationInfos(ctx)
	if err != nil {
		return nil, err
	}
	s.Revocations.Pending = len(rv)
	var oldestRv int64
	for _, r := range rv {
		if r.Attempts > 0 {
			s.Revocations.Retrying++
		}
		if oldestRv == 0 || r.CreatedMs < oldestRv {
			oldestRv = r.CreatedMs
		}
	}
	s.Revocations.Oldest = e.T(oldestRv)

	s.ExitCode = ExitCode(s.Level)
	return s, nil
}

// llmCheck: crit when no provider can serve a step for good (every one
// disabled), warn when every provider of a step is stopped for now or any
// is disabled.
func llmCheck(ps []ProviderState) (name, level, detail string) {
	lvl := OK
	var notes []string
	for _, stage := range []string{llm.StageMap, llm.StageReduce} {
		n, blocked, disabled := 0, 0, 0
		for _, p := range ps {
			if !slices.Contains(p.Stages, stage) {
				continue
			}
			n++
			if p.Blocked {
				blocked++
				if p.Disabled {
					disabled++
				}
			}
		}
		switch {
		case n > 0 && disabled == n:
			lvl = Crit
			notes = append(notes, stage+": every provider disabled (key, model or access)")
		case n > 0 && blocked == n:
			lvl = worse(lvl, Warn)
			notes = append(notes, stage+": every provider stopped for now")
		}
	}
	for _, p := range ps {
		if p.Blocked && p.Disabled {
			lvl = worse(lvl, Warn)
			notes = append(notes, p.Name+" disabled until "+p.Until.Format("01-02 15:04"))
		} else if p.Blocked {
			notes = append(notes, p.Name+" stopped until "+p.Until.Format("01-02 15:04"))
		}
	}
	if len(notes) == 0 {
		notes = []string{fmt.Sprintf("%d provider(s), none stopped", len(ps))}
	}
	return "llm", lvl, strings.Join(notes, "; ")
}

func countKinds(rs []*store.RunInfo) []KindN {
	m := map[string]int{}
	for _, r := range rs {
		m[dash(apierr.Kind(r.Error))]++
	}
	var out []KindN
	for k, n := range m {
		out = append(out, KindN{k, n})
	}
	slices.SortFunc(out, func(a, b KindN) int {
		if a.N != b.N {
			return b.N - a.N
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out
}

func kindsSuffix(ks []KindN) string {
	if len(ks) == 0 {
		return ""
	}
	var p []string
	for _, k := range ks {
		p = append(p, fmt.Sprintf("%s %d", k.Kind, k.N))
	}
	return " (" + strings.Join(p, ", ") + ")"
}

// Text renders the status for people.
func (s *Status) Text(w io.Writer) error {
	e := s.e
	fmt.Fprintf(w, "fedisum %s  status: %s  (%s, times in %s)\n\n", dash(s.Version), strings.ToUpper(s.Level), s.Now.Format("2006-01-02 15:04:05"), e.Zone())
	tw := table(w)
	for _, c := range s.Checks {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", strings.ToUpper(c.Level), c.Name, c.Detail)
	}
	tw.Flush()
	if s.DB.Rows == nil {
		return nil
	}
	fmt.Fprintf(w, "\ndatabase: %s %s", s.DB.Dialect, dash(s.DB.Path))
	if s.DB.SizeBytes > 0 {
		fmt.Fprintf(w, " (%.1f MiB with WAL)", float64(s.DB.SizeBytes)/(1<<20))
	}
	fmt.Fprintf(w, ", schema %d/%d\n", s.DB.Schema, s.DB.Target)
	for _, p := range s.DB.Pending {
		fmt.Fprintf(w, "  pending step: %s\n", p)
	}
	var rows []string
	for _, t := range store.StatusTables {
		rows = append(rows, fmt.Sprintf("%s ~%d", t, s.DB.Rows[t]))
	}
	fmt.Fprintf(w, "  rows (approx.): %s\n", strings.Join(rows, ", "))
	if s.Frozen != nil && s.Frozen.Message != "" {
		fmt.Fprintf(w, "  maintenance message: %s\n", s.Frozen.Message)
	}
	fmt.Fprintf(w, "\nwork loop: ")
	if s.Work.Last == nil {
		fmt.Fprintln(w, "not recorded yet")
	} else {
		fmt.Fprintf(w, "%s at %s (pid %d, %s); last cleanup %s\n", dash(s.Work.Cmd), s.Work.Last.Format("15:04:05"), s.Work.PID, dash(s.Work.Version), fmtT(s.Work.LastCleanup))
	}
	fmt.Fprintf(w, "runs (last %s): done %d, failed %d%s\n", Dur(time.Duration(s.Runs.WindowSec)*time.Second), s.Runs.Done, s.Runs.Failed, kindsSuffix(s.Runs.FailedKinds))
	fmt.Fprintf(w, "unfinished: running %d, due %d, deferred %d (LLM %d); LLM requests queued ~%d\n", s.Runs.Running, s.Runs.Due, s.Runs.Deferred, s.Runs.WaitingLLM, s.Runs.LLMBacklogReqs)
	fmt.Fprintf(w, "token revocations: %d queued, %d retrying", s.Revocations.Pending, s.Revocations.Retrying)
	if s.Revocations.Oldest != nil {
		fmt.Fprintf(w, ", oldest %s", s.Revocations.Oldest.Format("01-02 15:04"))
	}
	fmt.Fprintln(w)
	if s.Bot != nil {
		fmt.Fprintf(w, "bot %s: last poll %s, last error %s %s; mentions in progress %d, stale %d\n", s.Bot.Host,
			fmtT(s.Bot.LastOK), fmtT(s.Bot.LastErr), dash(s.Bot.LastErrKnd), s.Bot.InProgress, s.Bot.Stale)
	}
	fmt.Fprintln(w, "\nllm providers:")
	tw = table(w)
	fmt.Fprintln(tw, "  name\tmodel\tstages\tstate\tuntil")
	for _, p := range s.Providers {
		state := "ready"
		switch {
		case p.Blocked && p.Disabled:
			state = "disabled"
		case p.Blocked:
			state = "stopped"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", p.Name, p.Model, strings.Join(p.Stages, ","), state, fmtT(p.Until))
	}
	return tw.Flush()
}

func fmtT(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("01-02 15:04:05")
}
