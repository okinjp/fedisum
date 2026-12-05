package bot

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// While frozen the bot reads no mentions; after unfreeze it handles them.
func TestPollFrozen(t *testing.T) {
	ctx := context.Background()
	f := &fake{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	c := misskey.New(host, "bottok")
	c.Scheme = "http"
	st, _ := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := &Bot{Client: c, Host: host, Store: st, BaseURL: "https://sum.example", Log: slog.Default(),
		Limits: pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 2}}
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMaintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.mention("m001", "alice", "alice", nil, "@sum まとめ", false)
	if n, err := b.Poll(ctx); err != nil || n != 0 || len(f.posts) != 0 {
		t.Fatalf("frozen poll: %d %v posts %d", n, err, len(f.posts))
	}
	if cur, _ := st.GetKV(ctx, cursorKey); cur != "0" {
		t.Errorf("cursor moved while frozen: %q", cur)
	}
	if err := st.SetMaintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Poll(ctx); err != nil || n != 1 || len(f.posts) != 1 {
		t.Fatalf("after unfreeze: %d %v posts %d", n, err, len(f.posts))
	}
}
