package llm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// A non-stop failure that another provider recovers from leaves one Info
// line (provider, stage, status), without the reply body; the success
// that follows stays at Debug.
func TestRecoveredFailureLogged(t *testing.T) {
	var n int32
	bad := server(500, `{"error":"you sent: SECRET-PROMPT-TEXT"}`, &n)
	defer bad.Close()
	good := server(200, okBody, &n)
	defer good.Close()
	var logs bytes.Buffer
	ch := &Chain{Providers: []*Provider{
		NewProvider(ProviderConfig{Name: "a", BaseURL: bad.URL, Model: "m"}, ""),
		NewProvider(ProviderConfig{Name: "b", BaseURL: good.URL, Model: "m"}, ""),
	}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	res, err := ch.Complete(context.Background(), Request{EstInputTokens: 10, Stage: StageMap})
	if err != nil || res.Provider != "b" {
		t.Fatalf("res %+v err %v", res, err)
	}
	out := logs.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "llm request failed") ||
		!strings.Contains(out, "provider=a") || !strings.Contains(out, "stage=map") ||
		!strings.Contains(out, "status=500") {
		t.Errorf("log: %s", out)
	}
	if strings.Contains(out, "SECRET") || strings.Contains(out, "llm reply") {
		t.Errorf("body or debug line leaked at info: %s", out)
	}
}

// ErrBudget names the providers that are pacing or stopped, for the
// deferral log line.
func TestErrBudgetNamesBusy(t *testing.T) {
	p := prov(ProviderConfig{Name: "slow", RPM: 2})
	ch := &Chain{Providers: []*Provider{p}}
	s, err := ch.Reserve(context.Background(), Request{EstInputTokens: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release()
	_, err = ch.Reserve(context.Background(), Request{EstInputTokens: 10}, nil)
	var b *ErrBudget
	if !errors.As(err, &b) || len(b.Busy) != 1 || b.Busy[0] != "slow" {
		t.Fatalf("busy: %+v err %v", b, err)
	}
}
