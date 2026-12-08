package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// adminConfig writes a config whose database is dbPath.
func adminConfig(t *testing.T, dbPath string) string {
	t.Helper()
	cfg := map[string]any{
		"base_url": "https://sum.example",
		"db":       dbPath,
		"providers": []map[string]any{
			{"name": "local", "base_url": "http://127.0.0.1:1/v1", "model": "m", "local": true},
		},
	}
	b, _ := json.Marshal(cfg)
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.DB.Close()
	return path
}

// status: exit 0 without a heartbeat (not recorded yet is no data), 0 with
// a fresh one, 2 with a stale one past the crit threshold, 2 without a
// database (and no file is created); -json is one valid document.
func TestAdminStatusExitCodes(t *testing.T) {
	ctx := context.Background()
	t.Setenv("FEDISUM_SECRET", "") // the admin commands do not need it
	db := newDB(t)
	cfg := adminConfig(t, db)
	var out, errOut bytes.Buffer
	if code := runAdmin(ctx, "status", []string{"-config", cfg}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "not recorded yet") {
		t.Fatalf("no heartbeat: %d\n%s\n%s", code, out.String(), errOut.String())
	}
	st, _ := store.Open(db)
	if err := st.SetHeartbeat(ctx, store.HeartbeatWorkKey, store.Heartbeat{Ms: store.Now(), Cmd: "serve"}); err != nil {
		t.Fatal(err)
	}
	st.DB.Close()
	out.Reset()
	if code := runAdmin(ctx, "status", []string{"-json", "-config", cfg}, &out, &errOut); code != 0 {
		t.Fatalf("healthy: %d\n%s\n%s", code, out.String(), errOut.String())
	}
	var s struct {
		Level    string `json:"level"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.Unmarshal(out.Bytes(), &s); err != nil || s.Level != "ok" || s.ExitCode != 0 {
		t.Fatalf("json: %v %+v\n%s", err, s, out.String())
	}
	// thresholds come from flags
	out.Reset()
	if code := runAdmin(ctx, "status", []string{"-config", cfg, "-work-warn", "1ns", "-work-crit", "2ns"}, &out, &errOut); code != 2 {
		t.Fatalf("crit threshold: %d\n%s", code, out.String())
	}

	missing := filepath.Join(t.TempDir(), "none.db")
	out.Reset()
	if code := runAdmin(ctx, "status", []string{"-json", "-config", adminConfig(t, missing)}, &out, io.Discard); code != 2 || !json.Valid(out.Bytes()) {
		t.Fatalf("missing db: %d\n%s", code, out.String())
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("status created the database")
	}
	if code := runAdmin(ctx, "status", []string{"-config", cfg, "-nosuchflag"}, io.Discard, io.Discard); code != 2 {
		t.Fatalf("bad flag: %d", code)
	}
}

// The work loop records its heartbeat (cmd, pid, version).
func TestWorkLoopHeartbeat(t *testing.T) {
	db := newDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	cfg := &config.Config{Retention: config.Retention{ResultDays: 7, RunMetaDays: 30, MaxRunHours: 24}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng := &pipeline.Engine{Store: st, LLM: &llm.Chain{}, Log: log}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	workLoop(ctx, eng, st, cfg, func() pipeline.Limits { return pipeline.Limits{RunsPerDay: 3} }, log, "work")
	hb, err := st.Heartbeats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w := hb[store.HeartbeatWorkKey]
	if w.Cmd != "work" || w.PID != os.Getpid() || w.Version != version || w.Ms == 0 || w.CleanMs == 0 {
		t.Fatalf("heartbeat: %+v", w)
	}
}

// Every admin command runs on an empty database, as a table and as JSON,
// and writes nothing; bad arguments exit 1.
func TestAdminCommands(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	cfg := adminConfig(t, db)
	before, _ := os.ReadFile(db)
	for _, args := range [][]string{
		{"runs"}, {"runs", "-state", "failed", "-since", "48h"}, {"llm"}, {"tokens"}, {"bot"}, {"accounts"}, {"accounts", "-host", "mi.example"},
		{"hosts"}, {"gc", "-dry-run"}, {"doctor"},
	} {
		for _, asJSON := range []bool{false, true} {
			a := append([]string{"-config", cfg}, args[1:]...)
			if asJSON {
				a = append(a, "-json")
			}
			var out, errOut bytes.Buffer
			code := runAdmin(ctx, args[0], a, &out, &errOut)
			if code != 0 && !(args[0] == "doctor" && code == 1) {
				t.Errorf("%v json=%v: exit %d\n%s%s", args, asJSON, code, out.String(), errOut.String())
			}
			if asJSON && !json.Valid(out.Bytes()) {
				t.Errorf("%v: not JSON:\n%s", args, out.String())
			}
		}
	}
	for _, args := range [][]string{{"runs", "show", "nope"}, {"runs", "bogus"}, {"accounts", "show", "@a@b"}, {"accounts", "show", "nobody"}, {"gc"}} {
		if code := runAdmin(ctx, args[0], append([]string{"-config", cfg}, args[1:]...), io.Discard, io.Discard); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	// flags after the positional arguments work too
	var out bytes.Buffer
	if code := runAdmin(ctx, "runs", []string{"show", "nope", "-config", cfg, "-json"}, &out, io.Discard); code != 1 {
		t.Errorf("interspersed flags: %d", code)
	}
	if after, _ := os.ReadFile(db); !bytes.Equal(before, after) {
		t.Error("an admin command changed the database file")
	}
}
