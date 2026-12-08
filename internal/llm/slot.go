package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// Several requests at once (2026-12, MODEL_ASSIGNMENT_DESIGN.md 2.5 / 3 /
// 6, LLM_PARALLEL_DESIGN.md 2.2 (a) / 2.3).
//
// The map step sends several chunks at once. It asks the chain for a
// provider that can take a request now (Reserve), gets a Slot (the
// provider's RPM/TPM spacing has moved on, as for Complete, and one of its
// in-flight places is taken) and sends on it (Slot.Send) from its own
// goroutine. Complete is the one-at-a-time form of the same thing.
//
// No setting says how many requests may fly: it is derived. Each provider
// takes at most flightCap requests at once (one for a provider without
// rpm / tpm, such as a local server, whose own slots are the limit; for a
// paced provider as many as its measured reply time covers start
// intervals, at most maxPerProvider), and one map step at most Fanout.
// Only "parallel" in the config can lower that (1 = one at a time).

const (
	// MaxFanout caps the map requests one step keeps in flight.
	MaxFanout = 6
	// maxPerProvider caps the requests one paced provider keeps in flight.
	maxPerProvider = 4
	// emaWeight is the weight of the newest reply time in the moving average.
	emaWeight = 0.3
)

// ErrNoProvider: no provider of the chain may take the request at all
// (stage, RequireLocal, input budget, output limit), now or later.
var ErrNoProvider = errors.New("llm: no provider can serve this request")

// flight counts a provider's requests in flight in this process and keeps
// a moving average of its reply time.
type flight struct {
	mu  sync.Mutex
	n   int
	ema time.Duration
}

// paced reports whether the provider has rpm / tpm spacing.
func (p *Provider) paced() bool { return p.cfg.RPM > 0 || p.cfg.TPM > 0 }

// interval is the start spacing of a full-size request (InputBudget +
// max_output_tokens): the longer of 60/RPM and 60×tokens/TPM, stretched
// by paceMargin like the limiter's reservations.
func (p *Provider) interval() time.Duration {
	var d time.Duration
	if p.cfg.RPM > 0 {
		d = time.Duration(float64(time.Minute) / float64(p.cfg.RPM))
	}
	if p.cfg.TPM > 0 {
		toks := p.InputBudget() + p.cfg.MaxOutputTokens
		if t := time.Duration(float64(time.Minute) * float64(toks) / float64(p.cfg.TPM)); t > d {
			d = t
		}
	}
	return paced(d)
}

// flightCap is how many requests the provider may have in flight: 1
// without spacing (a local server: its own slots are the limit, and a
// second request would only queue there toward the timeout), otherwise
// ceil(reply time / start interval) (Little's law: what keeps the spacing
// busy when replies are slower than the spacing), 1 to maxPerProvider.
// The reply time is the moving average of this process's replies; until
// one has come back it is 1.
func (p *Provider) flightCap() int {
	if !p.paced() {
		return 1
	}
	p.fl.mu.Lock()
	ema := p.fl.ema
	p.fl.mu.Unlock()
	iv := p.interval()
	if ema <= 0 || iv <= 0 {
		return 1
	}
	n := int(math.Ceil(float64(ema) / float64(iv)))
	return min(max(n, 1), maxPerProvider)
}

// throughput is the provider's estimated serving rate in requests per
// second, for the conditional fallbacks' wait estimate: a paced provider
// is bound by its start interval, an unpaced one by how many requests it
// keeps in flight over its measured reply time. 0 when neither is known
// yet (no spacing and no reply measured in this process): the estimate
// then rests on when a provider frees up, as before.
func (p *Provider) throughput() float64 {
	if iv := p.interval(); iv > 0 {
		return float64(time.Second) / float64(iv)
	}
	p.fl.mu.Lock()
	ema := p.fl.ema
	p.fl.mu.Unlock()
	if ema <= 0 {
		return 0
	}
	return float64(p.flightCap()) / ema.Seconds()
}

// acquire takes an in-flight place. When none is free it reports when one
// is expected to be (half a reply time from now, at least a second).
func (p *Provider) acquire(now time.Time) (bool, time.Time) {
	limit := p.flightCap()
	p.fl.mu.Lock()
	defer p.fl.mu.Unlock()
	if p.fl.n < limit {
		p.fl.n++
		return true, time.Time{}
	}
	wait := max(p.fl.ema/2, time.Second)
	return false, now.Add(wait)
}

// release gives an in-flight place back; d is the reply time when one came
// back (0 = no reply to measure: not sent, or no answer).
func (p *Provider) release(d time.Duration) {
	p.fl.mu.Lock()
	defer p.fl.mu.Unlock()
	if p.fl.n > 0 {
		p.fl.n--
	}
	if d > 0 {
		if p.fl.ema == 0 {
			p.fl.ema = d
		} else {
			p.fl.ema = time.Duration(emaWeight*float64(d) + (1-emaWeight)*float64(p.fl.ema))
		}
	}
}

// InFlight is how many requests the provider has in flight in this process.
func (p *Provider) InFlight() int {
	p.fl.mu.Lock()
	defer p.fl.mu.Unlock()
	return p.fl.n
}

// Fanout is how many map requests one step may keep in flight: the sum of
// what the providers serving the map step can take at once (1 for an
// unpaced provider, maxPerProvider for a paced one; their pacing still
// decides when each may start), at most MaxFanout, and at most parallel
// when it is set (the config's "parallel": 1 = one at a time as before).
func (c *Chain) Fanout(parallel int) int {
	n := 0
	for _, p := range c.Providers {
		if !p.serves(StageMap) {
			continue
		}
		if p.paced() {
			n += maxPerProvider
		} else {
			n++
		}
	}
	n = min(n, MaxFanout)
	if parallel > 0 {
		n = min(n, parallel)
	}
	return max(n, 1)
}

// Slot is one provider reserved for one request: its spacing has moved on
// and one of its in-flight places is held. Send it, or Release it.
type Slot struct {
	c      *Chain
	p      *Provider
	stage  string
	maxOut int
	done   bool
}

// Provider is the name of the reserved provider.
func (s *Slot) Provider() string { return s.p.cfg.Name }

// InputBudget is the reserved provider's input budget (Provider.InputBudget).
func (s *Slot) InputBudget() int { return s.p.InputBudget() }

// MaxOutputTokens is the max_tokens the request will be sent with.
func (s *Slot) MaxOutputTokens() int { return s.maxOut }

// Release gives back a slot that will not be sent. The spacing stays where
// the reservation put it (one start interval is lost, never overrun).
func (s *Slot) Release() {
	if s.done {
		return
	}
	s.done = true
	s.p.release(0)
}

// SendError is a failed request. Stopped: the reply stopped the provider
// for a while (429, 401/403, model gone) and the stop was recorded (Until,
// Disabled as in ErrBudget); otherwise it failed in some other way (no
// reply, 5xx, cut off: ErrTruncated) and the next provider may be tried.
type SendError struct {
	Provider string
	Err      error
	Stopped  bool
	Until    time.Time
	Disabled bool
}

func (e *SendError) Error() string { return e.Provider + ": " + e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

// Send sends the request on the slot. Errors are *SendError, except a
// failure to record a stop in the state store (returned as it is: the step
// fails and is retried).
func (s *Slot) Send(ctx context.Context, msgs []Message) (*Response, error) {
	if s.done {
		return nil, errors.New("llm: slot already used")
	}
	s.done = true
	p := s.p
	start := time.Now()
	res, err := p.complete(ctx, msgs, s.maxOut)
	elapsed := time.Since(start)
	var he *httpError
	replied := err == nil || errors.As(err, &he) || errors.Is(err, ErrTruncated)
	if he != nil && he.verdict != nil {
		// Record the stop before the in-flight place is given back. The
		// other order left a moment where the provider was free and not
		// stopped yet, and a parallel map step reserved it again in
		// between (TestParallelFailuresRedistributed: a provider answering
		// 429 got a second chunk, 2026-12-08).
		now := time.Now()
		until, perr := p.lim.penalize(ctx, now, *he.verdict)
		p.release(elapsed)
		if perr != nil {
			return nil, perr
		}
		s.c.logStop(p, he, until, now)
		return nil, &SendError{Provider: p.cfg.Name, Err: err, Stopped: true, Until: until, Disabled: he.verdict.Kind == VerdictDisabled}
	}
	if replied {
		p.release(elapsed)
	} else {
		p.release(0)
	}
	if err != nil {
		// A failure the caller recovers from by trying another provider
		// (5xx, timeout, a 400 the parser does not stop on) used to leave
		// no trace at all unless every provider failed. One Info line:
		// it is not an operator problem yet (that is Warn, when the step
		// fails), but a provider failing often should be visible without
		// turning Debug on. Truncation is left to the caller, which logs
		// the split / step failure.
		if s.c.Log != nil && !errors.Is(err, ErrTruncated) && ctx.Err() == nil {
			args := []any{"provider", p.cfg.Name, "stage", s.stage,
				"took", elapsed.Round(time.Millisecond).String(), "err", err}
			if he != nil {
				args = append(args, "status", he.status)
			}
			s.c.Log.Info("llm request failed; another provider may be tried", args...)
		}
		return nil, &SendError{Provider: p.cfg.Name, Err: err}
	}
	res.Took = elapsed
	if err := p.lim.succeededSince(ctx, start); err != nil {
		return nil, err
	}
	if s.c.Log != nil {
		s.c.Log.Debug("llm reply", "provider", p.cfg.Name, "took", elapsed.Round(time.Millisecond).String(), "in", res.InTok, "out", res.OutTok)
	}
	return res, nil
}

// Reserve reserves the first provider in chain order that can take r now,
// by the rules of Complete. skip names providers to leave out (ones that
// already failed this request). With none free it returns *ErrBudget (when
// one will be), or ErrNoProvider when none may take r at all.
func (c *Chain) Reserve(ctx context.Context, r Request, skip map[string]bool) (*Slot, error) {
	return c.pick(ctx, r, skipNames(skip), 0)
}

// ReserveSmaller reserves the first provider in chain order that is free now
// and has room for at least minInput tokens of input, ignoring r's own size
// (EstInputTokens, NeedOutputTokens): the caller splits off a piece of r
// that fits the slot (Slot.InputBudget, Slot.MaxOutputTokens) and sends
// that. This is how a provider smaller than the head takes part
// (MODEL_ASSIGNMENT_DESIGN.md 2.5, asymmetric split).
func (c *Chain) ReserveSmaller(ctx context.Context, r Request, minInput int, skip map[string]bool) (*Slot, error) {
	if minInput < 1 {
		minInput = 1
	}
	return c.pick(ctx, r, skipNames(skip), minInput)
}

func skipNames(m map[string]bool) func(*Provider) bool {
	if len(m) == 0 {
		return nil
	}
	return func(p *Provider) bool { return m[p.cfg.Name] }
}

// pick walks the chain once and reserves the first provider that can take
// r now. With minInput > 0 the size test is "has room for minInput"
// instead of "fits r" (ReserveSmaller). Skipped providers (failed this
// request) count as free-but-unusable for the fallback estimate, as in the
// one-pass Complete of before.
func (c *Chain) pick(ctx context.Context, r Request, skip func(*Provider) bool, minInput int) (*Slot, error) {
	var earliest time.Time
	var busy []string
	var refused []string // why each provider may not take r (ErrNoProvider detail)
	allDisabled, stopped := true, 0
	// what the earlier unconditional providers offer (for the estimate)
	var primFree time.Time
	primRate, primN := 0.0, 0
	for _, p := range c.Providers {
		if r.RequireLocal && !p.cfg.Local {
			refused = append(refused, p.cfg.Name+": not local")
			continue
		}
		if !p.serves(r.Stage) {
			refused = append(refused, p.cfg.Name+": does not serve "+r.Stage)
			continue
		}
		if minInput > 0 {
			if minInput > p.InputBudget() {
				refused = append(refused, fmt.Sprintf("%s: input budget %d < %d", p.cfg.Name, p.InputBudget(), minInput))
				continue
			}
		} else {
			if r.EstInputTokens > p.InputBudget() {
				refused = append(refused, fmt.Sprintf("%s: input budget %d < est %d", p.cfg.Name, p.InputBudget(), r.EstInputTokens))
				continue
			}
			if r.NeedOutputTokens > 0 && r.NeedOutputTokens > p.cfg.MaxOutputTokens {
				refused = append(refused, fmt.Sprintf("%s: max output %d < need %d", p.cfg.Name, p.cfg.MaxOutputTokens, r.NeedOutputTokens))
				continue
			}
		}
		if t := p.cfg.UseWhenWaitOverSec; t > 0 && primN > 0 {
			now := time.Now()
			wait := time.Duration(0)
			if primFree.After(now) {
				wait = primFree.Sub(now)
			}
			if primRate > 0 {
				wait += time.Duration(float64(r.Backlog) / primRate * float64(time.Second))
			}
			if wait <= time.Duration(t)*time.Second {
				refused = append(refused, p.cfg.Name+": fallback, queue short")
				continue // short queue: wait for the earlier providers
			}
			if c.Log != nil {
				c.Log.Debug("llm fallback", "provider", p.cfg.Name, "est_wait", wait.Round(time.Second).String(), "backlog", r.Backlog)
			}
		}
		// note this provider's availability for later fallbacks' estimate
		markPrim := func(free time.Time) {
			if p.cfg.UseWhenWaitOverSec > 0 {
				return
			}
			primN++
			primRate += p.throughput()
			if primFree.IsZero() || free.Before(primFree) {
				primFree = free
			}
		}
		if skip != nil && skip(p) {
			markPrim(time.Now())
			allDisabled = false
			refused = append(refused, p.cfg.Name+": already failed this request")
			continue
		}
		maxOut := r.MaxOutputTokens
		if maxOut == 0 || maxOut > p.cfg.MaxOutputTokens {
			maxOut = p.cfg.MaxOutputTokens
		}
		in := r.EstInputTokens
		if minInput > 0 {
			in = p.InputBudget() // the piece is not cut yet: count the most it may carry
		}
		now := time.Now()
		ok, at := p.acquire(now)
		if !ok {
			markPrim(at)
			busy = append(busy, p.cfg.Name)
			stopped++
			allDisabled = false
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at
			}
			continue
		}
		ok, at, disabled, err := p.lim.reserve(ctx, now, in+maxOut, c.Log)
		if err != nil {
			p.release(0)
			return nil, err
		}
		if !ok {
			p.release(0)
			markPrim(at)
			busy = append(busy, p.cfg.Name)
			stopped++
			allDisabled = allDisabled && disabled
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at
			}
			continue
		}
		return &Slot{c: c, p: p, stage: r.Stage, maxOut: maxOut}, nil
	}
	if !earliest.IsZero() {
		return nil, &ErrBudget{RetryAt: earliest, Disabled: stopped > 0 && allDisabled, Busy: busy}
	}
	// The bare error left operators guessing which test refused the
	// request (2026-12-07: reduce inputs a few dozen tokens over every
	// budget looked like a provider outage). Name the request and each
	// provider's reason; errors.Is(err, ErrNoProvider) still holds.
	if len(refused) == 0 {
		refused = append(refused, "no providers configured")
	}
	return nil, fmt.Errorf("%w (stage=%s est_input=%d need_output=%d require_local=%v; %s)",
		ErrNoProvider, r.Stage, r.EstInputTokens, r.NeedOutputTokens, r.RequireLocal, strings.Join(refused, ", "))
}

// String describes a slot for logs.
func (s *Slot) String() string { return fmt.Sprintf("%s(max_tokens=%d)", s.p.cfg.Name, s.maxOut) }
