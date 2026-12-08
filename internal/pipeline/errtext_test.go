package pipeline_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// recordLog keeps every record's message, level and attributes.
type recordLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *recordLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordLog) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *recordLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordLog) WithGroup(string) slog.Handler      { return h }

// Regression (leak audit 2026-12-08): a server's 8 MiB error.message went
// whole into runs.error and into the Warn "step failed" line on every
// attempt. Now runs.error and Info-and-above lines carry at most 200 runes
// of it; the full text (at most apierr.MaxDetail) is logged at Debug only.
func TestHugeServerErrorBounded(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.f.failMsg = strings.Repeat("ぬ", 3<<20) // 9 MiB of 3-byte runes, cut by the 16 MiB read limit only
	e.f.fail("/api/notes/timeline", -1, 500, "INTERNAL_ERROR")
	h := &recordLog{}
	e.eng.Log = slog.New(h)
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateFailed {
		t.Fatalf("state %s", r.State)
	}
	if n := utf8.RuneCountInString(r.Error.String); n > store.MaxErrorRunes+1 || strings.Count(r.Error.String, "ぬ") > apierr.MaxSnippet {
		t.Errorf("runs.error: %d runes, %d of the message", n, strings.Count(r.Error.String, "ぬ"))
	}
	debug := 0
	for _, rec := range h.recs {
		rec.Attrs(func(a slog.Attr) bool {
			v := a.Value.String()
			if rec.Level >= slog.LevelInfo && strings.Count(v, "ぬ") > apierr.MaxSnippet {
				t.Errorf("%s %q: attr %s carries %d runes of the server text", rec.Level, rec.Message, a.Key, strings.Count(v, "ぬ"))
			}
			if rec.Level < slog.LevelInfo && a.Key == "text" {
				debug++
				if len(v) > apierr.MaxDetail+len("…") || len(v) < apierr.MaxDetail/2 {
					t.Errorf("debug text %d bytes", len(v))
				}
			}
			return true
		})
	}
	if debug == 0 {
		t.Error("the full text is not logged at Debug")
	}
}

// Store.Fail and Defer cap any error text (the backstop).
func TestStoreCapsRunError(t *testing.T) {
	e := newEnv(t, envOpt{})
	e.botRun("r1", base.Add(-time.Hour), base, store.PeriodSinceLast)
	if _, err := e.st.Fail(e.ctx, "r1", strings.Repeat("é", 1<<20), store.Now(), 5); err != nil {
		t.Fatal(err)
	}
	r, _ := e.st.GetRun(e.ctx, "r1")
	if n := utf8.RuneCountInString(r.Error.String); n != store.MaxErrorRunes+1 {
		t.Errorf("Fail: %d runes", n)
	}
	if err := e.st.Defer(e.ctx, "r1", store.Now(), strings.Repeat("x", 1<<20)); err != nil {
		t.Fatal(err)
	}
	r, _ = e.st.GetRun(e.ctx, "r1")
	if n := utf8.RuneCountInString(r.Error.String); n != store.MaxErrorRunes+1 {
		t.Errorf("Defer: %d runes", n)
	}
}
