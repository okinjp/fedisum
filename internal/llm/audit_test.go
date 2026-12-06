package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func server(status int, body string, calls *int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

const okBody = `{"choices":[{"message":{"content":"{}"}}]}`

// Provider error bodies never reach error texts (which end up in logs,
// runs.error and pages): only the status and the classification.
func TestErrorBodyNotKept(t *testing.T) {
	var n int32
	s := server(500, `{"error":"you sent: SECRET-PROMPT-TEXT"}`, &n)
	defer s.Close()
	ch := &Chain{Providers: []*Provider{NewProvider(ProviderConfig{Name: "p", BaseURL: s.URL, Model: "m"}, "")}}
	_, err := ch.Complete(context.Background(), Request{EstInputTokens: 10})
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "http 500") {
		t.Fatalf("error: %v", err)
	}
	s2 := server(200, `not json SECRET`, &n)
	defer s2.Close()
	ch = &Chain{Providers: []*Provider{NewProvider(ProviderConfig{Name: "p", BaseURL: s2.URL, Model: "m"}, "")}}
	if _, err := ch.Complete(context.Background(), Request{EstInputTokens: 10}); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("decode error: %v", err)
	}
}

// 401 on every provider: ErrBudget with Disabled (the requester is told
// once), and the stop is logged as a warning without the body. A success
// after the stop clears Disabled.
func TestDisabledBudget(t *testing.T) {
	var n401, nok int32
	bad := server(401, `{"error":"invalid key SECRET"}`, &n401)
	defer bad.Close()
	var logs bytes.Buffer
	ch := &Chain{Providers: []*Provider{NewProvider(ProviderConfig{Name: "a", BaseURL: bad.URL, Model: "m"}, "k")},
		Log: slog.New(slog.NewTextHandler(&logs, nil))}
	_, err := ch.Complete(context.Background(), Request{EstInputTokens: 10})
	var b *ErrBudget
	if !errors.As(err, &b) || !b.Disabled {
		t.Fatalf("want disabled ErrBudget, got %v", err)
	}
	if !strings.Contains(logs.String(), "stopped for a day") || strings.Contains(logs.String(), "SECRET") {
		t.Errorf("log: %s", logs.String())
	}
	// next request: the stored stop says disabled without calling
	_, err = ch.Complete(context.Background(), Request{EstInputTokens: 10})
	if !errors.As(err, &b) || !b.Disabled || atomic.LoadInt32(&n401) != 1 {
		t.Fatalf("stored stop: %v calls=%d", err, n401)
	}
	// a second provider that is only rate limited: not "disabled"
	rl := server(429, `{}`, &nok)
	defer rl.Close()
	ch.Providers = append(ch.Providers, NewProvider(ProviderConfig{Name: "b", BaseURL: rl.URL, Model: "m"}, ""))
	_, err = ch.Complete(context.Background(), Request{EstInputTokens: 10})
	if !errors.As(err, &b) || b.Disabled {
		t.Fatalf("mixed stops must not be disabled: %v", err)
	}
	// the stop passes, the key works again: Disabled is cleared
	p := ch.Providers[0]
	_ = p.lim.store.UpdateLLMState(context.Background(), "a", func(st *State) error { st.Until = 1; return nil })
	good := server(200, okBody, &nok)
	defer good.Close()
	p.cfg.BaseURL = good.URL
	if _, err := ch.Complete(context.Background(), Request{EstInputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	st, _ := p.lim.store.LoadLLMState(context.Background(), "a")
	if st.Disabled {
		t.Error("disabled not cleared by a success")
	}
}

// corruptStore returns an undecodable state.
type corruptStore struct{ memState }

func (c *corruptStore) LoadLLMState(ctx context.Context, p string) (State, error) {
	return ParseState("{not json")
}

// A corrupt stored state is logged and treated as empty, not a permanent stop.
func TestCorruptStateWarns(t *testing.T) {
	var n int32
	s := server(200, okBody, &n)
	defer s.Close()
	var logs bytes.Buffer
	ch := &Chain{Providers: []*Provider{NewProvider(ProviderConfig{Name: "p", BaseURL: s.URL, Model: "m"}, "")},
		Log: slog.New(slog.NewTextHandler(&logs, nil))}
	ch.UseState(&corruptStore{memState{m: map[string]string{}}})
	if _, err := ch.Complete(context.Background(), Request{EstInputTokens: 10}); err != nil {
		t.Fatalf("corrupt state must not stop the provider: %v", err)
	}
	if !strings.Contains(logs.String(), "unreadable") {
		t.Errorf("no warning: %s", logs.String())
	}
	if _, err := ParseState("{x"); !errors.Is(err, ErrCorruptState) {
		t.Errorf("ParseState error: %v", err)
	}
	m := newMemState()
	m.m["p"] = "{x"
	if err := m.UpdateLLMState(context.Background(), "p", func(st *State) error { st.Fails = 2; return nil }); err != nil || !strings.Contains(m.m["p"], `"fails":2`) {
		t.Errorf("update over corrupt state: %v %q", err, m.m["p"])
	}
}

// Chunk input budget from TPM (spec §13): tpm − max_output_tokens.
func TestInputBudgetFromTPM(t *testing.T) {
	p := NewProvider(ProviderConfig{Name: "g", BaseURL: "http://x", Model: "m", TPM: 8000, MaxOutputTokens: 1500, MaxInputTokens: 12000}, "")
	if b := p.InputBudget(); b != 6500 {
		t.Errorf("budget %d", b)
	}
	q := NewProvider(ProviderConfig{Name: "l", BaseURL: "http://x", Model: "m", Local: true, MaxInputTokens: 5000, TimeoutSec: 600}, "")
	if b := q.InputBudget(); b != 5000 {
		t.Errorf("no tpm: %d", b)
	}
	tiny := NewProvider(ProviderConfig{Name: "t", BaseURL: "http://x", Model: "m", TPM: 1000, MaxOutputTokens: 1500}, "")
	if b := tiny.InputBudget(); b != 6000 {
		t.Errorf("tpm below max_output is ignored: %d", b)
	}
	// Groq gpt-oss-120b (2026-12-06): output 2500 keeps the input budget at
	// min(5500, 8000-2500) = 5500, the same as with 1500; 3000 would cut it
	// to 5000.
	for out, want := range map[int]int{1500: 5500, 2500: 5500, 3000: 5000} {
		g := NewProvider(ProviderConfig{Name: "groq-120b", BaseURL: "https://api.groq.com/openai/v1", Model: "openai/gpt-oss-120b", TPM: 8000, MaxInputTokens: 5500, MaxOutputTokens: out}, "")
		if b := g.InputBudget(); b != want {
			t.Errorf("groq max_output_tokens %d: budget %d, want %d", out, b, want)
		}
	}
	ch := &Chain{Providers: []*Provider{p, q}}
	// the head (first provider) sizes requests, not the smallest budget
	if m := ch.MaxInputTokens(false); m != 6500 {
		t.Errorf("chain head %d", m)
	}
	if m := ch.MaxInputTokens(true); m != 5000 {
		t.Errorf("local only %d", m)
	}
	if d := ch.MaxTimeout(); d != 600*time.Second {
		t.Errorf("max timeout %v", d)
	}
	// a request larger than a provider's budget skips it
	var n int32
	s := server(200, okBody, &n)
	defer s.Close()
	p.cfg.BaseURL = s.URL
	if _, err := (&Chain{Providers: []*Provider{p}}).Complete(context.Background(), Request{EstInputTokens: 7000}); err == nil || n != 0 {
		t.Errorf("oversized request sent: %v %d", err, n)
	}
}

type fixedParser struct{ d time.Duration }

func (f fixedParser) Parse429(now time.Time, _ http.Header, _ []byte) Verdict {
	return Verdict{Kind: VerdictUntil, Until: now.Add(f.d), Reason: "fixed"}
}

func TestRegisterAndSetParser(t *testing.T) {
	RegisterRateLimitParser("fixed-test", fixedParser{time.Hour})
	cfg := ProviderConfig{Name: "f", BaseURL: "http://x/v1", Model: "m", RateLimit: "fixed-test"}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var n int32
	s := server(429, `{}`, &n)
	defer s.Close()
	cfg.BaseURL = s.URL
	p := NewProvider(cfg, "")
	_, err := (&Chain{Providers: []*Provider{p}}).Complete(context.Background(), Request{EstInputTokens: 1})
	var b *ErrBudget
	if !errors.As(err, &b) || time.Until(b.RetryAt) < 59*time.Minute {
		t.Fatalf("registered parser not used: %v", err)
	}
	p2 := NewProvider(ProviderConfig{Name: "g", BaseURL: s.URL, Model: "m"}, "")
	p2.SetRateLimitParser(fixedParser{2 * time.Hour})
	_, err = (&Chain{Providers: []*Provider{p2}}).Complete(context.Background(), Request{EstInputTokens: 1})
	if !errors.As(err, &b) || time.Until(b.RetryAt) < 119*time.Minute {
		t.Fatalf("SetRateLimitParser not used: %v", err)
	}
}
