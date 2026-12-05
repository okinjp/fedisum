package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	return st
}

// export writes a 0600 file; import accepts it only with every key id the
// file names, warns about a different base_url, and the tokens open there.
func TestExportImportKeys(t *testing.T) {
	ctx := context.Background()
	oldM, newM := []byte(strings.Repeat("o", 32)), []byte(strings.Repeat("n", 32))
	oldBox, _ := secret.New(oldM)
	src := openStore(t)
	enc, _ := oldBox.Seal("tok")
	legacy, _ := oldBox.Seal("tok2")
	legacy = legacy[strings.LastIndexByte(legacy, '.')+1:]
	for i, e := range []string{enc, legacy} {
		if _, err := src.UpsertAccount(ctx, store.Account{ID: "a" + string(rune('0'+i)), Host: "h", RemoteUserID: string(rune('0' + i)), Username: "u", TokenEnc: e}); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	path := filepath.Join(t.TempDir(), "dump.jsonl.gz")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := export(ctx, src, oldBox, &config.Config{BaseURL: "https://old.example"}, path, log); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("export file mode: %v %v", fi.Mode(), err)
	}

	// a server with only the new key refuses: it could not open the tokens
	newBox, _ := secret.New(newM)
	dst := openStore(t)
	cfg := &config.Config{BaseURL: "https://new.example"}
	if err := importDB(ctx, dst, newBox, cfg, path, store.ImportOptions{}, log); err == nil || !strings.Contains(err.Error(), secret.KID(oldM)) {
		t.Fatalf("missing key accepted: %v", err)
	}
	// with the old key as PREVIOUS it imports (then rekey moves the values)
	both, _ := secret.New(newM, oldM)
	if err := importDB(ctx, dst, both, cfg, path, store.ImportOptions{}, log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "base_url differs") {
		t.Errorf("no base_url warning:\n%s", logs.String())
	}
	a, err := dst.GetAccount(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := both.Open(a.TokenEnc); err != nil || p != "tok2" {
		t.Errorf("legacy token after import: %q %v", p, err)
	}
	if err := export(ctx, src, oldBox, cfg, "", log); err == nil {
		t.Error("export without -o")
	}
}

func TestFreezeCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := store.Run{ID: "r1", AccountID: "a", UntilMs: 1, OwnerKey: "o", State: store.StateQueued}
	if err := st.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimDueRun(ctx, store.ClaimOptions{Owner: "w", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if err := freeze(ctx, st, true, 10*time.Millisecond, nil, log); err == nil || !strings.Contains(err.Error(), "1 run steps") {
		t.Errorf("busy freeze: %v", err)
	}
	if on, _ := st.Maintenance(ctx); !on {
		t.Error("not frozen after a timed-out wait")
	}
	if err := st.Release(ctx, "r1", "w"); err != nil {
		t.Fatal(err)
	}
	msg := "21時に再開します https://status.example/"
	if err := freeze(ctx, st, true, time.Second, &msg, log); err != nil {
		t.Errorf("idle freeze: %v", err)
	}
	if err := freeze(ctx, st, true, time.Second, nil, log); err != nil { // again without -message: kept
		t.Fatal(err)
	}
	if m, _ := st.MaintenanceInfo(ctx); m.Message != msg {
		t.Errorf("message %q", m.Message)
	}
	long := strings.Repeat("長", store.MaxMaintenanceMessage+1)
	if err := freeze(ctx, st, true, time.Second, &long, log); err == nil {
		t.Error("201-character message accepted")
	}
	if m, _ := st.MaintenanceInfo(ctx); m.Message != msg {
		t.Errorf("a refused message changed the stored one: %q", m.Message)
	}
	empty := ""
	if err := freeze(ctx, st, true, time.Second, &empty, log); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.MaintenanceInfo(ctx); !m.On || m.Message != "" {
		t.Errorf("-message \"\" should delete it: %+v", m)
	}
	_ = freeze(ctx, st, true, time.Second, &msg, log)
	if err := freeze(ctx, st, false, 0, nil, log); err != nil {
		t.Fatal(err)
	}
	if on, _ := st.Maintenance(ctx); on {
		t.Error("still frozen")
	}
	if v, _ := st.GetKV(ctx, store.MaintenanceMessageKey); v != "" {
		t.Error("unfreeze kept the message")
	}
}
