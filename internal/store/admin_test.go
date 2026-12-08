package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// OpenReadOnly creates nothing, refuses writes and reads what a running
// writer (WAL) committed.
func TestOpenReadOnly(t *testing.T) {
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "none.db")
	if _, err := OpenReadOnly(missing); err == nil {
		t.Fatal("opened a missing file")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("created %s", missing)
	}

	w, path := openTest(t)
	if err := w.SetHeartbeat(ctx, HeartbeatWorkKey, Heartbeat{Ms: 1000, Cmd: "serve", PID: 7}); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.DB.Close()
	if err := ro.SetKV(ctx, "x", "y"); err == nil {
		t.Error("read-only store wrote")
	}
	hb, err := ro.Heartbeats(ctx)
	if err != nil || hb[HeartbeatWorkKey].PID != 7 || hb[HeartbeatWorkKey].Cmd != "serve" {
		t.Fatalf("heartbeats %+v %v", hb, err)
	}
	// the writer keeps going while the reader is open
	if err := w.SetHeartbeat(ctx, HeartbeatBotOKKey, Heartbeat{Ms: 2000}); err != nil {
		t.Fatal(err)
	}
	if hb, err = ro.Heartbeats(ctx); err != nil || hb[HeartbeatBotOKKey].Ms != 2000 {
		t.Fatalf("after write: %+v %v", hb, err)
	}
	if _, err := w.DB.ExecContext(ctx, `INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight) VALUES('a','o',1,1,1),('b','o',2,1,1),('c','o',3,1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.ExecContext(ctx, `DELETE FROM run_quota WHERE run_id='a'`); err != nil {
		t.Fatal(err)
	}
	if n, err := ro.ApproxRows(ctx, "run_quota"); err != nil || n != 2 {
		t.Errorf("approx rows %d %v", n, err)
	}
	if _, err := ro.ApproxRows(ctx, "runs; DROP TABLE runs"); err == nil {
		t.Error("unknown table accepted")
	}
}

func TestApproxRowsSQL(t *testing.T) {
	if q := MySQL.approxRowsSQL("runs"); !strings.Contains(q, "information_schema.tables") || strings.Contains(q, "FROM runs") {
		t.Errorf("mysql: %s", q)
	}
	if q := PostgreSQL.rebind(PostgreSQL.approxRowsSQL("runs")); !strings.Contains(q, "pg_class") || !strings.Contains(q, "$1") {
		t.Errorf("postgres: %s", q)
	}
	if q := SQLite.approxRowsSQL("runs"); !strings.Contains(q, "rowid") || len(SQLite.approxRowsArgs("runs")) != 0 {
		t.Errorf("sqlite: %s", q)
	}
}

// The heartbeat keys belong to one server: export leaves them out.
func TestHeartbeatKeysLocal(t *testing.T) {
	for _, k := range []string{HeartbeatWorkKey, HeartbeatBotOKKey, HeartbeatBotErrKey} {
		if notExportedKeys[k] == "" {
			t.Errorf("%s is exported", k)
		}
	}
}
