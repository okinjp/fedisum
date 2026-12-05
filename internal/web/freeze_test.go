package web

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// While frozen, pages are readable and changes get the 503 maintenance page.
func TestFrozen(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("x", 32)))
	s := &Server{Cfg: &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 1, MaxPeriodDays: 7}, Store: st, Box: box, Log: slog.Default()}
	h := s.Handler()
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("host=misskey.example&t=dark"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if err := st.SetMaintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/login", "/run", "/unregister", "/daily", "/logout", "/s/x/delete"} {
		rec := do("POST", p)
		if rec.Code != 503 || !strings.Contains(rec.Body.String(), "メンテナンス中") || rec.Header().Get("Retry-After") == "" {
			t.Errorf("POST %s: %d", p, rec.Code)
		}
	}
	if rec := do("GET", "/callback?session=x"); rec.Code != 503 {
		t.Errorf("callback: %d", rec.Code)
	}
	if rec := do("GET", "/"); rec.Code != 200 {
		t.Errorf("GET /: %d", rec.Code)
	}
	if rec := do("POST", "/theme"); rec.Code != 303 {
		t.Errorf("theme: %d", rec.Code)
	}
	if err := st.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if rec := do("POST", "/login"); rec.Code == 503 {
		t.Error("still 503 after unfreeze")
	}
}
