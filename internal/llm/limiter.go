package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"
	_ "time/tzdata" // reset time zones (America/Los_Angeles, ...) on hosts without zoneinfo; stdlib, no new dependency
)

// State is what is persisted per provider: a small JSON value
// {"until": unix seconds, "fails": n}, one row per provider. It changes
// only when a 429 (or 401/403) arrives and on the first success after
// such 429s, so normal traffic writes nothing.
//
// Until may carry a fraction (millisecond precision).
type State struct {
	Until float64 `json:"until"`           // no request before this time
	Fails int     `json:"fails,omitempty"` // consecutive unexplained 429s (backoff exponent)
	// Disabled: the stop came from a reply that waiting does not fix
	// (401/403, a limit of 0, a spent monthly quota): an operator problem.
	// Cleared by the next success or by an ordinary 429.
	Disabled bool `json:"disabled,omitempty"`
}

// ErrCorruptState is returned (wrapped) by a StateStore whose stored value
// cannot be decoded. The limiter logs a warning and starts from the zero
// state instead of stopping the provider for good.
var ErrCorruptState = errors.New("corrupt llm state")

// StateStore keeps provider states. UpdateLLMState must run fn on the
// current state and save the result atomically (one transaction, written
// only if it changed), so that several processes (serve + cron work) never
// overwrite each other's changes.
type StateStore interface {
	LoadLLMState(ctx context.Context, provider string) (State, error)
	UpdateLLMState(ctx context.Context, provider string, fn func(*State) error) error
}

// UseState makes every provider of the chain keep its state in s (the
// database). Without it, state lives in memory only.
func (c *Chain) UseState(s StateStore) {
	for _, p := range c.Providers {
		p.lim.store = s
	}
}

const (
	maxBlock       = 24 * time.Hour
	defaultBackoff = 60 * time.Second
	// paceMargin stretches every RPM/TPM start interval by 10%. The
	// reservation times alone are exact, but requests are sent from
	// goroutines, so arrivals at the provider can bunch up by the
	// scheduling jitter and cross a fixed-window boundary a hair early
	// (a 429 at exactly the limit, and TestParallelRespectsLimits
	// flaking at 185 ms against a 200 ms interval). rpm is an integer,
	// so the operator cannot ask for 1.8 instead of 2; the margin is
	// the fractional part. It costs a tenth of the pacing-bound time.
	paceMargin = 1.1
)

// paced stretches a start interval by paceMargin.
func paced(d time.Duration) time.Duration {
	return time.Duration(float64(d) * paceMargin)
}

// limiter combines the persisted State (429 stops) with the RPM/TPM
// spacing, which is kept in this process's memory only: it paces the
// consecutive steps of one serve/work process, and overruns across
// processes are caught by the provider's 429 and its interpretation.
type limiter struct {
	mu        sync.Mutex
	cfg       ProviderConfig
	loc       *time.Location // reset zone: caps the unexplained-429 backoff
	store     StateStore
	paceUntil time.Time // in-memory RPM/TPM spacing
	fails     int       // Fails seen by the last reserve (to know whether a success must write)
	disabled  bool      // Disabled seen by the last reserve
	// penalized is when this process last recorded a stop. A success of a
	// request sent before it (several requests can be in flight at once)
	// does not clear the stop's backoff counter.
	penalized time.Time
}

func newLimiter(cfg ProviderConfig) *limiter {
	return &limiter{cfg: cfg, loc: resetLocation(cfg), store: newMemState()}
}

// resetLocation is the zone whose midnight is the provider's daily reset:
// reset_tz, else America/Los_Angeles for Gemini, else UTC.
func resetLocation(cfg ProviderConfig) *time.Location {
	if cfg.ResetTZ != "" {
		if l, err := time.LoadLocation(cfg.ResetTZ); err == nil {
			return l
		} // invalid names are rejected by ValidateConfig
	}
	if parserName(cfg) == "gemini" {
		return pacific
	}
	return time.UTC
}

func secs(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func fromSecs(s float64) time.Time { return time.UnixMilli(int64(math.Round(s * 1000))) }

// later raises st.Until to t (never lowers it).
func (st *State) later(t time.Time) {
	if s := secs(t); s > st.Until {
		st.Until = s
	}
}

// nextReset is the next midnight in loc after now.
func nextReset(now time.Time, loc *time.Location) time.Time {
	t := now.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
}

// reserve decides whether a request of toks tokens may be sent now. It
// reads the stored state (no write); if allowed, the in-memory spacing
// moves to now+paceMargin*60/RPM and now+paceMargin*60*toks/TPM.
//
// disabled reports that the provider is stopped by a Disabled verdict.
// A state that cannot be decoded is logged and treated as the zero state.
func (l *limiter) reserve(ctx context.Context, now time.Time, toks int, log *slog.Logger) (ok bool, at time.Time, disabled bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := l.store.LoadLLMState(ctx, l.cfg.Name)
	if errors.Is(err, ErrCorruptState) {
		if log != nil {
			log.Warn("llm state unreadable; starting from an empty state", "provider", l.cfg.Name)
		}
		st, err = State{}, nil
	}
	if err != nil {
		return false, time.Time{}, false, fmt.Errorf("llm state %s: %w", l.cfg.Name, err)
	}
	l.fails = st.Fails
	l.disabled = st.Disabled
	if secs(now) < st.Until {
		return false, fromSecs(st.Until), st.Disabled, nil
	}
	if now.Before(l.paceUntil) {
		return false, l.paceUntil, false, nil
	}
	if l.cfg.RPM > 0 {
		l.pace(now.Add(paced(time.Duration(float64(time.Minute) / float64(l.cfg.RPM)))))
	}
	if l.cfg.TPM > 0 {
		l.pace(now.Add(paced(time.Duration(float64(time.Minute) * float64(toks) / float64(l.cfg.TPM)))))
	}
	return true, time.Time{}, false, nil
}

func (l *limiter) pace(t time.Time) {
	if t.After(l.paceUntil) {
		l.paceUntil = t
	}
}

// succeeded clears the backoff counter, writing only when it was set.
func (l *limiter) succeeded(ctx context.Context) error {
	return l.succeededSince(ctx, time.Time{})
}

// succeededSince is succeeded for a request sent at start: a success of a
// request that was already in flight when this process recorded a stop
// clears nothing (the stop is newer news). A zero start always clears.
func (l *limiter) succeededSince(ctx context.Context, start time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == 0 && !l.disabled {
		return nil
	}
	if !start.IsZero() && start.Before(l.penalized) {
		return nil
	}
	if err := l.store.UpdateLLMState(ctx, l.cfg.Name, func(st *State) error {
		st.Fails = 0
		st.Disabled = false
		return nil
	}); err != nil {
		return fmt.Errorf("llm state %s: %w", l.cfg.Name, err)
	}
	l.fails, l.disabled = 0, false
	return nil
}

// penalize applies a 429 (or auth) verdict and returns the new Until.
func (l *limiter) penalize(ctx context.Context, now time.Time, v Verdict) (time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var until time.Time
	err := l.store.UpdateLLMState(ctx, l.cfg.Name, func(st *State) error {
		applyVerdict(st, now, v, l.backoffBase(), l.loc)
		until = fromSecs(st.Until)
		l.fails = st.Fails
		l.disabled = st.Disabled
		return nil
	})
	if now.After(l.penalized) {
		l.penalized = now
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("llm state %s: %w", l.cfg.Name, err)
	}
	return until, nil
}

func (l *limiter) backoffBase() time.Duration {
	if l.cfg.BackoffBaseSec > 0 {
		return time.Duration(l.cfg.BackoffBaseSec) * time.Second
	}
	return defaultBackoff
}

func applyVerdict(st *State, now time.Time, v Verdict, base time.Duration, loc *time.Location) {
	st.Disabled = v.Kind == VerdictDisabled
	switch v.Kind {
	case VerdictUntil:
		u := v.Until
		if u.After(now.Add(maxBlock)) {
			u = now.Add(maxBlock)
		}
		if !u.After(now) {
			u = now.Add(time.Second)
		}
		st.later(u)
	case VerdictDisabled:
		st.later(now.Add(maxBlock))
	default: // VerdictUnknown: exponential backoff, at most a day and never past the daily reset
		st.Fails++
		u := now.Add(backoff(base, st.Fails))
		if r := nextReset(now, loc); u.After(r) {
			u = r
		}
		st.later(u)
	}
}

// backoff is base * 2^(fails-1), at most a day.
func backoff(base time.Duration, fails int) time.Duration {
	d := base
	for i := 1; i < fails; i++ {
		d *= 2
		if d >= maxBlock {
			return maxBlock
		}
	}
	if d > maxBlock {
		return maxBlock
	}
	return d
}

// memState is the in-memory StateStore (no database configured, tests).
type memState struct {
	mu sync.Mutex
	m  map[string]string
}

func newMemState() *memState { return &memState{m: map[string]string{}} }

func (m *memState) LoadLLMState(_ context.Context, p string) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return ParseState(m.m[p])
}

func (m *memState) UpdateLLMState(_ context.Context, p string, fn func(*State) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := ParseState(m.m[p])
	if err != nil {
		st = State{}
	}
	if err := fn(&st); err != nil {
		return err
	}
	s, err := MarshalState(st)
	if err != nil {
		return err
	}
	m.m[p] = s
	return nil
}

// ParseState decodes a stored state; an empty or "{}" value is the zero
// state. Keys of older versions are ignored.
func ParseState(s string) (State, error) {
	var st State
	if s == "" {
		return st, nil
	}
	if err := json.Unmarshal([]byte(s), &st); err != nil {
		return State{}, fmt.Errorf("%w: %v", ErrCorruptState, err)
	}
	return st, nil
}

// MarshalState encodes st with Until rounded to milliseconds.
func MarshalState(st State) (string, error) {
	st.Until = math.Round(st.Until*1000) / 1000
	b, err := json.Marshal(st)
	return string(b), err
}
