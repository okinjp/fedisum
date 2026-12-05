package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
