package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// extra_body is merged into the request body as written (provider pinning
// for zero data retention, reasoning switches fedisum has no setting
// for), and fedisum's own keys always win over it.
func TestExtraBodyMerged(t *testing.T) {
	var body map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("body: %v", err)
		}
		_, _ = w.Write([]byte(okBody))
	}))
	defer s.Close()
	p := NewProvider(ProviderConfig{
		Name: "or-ds", BaseURL: s.URL, Model: "deepseek/deepseek-v4.1-flash-1017",
		JSONMode: true, ReasoningEffort: ReasoningOff, MaxOutputTokens: 3000,
		ExtraBody: map[string]any{
			"reasoning": map[string]any{"effort": "none"},
			"provider":  map[string]any{"order": []any{"sail-research"}, "allow_fallbacks": false, "zdr": true, "data_collection": "deny"},
			// reserved keys, as if validation had been skipped
			"model": "other", "max_tokens": 1, "stream": true, "reasoning_effort": "high",
		},
	}, "")
	ch := &Chain{Providers: []*Provider{p}}
	if _, err := ch.Complete(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "x"}}, EstInputTokens: 10, MaxOutputTokens: 3000,
	}); err != nil {
		t.Fatal(err)
	}
	prov, _ := body["provider"].(map[string]any)
	if prov["zdr"] != true || prov["allow_fallbacks"] != false {
		t.Errorf("provider pinning not merged: %v", body["provider"])
	}
	if re, _ := body["reasoning"].(map[string]any); re["effort"] != "none" {
		t.Errorf("reasoning not merged: %v", body["reasoning"])
	}
	if body["model"] != "deepseek/deepseek-v4.1-flash-1017" || body["max_tokens"] != float64(3000) {
		t.Errorf("core keys overridden: model=%v max_tokens=%v", body["model"], body["max_tokens"])
	}
	if _, ok := body["stream"]; ok {
		t.Errorf("stream leaked from extra_body")
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort leaked despite off: %v", body["reasoning_effort"])
	}
	if _, ok := body["response_format"]; !ok {
		t.Errorf("response_format missing with json_mode")
	}
}

func TestExtraBodyReservedKeysRefused(t *testing.T) {
	for _, k := range []string{"model", "messages", "temperature", "max_tokens", "response_format", "reasoning_effort", "stream"} {
		cfg := ProviderConfig{Name: "p", BaseURL: "https://example.invalid/v1", Model: "m",
			ExtraBody: map[string]any{k: 1}}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "extra_body") {
			t.Errorf("extra_body %q: err %v, want refusal", k, err)
		}
	}
	cfg := ProviderConfig{Name: "p", BaseURL: "https://example.invalid/v1", Model: "m",
		ExtraBody: map[string]any{"provider": map[string]any{"zdr": true}}}
	if err := ValidateConfig(cfg); err != nil {
		t.Errorf("provider pinning refused: %v", err)
	}
}

// 402 (balance / quota exhausted) stops the provider for a day like
// 401/403: the chain moves on, and later requests do not keep probing
// the empty provider.
func TestPaymentRequiredStopsForDay(t *testing.T) {
	var n402, nok int32
	empty := server(402, `{"error":"insufficient balance SECRET"}`, &n402)
	defer empty.Close()
	good := server(200, okBody, &nok)
	defer good.Close()
	ch := &Chain{Providers: []*Provider{
		NewProvider(ProviderConfig{Name: "ng-ds", BaseURL: empty.URL, Model: "m"}, "k"),
		NewProvider(ProviderConfig{Name: "or-ds", BaseURL: good.URL, Model: "m"}, "k"),
	}}
	res, err := ch.Complete(context.Background(), Request{EstInputTokens: 10})
	if err != nil || res.Provider != "or-ds" {
		t.Fatalf("want fallback to or-ds, got %+v err %v", res, err)
	}
	if _, err := ch.Complete(context.Background(), Request{EstInputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&n402) != 1 {
		t.Errorf("402 provider probed %d times, want 1 (stopped for a day)", n402)
	}
	// alone, it reports a disabled budget without leaking the body
	ch2 := &Chain{Providers: []*Provider{NewProvider(ProviderConfig{Name: "x", BaseURL: empty.URL, Model: "m"}, "k")}}
	_, err = ch2.Complete(context.Background(), Request{EstInputTokens: 10})
	var b *ErrBudget
	if !errors.As(err, &b) || !b.Disabled {
		t.Fatalf("want disabled ErrBudget, got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks body: %v", err)
	}
}
