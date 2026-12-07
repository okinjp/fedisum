package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC) // 12:00 JST

func mustReserve(t *testing.T, l *limiter, now time.Time, toks int) {
	t.Helper()
	if ok, at, _, err := l.reserve(context.Background(), now, toks, nil); !ok || err != nil {
		t.Fatalf("reserve at %v: ok=%v at=%v err=%v", now, ok, at, err)
	}
}

func mustDeny(t *testing.T, l *limiter, now time.Time, toks int, want time.Time) {
	t.Helper()
	ok, at, _, err := l.reserve(context.Background(), now, toks, nil)
	if ok || err != nil || !at.Equal(want) {
		t.Fatalf("reserve at %v: ok=%v at=%v err=%v, want denied until %v", now, ok, at, err, want)
	}
}

// RPM spaces requests paceMargin*60/RPM seconds apart (GCRA with no
// burst; the margin keeps arrivals off the exact window boundary).
func TestRPMInterval(t *testing.T) {
	l := newLimiter(ProviderConfig{Name: "p", RPM: 2}) // 33 s apart
	mustReserve(t, l, t0, 1)
	mustDeny(t, l, t0.Add(10*time.Second), 1, t0.Add(33*time.Second))
	mustDeny(t, l, t0.Add(30*time.Second), 1, t0.Add(33*time.Second)) // the exact limit is not enough
	mustReserve(t, l, t0.Add(33*time.Second), 1)
	mustDeny(t, l, t0.Add(59*time.Second), 1, t0.Add(66*time.Second))
	// RPM above 60: sub-second spacing (Until keeps milliseconds)
	f := newLimiter(ProviderConfig{Name: "f", RPM: 600}) // 110 ms apart
	mustReserve(t, f, t0, 1)
	mustDeny(t, f, t0.Add(50*time.Millisecond), 1, t0.Add(110*time.Millisecond))
	mustReserve(t, f, t0.Add(110*time.Millisecond), 1)
}

// TPM holds the next request paceMargin*60*tokens/TPM seconds; the later
// of RPM and TPM wins.
func TestTPMInterval(t *testing.T) {
	l := newLimiter(ProviderConfig{Name: "p", RPM: 30, TPM: 1000})
	mustReserve(t, l, t0, 500) // RPM: +2.2s, TPM: +33s
	mustDeny(t, l, t0.Add(5*time.Second), 10, t0.Add(33*time.Second))
	mustReserve(t, l, t0.Add(33*time.Second), 10) // small: RPM's 2.2s is longer than TPM's 0.66s
	mustDeny(t, l, t0.Add(34*time.Second), 10, t0.Add(35200*time.Millisecond))
	// spacing lives in memory: it is not persisted
	if st := stateOf(t, l); st.Until != 0 {
		t.Errorf("RPM/TPM spacing was stored: %+v", st)
	}
	// a request bigger than TPM still goes, and holds the next one longer
	mustReserve(t, l, t0.Add(40*time.Second), 3000)
	mustDeny(t, l, t0.Add(41*time.Second), 10, t0.Add(238*time.Second)) // 40 + 1.1*180
}

// Midnight Pacific across the DST change (2026-11-01 02:00 PDT -> 01:00 PST).
func TestNextResetPacificDST(t *testing.T) {
	cases := []struct{ now, want time.Time }{
		{time.Date(2026, 10, 31, 19, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)}, // PDT -07
		{time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC), time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)},  // PST -08
		{time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC), time.Date(2026, 3, 9, 7, 0, 0, 0, time.UTC)},    // DST starts 03-08
	}
	for _, c := range cases {
		if got := nextReset(c.now, pacific); !got.Equal(c.want) {
			t.Errorf("nextReset(%v) = %v, want %v", c.now, got.UTC(), c.want)
		}
	}
}

func stateOf(t *testing.T, l *limiter) State {
	t.Helper()
	st, err := l.store.LoadLLMState(context.Background(), l.cfg.Name)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// The doubling itself: 60, 120, 240 ... capped at a day.
func TestBackoffSeries(t *testing.T) {
	want := []time.Duration{60, 120, 240, 480, 960, 1920, 3840, 7680, 15360, 30720, 61440, 86400, 86400}
	for i, w := range want {
		if got := backoff(time.Minute, i+1); got != w*time.Second {
			t.Errorf("fails %d: %v, want %v", i+1, got, w*time.Second)
		}
	}
	if got := backoff(5*time.Second, 2); got != 10*time.Second {
		t.Errorf("base 5s: %v", got)
	}
}

// Unexplained 429s back off from 60 s, doubling, but never past the next
// reset (reset_tz midnight, default UTC); a success resets the count.
func TestBackoffCappedAtReset(t *testing.T) {
	ctx := context.Background()
	l := newLimiter(ProviderConfig{Name: "p"})
	now := time.Date(2026, 11, 28, 23, 50, 0, 0, time.UTC)
	midnight := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	for i, w := range []time.Duration{60, 120, 240} {
		until, err := l.penalize(ctx, now, Verdict{Kind: VerdictUnknown})
		if err != nil {
			t.Fatal(err)
		}
		if got := until.Sub(now); got != w*time.Second {
			t.Fatalf("fail %d: wait %v, want %v", i+1, got, w*time.Second)
		}
		now = until // 23:51, 23:53, 23:57
	}
	until, _ := l.penalize(ctx, now, Verdict{Kind: VerdictUnknown}) // 480 s would pass midnight
	if !until.Equal(midnight) {
		t.Fatalf("4th: until %v, want reset %v", until, midnight)
	}
	if st := stateOf(t, l); st.Fails != 4 {
		t.Fatalf("fails %d", st.Fails)
	}
	// after the reset the doubling goes on (5th: 960 s), up to a day
	until, _ = l.penalize(ctx, midnight, Verdict{Kind: VerdictUnknown})
	if until.Sub(midnight) != 960*time.Second {
		t.Fatalf("5th: %v", until.Sub(midnight))
	}
	// a success clears the count: next unexplained 429 waits 60 s again
	if ok, _, _, _ := l.reserve(ctx, until, 1, nil); !ok {
		t.Fatal("reserve after wait")
	}
	if err := l.succeeded(ctx); err != nil {
		t.Fatal(err)
	}
	if st := stateOf(t, l); st.Fails != 0 {
		t.Fatalf("after success: %+v", st)
	}
	if u2, _ := l.penalize(ctx, until, Verdict{Kind: VerdictUnknown}); u2.Sub(until) != time.Minute {
		t.Errorf("after success: wait %v, want 1m", u2.Sub(until))
	}

	// reset_tz moves the cap: 08:58 JST, reset at 09:00 JST (00:00 UTC) vs Tokyo midnight
	jst, _ := time.LoadLocation("Asia/Tokyo")
	tk := newLimiter(ProviderConfig{Name: "tk", ResetTZ: "Asia/Tokyo", BackoffBaseSec: 3600})
	n := time.Date(2026, 11, 28, 23, 30, 0, 0, jst)
	if u, _ := tk.penalize(ctx, n, Verdict{Kind: VerdictUnknown}); !u.Equal(time.Date(2026, 11, 29, 0, 0, 0, 0, jst)) {
		t.Errorf("tokyo cap: %v", u)
	}
	// Gemini defaults to Pacific midnight
	g := newLimiter(ProviderConfig{Name: "g", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"})
	n = time.Date(2026, 11, 28, 7, 59, 0, 0, time.UTC) // 23:59 PST
	if u, _ := g.penalize(ctx, n, Verdict{Kind: VerdictUnknown}); !u.Equal(time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("gemini cap: %v", u)
	}

	// a known wait does not move the backoff counter; disabled is a day
	k := newLimiter(ProviderConfig{Name: "k"})
	_, _ = k.penalize(ctx, t0, Verdict{Kind: VerdictUntil, Until: t0.Add(7 * time.Second)})
	if st := stateOf(t, k); st.Fails != 0 || !fromSecs(st.Until).Equal(t0.Add(7*time.Second)) {
		t.Errorf("until verdict: %+v", st)
	}
	if u, _ := k.penalize(ctx, t0, Verdict{Kind: VerdictDisabled}); u.Sub(t0) != 24*time.Hour {
		t.Errorf("disabled: %v", u.Sub(t0))
	}
	// an earlier verdict never shortens a later block
	if u, _ := k.penalize(ctx, t0, Verdict{Kind: VerdictUntil, Until: t0.Add(time.Second)}); u.Sub(t0) != 24*time.Hour {
		t.Errorf("shortened: %v", u.Sub(t0))
	}
}

// countingStore counts state writes.
type countingStore struct {
	*memState
	updates int
}

func (c *countingStore) UpdateLLMState(ctx context.Context, p string, fn func(*State) error) error {
	c.updates++
	return c.memState.UpdateLLMState(ctx, p, fn)
}

// Successful requests write nothing; a 429 writes once; the first success
// after it writes once (fails back to 0); later successes write nothing.
func TestNoWriteOnSuccess(t *testing.T) {
	ctx := context.Background()
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != 200 {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	cs := &countingStore{memState: newMemState()}
	p := NewProvider(ProviderConfig{Name: "p", BaseURL: srv.URL, Model: "m", RPM: 6000}, "")
	ch := &Chain{Providers: []*Provider{p}}
	ch.UseState(cs)
	req := Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 5}
	send := func() error {
		time.Sleep(15 * time.Millisecond) // past the 10 ms RPM spacing
		_, err := ch.Complete(ctx, req)
		return err
	}
	for i := 0; i < 5; i++ {
		if err := send(); err != nil {
			t.Fatal(err)
		}
	}
	if cs.updates != 0 {
		t.Fatalf("successes wrote %d times", cs.updates)
	}
	status = 429
	if err := send(); err == nil {
		t.Fatal("want 429 error")
	}
	if cs.updates != 1 {
		t.Fatalf("429 wrote %d times", cs.updates)
	}
	_ = cs.memState.UpdateLLMState(ctx, "p", func(st *State) error { st.Until = 0; return nil }) // the wait has passed
	status = 200
	for i := 0; i < 3; i++ {
		if err := send(); err != nil {
			t.Fatal(err)
		}
	}
	if cs.updates != 2 {
		t.Fatalf("first success after 429 should write once, total %d", cs.updates)
	}
	if st := stateOf(t, p.lim); st.Fails != 0 {
		t.Errorf("fails %+v", st)
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGeminiParser(t *testing.T) {
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC) // 2026-11-27 19:00 PST
	midnightPT := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		file  string
		kind  VerdictKind
		until time.Time
	}{
		{"gemini_perday.json", VerdictUntil, midnightPT}, // retryDelay 34s ignored
		{"gemini_perday_openai.json", VerdictUntil, midnightPT},
		{"gemini_perminute.json", VerdictUntil, now.Add(17500 * time.Millisecond)},
		{"gemini_perminute_openai.json", VerdictUntil, now.Add(17500 * time.Millisecond)},
		{"gemini_limit0.json", VerdictDisabled, time.Time{}},
		{"gemini_bare_openai.json", VerdictUnknown, time.Time{}},
	}
	for _, c := range cases {
		v := GeminiParser{}.Parse429(now, http.Header{}, fixture(t, c.file))
		if v.Kind != c.kind || !v.Until.Equal(c.until) {
			t.Errorf("%s: %+v, want %v %v", c.file, v, c.kind, c.until)
		}
	}
	// a body without details falls back to Retry-After
	h := http.Header{"Retry-After": {"9"}}
	if v := (GeminiParser{}).Parse429(now, h, []byte("not json")); v.Kind != VerdictUntil || !v.Until.Equal(now.Add(9*time.Second)) {
		t.Errorf("fallback: %+v", v)
	}
}

func TestOpenAIParser(t *testing.T) {
	now := t0
	p := OpenAIParser{}
	cases := []struct {
		name  string
		h     http.Header
		kind  VerdictKind
		until time.Time
	}{
		{"seconds", http.Header{"Retry-After": {"120"}}, VerdictUntil, now.Add(2 * time.Minute)},
		{"http-date", http.Header{"Retry-After": {now.Add(90 * time.Second).Format(http.TimeFormat)}}, VerdictUntil, now.Add(90 * time.Second)},
		{"ms", http.Header{"Retry-After-Ms": {"1500"}}, VerdictUntil, now.Add(1500 * time.Millisecond)},
		{"reset tokens hit", http.Header{
			"X-Ratelimit-Remaining-Requests": {"12"}, "X-Ratelimit-Reset-Requests": {"2m59.56s"},
			"X-Ratelimit-Remaining-Tokens": {"0"}, "X-Ratelimit-Reset-Tokens": {"7.66s"}},
			VerdictUntil, now.Add(7660 * time.Millisecond)},
		{"reset longest", http.Header{"X-Ratelimit-Reset-Requests": {"1s"}, "X-Ratelimit-Reset-Tokens": {"6m0s"}}, VerdictUntil, now.Add(6 * time.Minute)},
		{"nothing", http.Header{}, VerdictUnknown, time.Time{}},
		{"garbage", http.Header{"Retry-After": {"soon"}}, VerdictUnknown, time.Time{}},
	}
	for _, c := range cases {
		v := p.Parse429(now, c.h, nil)
		if v.Kind != c.kind || !v.Until.Equal(c.until) {
			t.Errorf("%s: %+v, want %v %v", c.name, v, c.kind, c.until)
		}
	}
}

func TestMistralParser(t *testing.T) {
	now := t0
	p := MistralParser{}
	body := fixture(t, "mistral_1300.json")
	cases := []struct {
		name  string
		h     http.Header
		body  []byte
		kind  VerdictKind
		until time.Time
	}{
		{"free mode limit 0", http.Header{"X-Ratelimit-Limit-Req-Minute": {"0"}, "X-Ratelimit-Remaining-Req-Minute": {"0"}}, body, VerdictDisabled, time.Time{}},
		{"retry-after", http.Header{"Retry-After": {"30"}, "X-Ratelimit-Limit-Req-Minute": {"2"}, "X-Ratelimit-Remaining-Req-Minute": {"0"}}, body, VerdictUntil, now.Add(30 * time.Second)},
		{"minute window", http.Header{"X-Ratelimit-Limit-Req-Minute": {"2"}, "X-Ratelimit-Remaining-Req-Minute": {"0"}}, body, VerdictUntil, now.Add(time.Minute)},
		{"10-second window", http.Header{"X-Ratelimit-Limit-Req-10-Second": {"60"}, "X-Ratelimit-Remaining-Req-10-Second": {"0"}}, body, VerdictUntil, now.Add(10 * time.Second)},
		{"month spent", http.Header{"X-Ratelimit-Limit-Tokens-Month": {"1000000000"}, "X-Ratelimit-Remaining-Tokens-Month": {"0"}}, body, VerdictDisabled, time.Time{}},
		// captured from api.mistral.ai on 2026-11-28 (ministral-14b-latest, Free, 3rd request in a minute): no Retry-After
		{"real 429", http.Header{"X-Ratelimit-Limit-Req-Minute": {"2"}, "X-Ratelimit-Remaining-Req-Minute": {"0"}}, fixture(t, "mistral_1300_real.json"), VerdictUntil, now.Add(time.Minute)},
		{"no headers", http.Header{}, body, VerdictUnknown, time.Time{}},
		{"capacity", http.Header{}, fixture(t, "mistral_3505.json"), VerdictUnknown, time.Time{}},
	}
	for _, c := range cases {
		v := p.Parse429(now, c.h, c.body)
		if v.Kind != c.kind || !v.Until.Equal(c.until) {
			t.Errorf("%s: %+v, want %v %v", c.name, v, c.kind, c.until)
		}
	}
}

func TestParserAuto(t *testing.T) {
	cases := map[string]string{
		"https://generativelanguage.googleapis.com/v1beta/openai": "gemini",
		"https://api.mistral.ai/v1":                               "mistral",
		"https://api.groq.com/openai/v1":                          "openai",
		"http://127.0.0.1:11434/v1":                               "openai",
	}
	for u, want := range cases {
		if got := parserName(ProviderConfig{BaseURL: u}); got != want {
			t.Errorf("%s: %s, want %s", u, got, want)
		}
	}
	if got := parserName(ProviderConfig{BaseURL: "https://api.mistral.ai/v1", RateLimit: "openai"}); got != "openai" {
		t.Errorf("explicit: %s", got)
	}
	if err := ValidateConfig(ProviderConfig{Name: "x", BaseURL: "http://h/v1", Model: "m", RateLimit: "nope"}); err == nil {
		t.Error("unknown parser accepted")
	}
	if err := ValidateConfig(ProviderConfig{Name: "x", BaseURL: "http://h/v1", Model: "m", ResetTZ: "Mars/Olympus"}); err == nil {
		t.Error("bad tz accepted")
	}
	if err := ValidateConfig(ProviderConfig{Name: "x", BaseURL: "http://h/v1", Model: "m", RateLimit: "gemini", ResetTZ: "America/Los_Angeles"}); err != nil {
		t.Error(err)
	}
}

// End to end through Chain: a Gemini daily 429 stops the provider until
// Pacific midnight and the chain reports that time; 401 stops it for a day.
func TestChain429(t *testing.T) {
	ctx := context.Background()
	body := fixture(t, "gemini_perday_openai.json")
	gem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write(body)
	}))
	defer gem.Close()
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	defer denied.Close()
	calls := 0
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`))
	}))
	defer ok.Close()

	req := Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 5}
	g := NewProvider(ProviderConfig{Name: "gem", BaseURL: gem.URL, Model: "m", RateLimit: "gemini"}, "")
	d := NewProvider(ProviderConfig{Name: "bad", BaseURL: denied.URL, Model: "m"}, "")
	ch := &Chain{Providers: []*Provider{g, d}}
	_, err := ch.Complete(ctx, req)
	var b *ErrBudget
	if !errors.As(err, &b) {
		t.Fatalf("want ErrBudget, got %v", err)
	}
	want := nextReset(time.Now(), pacific)
	if !b.RetryAt.Equal(want) {
		t.Errorf("retry at %v, want next Pacific midnight %v", b.RetryAt, want)
	}
	if st := stateOf(t, d.lim); time.Until(fromSecs(st.Until)) < 23*time.Hour {
		t.Errorf("401 should stop for a day: %+v", st)
	}
	// both stopped: the next call sends nothing and falls through to a third provider
	o := NewProvider(ProviderConfig{Name: "ok", BaseURL: ok.URL, Model: "m"}, "")
	ch.Providers = append(ch.Providers, o)
	res, err := ch.Complete(ctx, req)
	if err != nil || res.Provider != "ok" || calls != 1 {
		t.Fatalf("fallback: %v %+v calls=%d", err, res, calls)
	}
}
