package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// migrate -dry-run reports and writes nothing (not even a new file);
// migrate creates / upgrades and reports the version; a database from a
// newer fedisum exits 1.
func TestRunMigrate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "m.db")
	var out bytes.Buffer
	if code := runMigrate(ctx, path, 0, true, &out); code != 0 || !strings.Contains(out.String(), "no database yet") {
		t.Fatalf("dry run, no file: %d\n%s", code, out.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dry run created the file: %v", err)
	}

	// a database from before schema versions
	dump, err := os.ReadFile(filepath.Join("..", "..", "internal", "store", "testdata", "upgrade_from_1a75ece.sql"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.SQLDB().Exec(string(dump)); err != nil {
		t.Fatal(err)
	}
	st.DB.Close()

	out.Reset()
	if code := runMigrate(ctx, path, 0, true, &out); code != 0 {
		t.Fatalf("dry run: %d\n%s", code, out.String())
	}
	for _, want := range []string{"schema version: none recorded", "target version: 8", "baseline: yes", "steps: 2 per-device tokens and Mastodon OAuth, 3 remove passive mode, 4 api tokens, 5 multi-source runs (ltl/both/group foundation), 6 group member targets on early version 5, 7 group link intent on sign-ins, 8 borrowed sessions of instant switching", "dry run: nothing written"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run lacks %q:\n%s", want, out.String())
		}
	}
	st, _ = store.Open(path)
	if v, err := st.DatabaseVersion(ctx); err != nil || v != 0 {
		t.Errorf("dry run wrote a version: %d %v", v, err)
	}
	st.DB.Close()

	out.Reset()
	if code := runMigrate(ctx, path, 0, false, &out); code != 0 || !strings.Contains(out.String(), "migrate: ok, schema version 8") {
		t.Fatalf("migrate: %d\n%s", code, out.String())
	}
	out.Reset()
	if code := runMigrate(ctx, path, 0, true, &out); code != 0 || !strings.Contains(out.String(), "schema version: 8\n") || !strings.Contains(out.String(), "baseline: no") {
		t.Errorf("dry run after: %d\n%s", code, out.String())
	}

	st, _ = store.Open(path)
	if _, err := st.DB.Exec(`UPDATE schema_meta SET version=999`); err != nil {
		t.Fatal(err)
	}
	st.DB.Close()
	for _, dry := range []bool{true, false} {
		out.Reset()
		if code := runMigrate(ctx, path, 0, dry, &out); code != 1 || !strings.Contains(out.String(), "newer fedisum") {
			t.Errorf("newer database (dry %v): %d\n%s", dry, code, out.String())
		}
	}
}
