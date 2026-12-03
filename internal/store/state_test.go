package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

func okLLM() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
}

func openMigrated(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// farResetTZ is a zone whose next midnight is more than an hour away, so
// backoff tests are not cut short by the reset cap.
func farResetTZ() string {
	for _, z := range []string{"UTC", "Etc/GMT-12"} {
		loc, _ := time.LoadLocation(z)
		n := time.Now().In(loc)
		if time.Until(time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, loc)) > time.Hour {
			return z
		}
	}
	return "UTC"
}

// A Gemini daily 429 is stored: a new process (reopened database) does not
// send until Pacific midnight. RPM spacing is not stored.
func TestStatePersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(429)
		fmt.Fprint(w, `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"20"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}]`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "state.db")
	cfg := llm.ProviderConfig{Name: "gem", BaseURL: srv.URL, Model: "m", RateLimit: "gemini", RPM: 1}
	req := llm.Request{Messages: []llm.Message{{Role: "user", Content: "x"}}, EstInputTokens: 5}
	pacific, _ := time.LoadLocation("America/Los_Angeles")
	n := time.Now().In(pacific)
	midnight := time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, pacific)

	for i := 0; i < 2; i++ { // two "processes"
		s := openMigrated(t, path)
		ch := &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(cfg, "")}}
		ch.UseState(s)
		var b *llm.ErrBudget
		if _, err := ch.Complete(ctx, req); !errors.As(err, &b) || !b.RetryAt.Equal(midnight) {
			t.Fatalf("process %d: %v (want retry at %v)", i+1, err, midnight)
		}
		s.DB.Close()
	}
	if hits != 1 {
		t.Errorf("provider called %d times; the second process should not send", hits)
	}
	s := openMigrated(t, path)
	defer s.DB.Close()
	var raw string
	_ = s.DB.QueryRow(`SELECT state FROM llm_state WHERE provider='gem'`).Scan(&raw)
	st, err := s.LoadLLMState(ctx, "gem")
	if err != nil || st.Fails != 0 || !time.UnixMilli(int64(st.Until*1000)).Equal(midnight) {
		t.Errorf("stored %s: %v %+v", raw, err, st)
	}
}

// A 429's wait and the backoff count are stored, so the next process does
// not hammer the provider either; a success clears the count.
func TestBackoffPersists(t *testing.T) {
	ctx := context.Background()
	limited := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited {
			w.WriteHeader(429) // no hints: backoff
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "b.db")
	cfg := llm.ProviderConfig{Name: "p", BaseURL: srv.URL, Model: "m", ResetTZ: farResetTZ()}
	req := llm.Request{Messages: []llm.Message{{Role: "user", Content: "x"}}, EstInputTokens: 5}

	s := openMigrated(t, path)
	ch := &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(cfg, "")}}
	ch.UseState(s)
	var b *llm.ErrBudget
	if _, err := ch.Complete(ctx, req); !errors.As(err, &b) {
		t.Fatalf("want budget error, got %v", err)
	}
	if w := time.Until(b.RetryAt); w < 55*time.Second || w > 61*time.Second {
		t.Errorf("first backoff %v, want ~60s", w)
	}
	s.DB.Close()

	s = openMigrated(t, path) // restart
	defer s.DB.Close()
	ch2 := &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(cfg, "")}}
	ch2.UseState(s)
	if _, err := ch2.Complete(ctx, req); !errors.As(err, &b) || time.Until(b.RetryAt) < 50*time.Second {
		t.Fatalf("new process should honor the stored wait: %v", err)
	}
	// simulate the wait having passed: the second unexplained 429 waits 120s
	err := s.UpdateLLMState(ctx, "p", func(st *llm.State) error { st.Until = 0; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch2.Complete(ctx, req); !errors.As(err, &b) || time.Until(b.RetryAt) < 115*time.Second {
		t.Fatalf("second backoff: %v", err)
	}
	if st, _ := s.LoadLLMState(ctx, "p"); st.Fails != 2 {
		t.Fatalf("fails %+v", st)
	}
	_ = s.UpdateLLMState(ctx, "p", func(st *llm.State) error { st.Until = 0; return nil })
	limited = false
	if _, err := ch2.Complete(ctx, req); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.LoadLLMState(ctx, "p"); st.Fails != 0 {
		t.Errorf("success should reset fails: %+v", st)
	}
}

// Two connections (as two processes would open) updating the same provider
// at once lose no update.
func TestStateConcurrentStores(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "c.db")
	a := openMigrated(t, path)
	defer a.DB.Close()
	b := openMigrated(t, path)
	defer b.DB.Close()
	const per = 100
	var wg sync.WaitGroup
	errs := make(chan error, 4*per)
	for _, s := range []*Store{a, b, a, b} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := s.UpdateLLMState(ctx, "shared", func(st *llm.State) error {
					st.Fails++
					st.Until += 0.5
					return nil
				}); err != nil {
					errs <- err
					return
				}
			}
		}(s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	st, err := a.LoadLLMState(ctx, "shared")
	if err != nil || st.Fails != 4*per || st.Until != 2*per {
		t.Fatalf("lost updates: %v %+v", err, st)
	}
}

// Databases from 2026-11-27 lose llm_usage / llm_blocks on Migrate.
func TestMigrateDropsOldUsageTables(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	for _, q := range []string{
		`CREATE TABLE llm_usage (provider VARCHAR(64) NOT NULL, at_ms BIGINT NOT NULL, tokens INT NOT NULL)`,
		`CREATE INDEX llm_usage_at ON llm_usage (provider, at_ms)`,
		`CREATE TABLE llm_blocks (provider VARCHAR(64) PRIMARY KEY, until_ms BIGINT NOT NULL)`,
		`INSERT INTO llm_usage VALUES ('p', 1, 1)`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('llm_usage','llm_blocks','llm_usage_at')`).Scan(&n)
	if n != 0 {
		t.Errorf("%d old objects left", n)
	}
	if err := s.UpdateLLMState(ctx, "p", func(st *llm.State) error { st.Until = 1.5; return nil }); err != nil {
		t.Fatal(err)
	}
	var raw string
	_ = s.DB.QueryRow(`SELECT state FROM llm_state WHERE provider='p'`).Scan(&raw)
	if raw != `{"until":1.5}` {
		t.Errorf("stored JSON %s", raw)
	}
}
