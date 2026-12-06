package web

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The summary saved by fedisum 1a75ece (store/testdata) opens for its owner
// after the upgrade, and for nobody else.
func TestSummaryFrom1a75ece(t *testing.T) {
	ctx := context.Background()
	dump, err := os.ReadFile(filepath.Join("..", "store", "testdata", "upgrade_from_1a75ece.sql"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "up.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	if _, err := st.DB.SQLDB().Exec(string(dump)); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// the fixture's secrets were sealed with this key
	box, _ := secret.New([]byte(strings.Repeat("x", 32)))
	s := &Server{Cfg: &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 3, MaxPeriodDays: 7},
		Store: st, Box: box, Log: slog.Default()}
	if a, err := st.GetAccount(ctx, "acc-old"); err != nil {
		t.Fatal(err)
	} else if tok, err := box.Open(a.TokenEnc); err != nil || tok != "old-token" {
		t.Errorf("token sealed by the old version: %q %v", tok, err)
	}
	e := &webEnv{t: t, ctx: ctx, st: st, box: box, s: s, h: s.Handler()}

	// sessions are made by this version's login (an old cookie may need
	// a new sign-in, see UPGRADING.md)
	if err := st.CreateWebSession(ctx, "sess-up", "acc-old", time.Hour); err != nil {
		t.Fatal(err)
	}
	owner := &http.Cookie{Name: cookieName, Value: box.Sign("sess-up")}
	rec := e.do("GET", "/s/pub-old", nil, nil, owner)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "旧版で作ったまとめ") || !strings.Contains(rec.Body.String(), "旧版の話題") {
		t.Fatalf("owner: %d\n%s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", "/s/pub-old", nil, nil); rec.Code != 401 {
		t.Errorf("anonymous: %d", rec.Code)
	}
}
