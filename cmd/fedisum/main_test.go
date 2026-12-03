package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
)

// The limits main hands to web / bot / addtoken follow a reload.
func TestPipelineLimitsFollowReload(t *testing.T) {
	t.Setenv("FEDISUM_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	p := filepath.Join(t.TempDir(), "c.json")
	body := func(days string) []byte {
		return []byte(`{"base_url":"https://sum.example","max_period_days":` + days + `,"providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true}]}`)
	}
	if err := os.WriteFile(p, body("7"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	live := config.NewLive(cfg)
	limits := func() pipeline.Limits { return pipelineLimits(live.Limits()) }
	if got := limits(); got != (pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 3}) {
		t.Fatalf("start: %+v", got)
	}
	if err := os.WriteFile(p, body("3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Reload(p); err != nil {
		t.Fatal(err)
	}
	if got := limits(); got != (pipeline.Limits{MaxPeriodDays: 3, RunsPerDay: 3}) {
		t.Errorf("after reload: %+v", got)
	}
	if got := Retention(cfg); got.Result == 0 { // restart-only settings stay on cfg
		t.Errorf("retention: %+v", got)
	}
}

// reloadOnSignal reloads once per signal and stops with its context.
func TestReloadOnSignal(t *testing.T) {
	t.Setenv("FEDISUM_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	p := filepath.Join(t.TempDir(), "c.json")
	write := func(extra string) {
		b := `{"base_url":"https://sum.example"` + extra + `,"providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true}]}`
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	live := config.NewLive(cfg)
	var mu sync.Mutex
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal)
	done := make(chan struct{})
	go func() { reloadOnSignal(ctx, sig, live, p, log); close(done) }()

	// hup sends one signal and waits until that reload has logged its
	// outcome (ERROR, or the final INFO line), so the file can change again
	logged := func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
	outcomes := func() int {
		out := logged()
		return strings.Count(out, "level=ERROR") + strings.Count(out, `msg="config reloaded"`)
	}
	hup := func() {
		t.Helper()
		n := outcomes()
		sig <- syscall.SIGHUP
		for i := 0; i < 400 && outcomes() == n; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		if outcomes() == n {
			t.Fatal("reload did not run")
		}
	}
	write(`,"max_period_days":4`)
	hup()
	if got := live.Limits().MaxPeriodDays; got != 4 {
		t.Fatalf("after reload: %d", got)
	}
	write(`,"max_period_days":-4`) // invalid: kept
	hup()
	if got := live.Limits().MaxPeriodDays; got != 4 {
		t.Fatalf("after invalid reload: %d", got)
	}
	write(`,"max_period_days":5,"listen":"0.0.0.0:1"`)
	hup()
	if got := live.Limits().MaxPeriodDays; got != 5 {
		t.Fatalf("after reload with a restart key: %d", got)
	}
	cancel()
	<-done
	out := logged()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "keys=[listen]") || strings.Contains(out, "0.0.0.0:1") {
		t.Errorf("log: %s", out)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
