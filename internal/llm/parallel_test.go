package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func prov(cfg ProviderConfig) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://127.0.0.1:1/v1"
	}
	if cfg.Model == "" {
		cfg.Model = "m"
	}
	return NewProvider(cfg, "")
}

// The head of a stage (first provider serving it, not a fallback) sizes
// its requests; smaller providers later in the chain do not shrink them.
func TestHeadSizing(t *testing.T) {
	mistral := prov(ProviderConfig{Name: "mistral-14b", RPM: 2, MaxInputTokens: 12000, MaxOutputTokens: 3000})
	groq := prov(ProviderConfig{Name: "groq-120b", RPM: 30, TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: 1500})
	groq20 := prov(ProviderConfig{Name: "groq-20b", RPM: 30, TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: 1500, Stages: []string{StageMap}})
	ch := &Chain{Providers: []*Provider{mistral, groq, groq20}}
	if in, out := ch.MaxInputTokensFor(false, StageMap), ch.MaxOutputTokensFor(false, StageMap); in != 12000 || out != 3000 {
		t.Errorf("map sizes %d / %d, want the head's 12000 / 3000", in, out)
	}
	if in := ch.MaxInputTokensFor(false, StageReduce); in != 12000 {
		t.Errorf("reduce size %d", in)
	}
	// Groq first: Groq's budget (min(5500, 8000-1500)) sizes everything
	rev := &Chain{Providers: []*Provider{groq, mistral}}
	if in := rev.MaxInputTokensFor(false, StageMap); in != 5500 {
		t.Errorf("groq head %d", in)
	}
	// a use_when_wait_over_sec fallback never sizes requests
	fb := prov(ProviderConfig{Name: "fb", MaxInputTokens: 30000, UseWhenWaitOverSec: 60})
	small := prov(ProviderConfig{Name: "small", MaxInputTokens: 4000})
	if h := (&Chain{Providers: []*Provider{fb, small}}).Head(false, StageMap); h != small {
		t.Errorf("head %v", h.cfg.Name)
	}
	if h := (&Chain{Providers: []*Provider{fb}}).Head(false, StageMap); h != fb {
		t.Error("only a fallback: it is the head")
	}
	// RequireLocal: the first local provider, wherever it sits
	local := prov(ProviderConfig{Name: "local", Local: true, MaxInputTokens: 5000, MaxOutputTokens: 1000})
	lc := &Chain{Providers: []*Provider{mistral, local}}
	if in, out := lc.MaxInputTokensFor(true, StageMap), lc.MaxOutputTokensFor(true, StageMap); in != 5000 || out != 1000 {
		t.Errorf("local sizes %d / %d", in, out)
	}
	if (&Chain{Providers: []*Provider{mistral}}).MaxInputTokensFor(true, StageMap) != 0 {
		t.Error("no local provider: 0")
	}
}

// Complete (and Reserve) pass over providers a request does not fit:
// input over their budget, or a reply that needs more output than their
// max_output_tokens.
func TestFitSkipsSmallProviders(t *testing.T) {
	var big, small int
	bs, ss := okServer(t, &big), okServer(t, &small)
	b := NewProvider(ProviderConfig{Name: "big", BaseURL: bs.URL, Model: "m", MaxInputTokens: 12000, MaxOutputTokens: 3000}, "")
	s := NewProvider(ProviderConfig{Name: "small", BaseURL: ss.URL, Model: "m", MaxInputTokens: 5500, MaxOutputTokens: 1500}, "")
	ch := &Chain{Providers: []*Provider{s, b}} // small first: it would win if it fit
	ctx := context.Background()
	if r, err := ch.Complete(ctx, Request{EstInputTokens: 9000}); err != nil || r.Provider != "big" {
		t.Fatalf("input: %v %+v", err, r)
	}
	if r, err := ch.Complete(ctx, Request{EstInputTokens: 2000, NeedOutputTokens: 2500}); err != nil || r.Provider != "big" {
		t.Fatalf("output: %v %+v", err, r)
	}
	if r, err := ch.Complete(ctx, Request{EstInputTokens: 2000, NeedOutputTokens: 1500}); err != nil || r.Provider != "small" {
		t.Fatalf("fits small: %v %+v", err, r)
	}
	if _, err := ch.Complete(ctx, Request{EstInputTokens: 20000}); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("fits nobody: %v", err)
	}
	if big != 2 || small != 1 {
		t.Errorf("calls big=%d small=%d", big, small)
	}
}

// When the providers that fit are busy, ReserveSmaller offers a free
// smaller one with room for at least minInput tokens.
func TestReserveSmaller(t *testing.T) {
	ctx := context.Background()
	big := prov(ProviderConfig{Name: "big", RPM: 2, MaxInputTokens: 12000, MaxOutputTokens: 3000})
	small := prov(ProviderConfig{Name: "small", RPM: 30, TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: 1500, Stages: []string{StageMap}})
	ch := &Chain{Providers: []*Provider{big, small}}
	req := Request{EstInputTokens: 10000, NeedOutputTokens: 2500, Stage: StageMap}
	s, err := ch.Reserve(ctx, req, nil)
	if err != nil || s.Provider() != "big" {
		t.Fatalf("first: %v", err)
	}
	s.Release()
	var b *ErrBudget
	if _, err := ch.Reserve(ctx, req, nil); !errors.As(err, &b) || time.Until(b.RetryAt) < 25*time.Second {
		t.Fatalf("big is paced: %v", err)
	}
	p, err := ch.ReserveSmaller(ctx, req, 1000, nil)
	if err != nil || p.Provider() != "small" || p.InputBudget() != 5500 || p.MaxOutputTokens() != 1500 {
		t.Fatalf("smaller: %v %v", err, p)
	}
	p.Release()
	// TPM counted the full budget: small is paced too now
	if _, err := ch.ReserveSmaller(ctx, req, 1000, nil); !errors.As(err, &b) {
		t.Fatalf("small paced: %v", err)
	}
	// room for minInput is required; skip leaves a provider out
	if _, err := (&Chain{Providers: []*Provider{prov(ProviderConfig{Name: "tiny", MaxInputTokens: 800})}}).ReserveSmaller(ctx, req, 1000, nil); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("too small: %v", err)
	}
	other := prov(ProviderConfig{Name: "other", MaxInputTokens: 6000})
	if _, err := (&Chain{Providers: []*Provider{other}}).ReserveSmaller(ctx, req, 1000, map[string]bool{"other": true}); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("skipped: %v", err)
	}
	// RequireLocal holds for pieces too
	if _, err := ch.ReserveSmaller(ctx, Request{RequireLocal: true, Stage: StageMap}, 10, nil); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("local only: %v", err)
	}
}

// An unpaced (local) provider takes one request at a time; a paced one as
// many as its reply time covers start intervals, at most maxPerProvider.
func TestFlightCap(t *testing.T) {
	ctx := context.Background()
	local := prov(ProviderConfig{Name: "local", Local: true})
	ch := &Chain{Providers: []*Provider{local}}
	s, err := ch.Reserve(ctx, Request{EstInputTokens: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var b *ErrBudget
	if _, err := ch.Reserve(ctx, Request{EstInputTokens: 10}, nil); !errors.As(err, &b) || b.Disabled {
		t.Fatalf("second request to a busy local provider: %v", err)
	}
	s.Release()
	if s2, err := ch.Reserve(ctx, Request{EstInputTokens: 10}, nil); err != nil {
		t.Fatalf("after release: %v", err)
	} else {
		s2.Release()
	}

	paced := prov(ProviderConfig{Name: "p", RPM: 600}) // 100 ms apart
	if paced.flightCap() != 1 {
		t.Error("no reply measured yet: 1")
	}
	paced.release(350 * time.Millisecond) // replies take 3.5 intervals
	if c := paced.flightCap(); c != 4 {
		t.Errorf("cap %d, want 4", c)
	}
	paced.fl.ema = 10 * time.Second
	if c := paced.flightCap(); c != maxPerProvider {
		t.Errorf("cap %d, want the maximum", c)
	}
	tpm := prov(ProviderConfig{Name: "g", RPM: 30, TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: 1500})
	if iv := tpm.interval(); iv != 57750*time.Millisecond { // 52.5 s at the limit, paced by 1.1
		t.Errorf("tpm interval %v", iv)
	}
	tpm.release(10 * time.Second) // Groq answers well within its spacing
	if c := tpm.flightCap(); c != 1 {
		t.Errorf("groq cap %d", c)
	}
}

func TestFanout(t *testing.T) {
	m := func(name string, rpm int, stages ...string) *Provider {
		return prov(ProviderConfig{Name: name, RPM: rpm, Stages: stages})
	}
	local := prov(ProviderConfig{Name: "l", Local: true})
	for _, c := range []struct {
		ps       []*Provider
		parallel int
		want     int
	}{
		{[]*Provider{local}, 0, 1},
		{[]*Provider{m("a", 2)}, 0, 4},
		{[]*Provider{m("a", 2)}, 1, 1},
		{[]*Provider{local, m("a", 2), m("b", 2), m("c", 30)}, 0, MaxFanout},
		{[]*Provider{local, m("a", 2), m("b", 2)}, 3, 3},
		{[]*Provider{local, m("r", 2, StageReduce)}, 0, 1}, // reduce-only providers do not count
	} {
		if got := (&Chain{Providers: c.ps}).Fanout(c.parallel); got != c.want {
			t.Errorf("fanout(%d providers, parallel %d) = %d, want %d", len(c.ps), c.parallel, got, c.want)
		}
	}
}

// A success of a request that was in flight when this process recorded a
// stop does not reset the stop's backoff counter.
func TestSuccessDuringStop(t *testing.T) {
	ctx := context.Background()
	l := newLimiter(ProviderConfig{Name: "p"})
	start := time.Now()
	if _, err := l.penalize(ctx, start.Add(time.Millisecond), Verdict{Kind: VerdictUnknown}); err != nil {
		t.Fatal(err)
	}
	if err := l.succeededSince(ctx, start); err != nil {
		t.Fatal(err)
	}
	if st := stateOf(t, l); st.Fails != 1 {
		t.Errorf("older request's success cleared the counter: %+v", st)
	}
	if err := l.succeededSince(ctx, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if st := stateOf(t, l); st.Fails != 0 {
		t.Errorf("newer request's success should clear: %+v", st)
	}
}

// Slot.Send: a 429 records the stop (SendError.Stopped) and frees the
// in-flight place; the next Reserve reports the stop's time.
func TestSlotSendStop(t *testing.T) {
	ctx := context.Background()
	var n int32
	s := server(429, `{}`, &n)
	defer s.Close()
	p := NewProvider(ProviderConfig{Name: "p", BaseURL: s.URL, Model: "m", BackoffBaseSec: 120}, "")
	ch := &Chain{Providers: []*Provider{p}}
	slot, err := ch.Reserve(ctx, Request{EstInputTokens: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = slot.Send(ctx, []Message{{Role: "user", Content: "x"}})
	var se *SendError
	if !errors.As(err, &se) || !se.Stopped || time.Until(se.Until) < 100*time.Second || p.InFlight() != 0 {
		t.Fatalf("send: %v inflight=%d", err, p.InFlight())
	}
	var b *ErrBudget
	if _, err := ch.Reserve(ctx, Request{EstInputTokens: 1}, nil); !errors.As(err, &b) || !b.RetryAt.Equal(se.Until) {
		t.Fatalf("reserve after the stop: %v", err)
	}
	if _, err := slot.Send(ctx, nil); err == nil {
		t.Error("a slot is sent once")
	}
}

// reduce: 14b first, then 120b, whichever is free first; never both (no
// hedging), and never 120b for an input that does not fit it (it waits for
// 14b rather than dropping topics).
func TestReduceOrder(t *testing.T) {
	ctx := context.Background()
	var a, b int
	as, bs := okServer(t, &a), okServer(t, &b)
	m14 := NewProvider(ProviderConfig{Name: "mistral-14b", BaseURL: as.URL, Model: "m", RPM: 2, MaxInputTokens: 12000, MaxOutputTokens: 3000}, "")
	g120 := NewProvider(ProviderConfig{Name: "groq-120b", BaseURL: bs.URL, Model: "m", RPM: 30, TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: 1500}, "")
	g20 := NewProvider(ProviderConfig{Name: "groq-20b", BaseURL: bs.URL, Model: "m", Stages: []string{StageMap}}, "")
	ch := &Chain{Providers: []*Provider{m14, g120, g20}}
	red := func(est int) (*Response, error) {
		return ch.Complete(ctx, Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: est, Stage: StageReduce})
	}
	if r, err := red(4000); err != nil || r.Provider != "mistral-14b" {
		t.Fatalf("first: %v %+v", err, r)
	}
	if r, err := red(4000); err != nil || r.Provider != "groq-120b" {
		t.Fatalf("14b paced: %v %+v", err, r)
	}
	var eb *ErrBudget
	if _, err := red(8000); !errors.As(err, &eb) {
		t.Fatalf("too big for 120b: should wait for 14b: %v", err)
	}
	if a != 1 || b != 1 {
		t.Errorf("calls 14b=%d groq=%d (each request goes to one provider)", a, b)
	}
}

// ErrNoProvider names the request and why each provider refused it, so a
// deterministic refusal (input over every budget, local required but none
// configured) is diagnosable from the log line alone.
func TestNoProviderDetail(t *testing.T) {
	ch := &Chain{Providers: []*Provider{
		prov(ProviderConfig{Name: "mistral-14b", MaxInputTokens: 12000, MaxOutputTokens: 3000}),
		prov(ProviderConfig{Name: "groq-20b", MaxInputTokens: 5500, Stages: []string{StageMap}}),
	}}
	_, err := ch.Reserve(context.Background(), Request{EstInputTokens: 12092, Stage: StageReduce}, nil)
	if !errors.Is(err, ErrNoProvider) {
		t.Fatalf("err %v, want ErrNoProvider", err)
	}
	for _, want := range []string{"stage=reduce", "est_input=12092", "mistral-14b: input budget 12000 < est 12092", "groq-20b: does not serve reduce"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q lacks %q", err, want)
		}
	}
	_, err = ch.Reserve(context.Background(), Request{EstInputTokens: 100, Stage: StageReduce, RequireLocal: true}, nil)
	if !errors.Is(err, ErrNoProvider) || !strings.Contains(err.Error(), "require_local=true") || !strings.Contains(err.Error(), "mistral-14b: not local") {
		t.Errorf("require local: %v", err)
	}
}

// probeState is a state store that reports, at the moment a stop is being
// written, how many requests the provider still has in flight.
type probeState struct {
	*memState
	p        *Provider
	inflight chan int
}

func (s *probeState) UpdateLLMState(ctx context.Context, name string, fn func(*State) error) error {
	select {
	case s.inflight <- s.p.InFlight():
	default:
	}
	return s.memState.UpdateLLMState(ctx, name, fn)
}

// A stop (429) is recorded while the request still holds its in-flight
// place: there is no moment where the provider is free and not stopped, in
// which a parallel map step could reserve it again
// (pipeline TestParallelFailuresRedistributed was flaky on that, 2026-12-08).
func TestStopRecordedBeforeRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}`))
	}))
	t.Cleanup(srv.Close)
	p := NewProvider(ProviderConfig{Name: "a", BaseURL: srv.URL, Model: "m", RPM: 6000}, "")
	ch := &Chain{Providers: []*Provider{p}}
	st := &probeState{memState: newMemState(), p: p, inflight: make(chan int, 1)}
	ch.UseState(st)
	ctx := context.Background()
	slot, err := ch.Reserve(ctx, Request{Stage: StageMap}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = slot.Send(ctx, []Message{{Role: "system", Content: "s"}, {Role: "user", Content: "u"}})
	var se *SendError
	if !errors.As(err, &se) || !se.Stopped {
		t.Fatalf("want a stop: %v", err)
	}
	select {
	case n := <-st.inflight:
		if n != 1 {
			t.Errorf("in flight while the stop was written: %d, want 1 (the place was given back first)", n)
		}
	default:
		t.Fatal("the stop was not written")
	}
	if p.InFlight() != 0 {
		t.Errorf("place not given back: %d", p.InFlight())
	}
	var b *ErrBudget
	if _, err := ch.Reserve(ctx, Request{Stage: StageMap}, nil); !errors.As(err, &b) || time.Until(b.RetryAt) < 50*time.Minute {
		t.Errorf("stopped provider reserved again: %v", err)
	}
}
