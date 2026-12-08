package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func okServer(t *testing.T, calls *int) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// A use_when_wait_over_sec provider is used only when the queue would wait
// longer than its threshold on the earlier providers; stages limit
// providers to steps.
func TestConditionalFallback(t *testing.T) {
	ctx := context.Background()
	var pc, fc int
	ps, fs := okServer(t, &pc), okServer(t, &fc)
	prim := NewProvider(ProviderConfig{Name: "14b", BaseURL: ps.URL, Model: "m", RPM: 2}, "")
	fb := NewProvider(ProviderConfig{Name: "8b", BaseURL: fs.URL, Model: "m", RPM: 2, Stages: []string{StageMap}, UseWhenWaitOverSec: 300}, "")
	ch := &Chain{Providers: []*Provider{prim, fb}}
	if !ch.HasConditional() {
		t.Fatal("HasConditional")
	}
	req := func(stage string, backlog int) (*Response, error) {
		return ch.Complete(ctx, Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 5, Stage: stage, Backlog: backlog})
	}
	if r, err := req(StageMap, 1); err != nil || r.Provider != "14b" {
		t.Fatalf("first: %v %+v", err, r)
	}
	// primary paced 30 s; 3 queued → ~30 s + 90 s < 300 s: wait
	_, err := req(StageMap, 3)
	var b *ErrBudget
	if !errors.As(err, &b) || fc != 0 {
		t.Fatalf("short queue should wait: %v fc=%d", err, fc)
	}
	// 20 queued → ~30 s + 600 s > 300 s: fallback
	if r, err := req(StageMap, 20); err != nil || r.Provider != "8b" {
		t.Fatalf("long queue: %v %+v", err, r)
	}
	// reduce never goes to a map-only provider
	fb.lim.paceUntil = time.Time{}
	if _, err := req(StageReduce, 100); !errors.As(err, &b) || fc != 1 {
		t.Fatalf("reduce: %v fc=%d", err, fc)
	}
	if ch.MaxOutputTokensFor(false, StageReduce) != 1500 {
		t.Error("MaxOutputTokensFor")
	}
}

// A model that no longer exists stops the provider for a day and the next
// one takes over.
func TestModelGone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		gone   bool
	}{
		{400, `{"object":"error","message":"Invalid model: ministral-14b-2410","type":"invalid_model","code":"1500"}`, true},
		{404, `{"error":{"code":"model_not_found"}}`, true},
		{400, `{"error":"max_tokens too large"}`, false},
	} {
		gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		var calls int
		ok := okServer(t, &calls)
		g := NewProvider(ProviderConfig{Name: "old", BaseURL: gone.URL, Model: "m"}, "")
		o := NewProvider(ProviderConfig{Name: "ok", BaseURL: ok.URL, Model: "m"}, "")
		ch := &Chain{Providers: []*Provider{g, o}}
		res, err := ch.Complete(ctx, Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 5})
		if err != nil || res.Provider != "ok" {
			t.Fatalf("%d: %v", tc.status, err)
		}
		st := stateOf(t, g.lim)
		if stopped := time.Until(fromSecs(st.Until)) > 23*time.Hour && st.Disabled; stopped != tc.gone {
			t.Errorf("%d %s: stopped=%v", tc.status, tc.body, stopped)
		}
		gone.Close()
	}
}

// With no rpm / tpm on the head (a flat-rate hosted provider), the wait
// estimate rests on its measured reply time: a reserve gated at 30 s
// stays shut while the head is merely busy with a short queue, opens
// when the queue is long, and opens when the head is stopped. Gating
// every reserve this way makes the chain order a true fallback order
// under parallel map dispatch, instead of spreading chunks over the
// reserves (2026-12-08, model-eval provider chain proposal).
func TestConditionalFallbackUnpacedHead(t *testing.T) {
	ctx := context.Background()
	var headCalls, fbCalls int32
	head := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&headCalls, 1)
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(okBody))
	}))
	defer head.Close()
	fbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&fbCalls, 1)
		_, _ = w.Write([]byte(okBody))
	}))
	defer fbSrv.Close()
	mk := func(headURL string) *Chain {
		return &Chain{Providers: []*Provider{
			NewProvider(ProviderConfig{Name: "syn-ds", BaseURL: headURL, Model: "m", MaxInputTokens: 12000, MaxOutputTokens: 3000}, ""),
			NewProvider(ProviderConfig{Name: "ng-ds", BaseURL: fbSrv.URL, Model: "m", MaxInputTokens: 12000, MaxOutputTokens: 3000, UseWhenWaitOverSec: 30}, ""),
		}}
	}
	req := func(backlog int) Request {
		return Request{Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 100, Stage: StageMap, Backlog: backlog}
	}
	ch := mk(head.URL)
	// one reply through the head, so its reply time is measured (~200 ms,
	// throughput ~5 requests/s)
	if r, err := ch.Complete(ctx, req(1)); err != nil || r.Provider != "syn-ds" {
		t.Fatalf("warm-up: %v %+v", err, r)
	}
	slot, err := ch.Reserve(ctx, req(1), nil)
	if err != nil || slot.Provider() != "syn-ds" {
		t.Fatalf("reserve head: %v %v", slot, err)
	}
	done := make(chan error, 1)
	go func() { _, err := slot.Send(ctx, req(1).Messages); done <- err }()
	time.Sleep(50 * time.Millisecond) // head in flight: busy, not stopped
	var b *ErrBudget
	if _, err := ch.Reserve(ctx, req(1), nil); !errors.As(err, &b) {
		t.Fatalf("short queue while head busy: want ErrBudget, got %v", err)
	}
	if atomic.LoadInt32(&fbCalls) != 0 {
		t.Fatalf("reserve used on a short queue: %d calls", fbCalls)
	}
	// a long queue: 1000 queued at ~5/s is ~200 s of wait, over the gate
	slot2, err := ch.Reserve(ctx, req(1000), nil)
	if err != nil || slot2.Provider() != "ng-ds" {
		t.Fatalf("long queue: want ng-ds, got %v %v", slot2, err)
	}
	slot2.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// head stopped (429, first backoff 60 s > gate): the reserve opens
	rl := server(429, `{}`, &headCalls)
	defer rl.Close()
	if r, err := mk(rl.URL).Complete(ctx, req(1)); err != nil || r.Provider != "ng-ds" {
		t.Fatalf("head stopped: want ng-ds, got %+v err %v", r, err)
	}
}
