package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
)

// Regression (leak audit 2026-12-08): the -wal file stayed at its
// high-water mark after a large write and its delete (journal_size_limit
// -1, no TRUNCATE checkpoint). Connections now carry journal_size_limit
// 64 MiB, and CheckpointWAL (the work loop runs it after Cleanup) brings
// the file back to 0 bytes.
func TestWALTruncatedAfterCleanup(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	var limit int64
	if err := s.DB.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil || limit != WALSizeLimit {
		t.Fatalf("journal_size_limit %d (%v), want %d", limit, err, int64(WALSizeLimit))
	}
	walSize := func() int64 {
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	big := strings.Repeat("x", 4000)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ { // ~8 MB of orphan intermediate rows
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES('gone',?,'n',0,'a',?)`, i, big); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cleanup(ctx, Retention{}); err != nil { // deletes the orphans
		t.Fatal(err)
	}
	if w := walSize(); w < 4<<20 {
		t.Fatalf("setup: wal only %d bytes", w)
	}
	if err := s.CheckpointWAL(ctx); err != nil {
		t.Fatal(err)
	}
	if w := walSize(); w != 0 {
		t.Errorf("wal after TRUNCATE checkpoint: %d bytes", w)
	}
}

// A checkpoint held back by a reader on another connection (a CLI export)
// is not an error: busy is reported in the pragma's result row.
func TestCheckpointWALWithReader(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	if err := s.SetKV(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	ro, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rtx, err := ro.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rtx.Rollback()
	var n int
	if err := rtx.QueryRow(`SELECT COUNT(*) FROM bot_state`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKV(ctx, "k", "w"); err != nil {
		t.Fatal(err)
	}
	// the checkpoint waits busy_timeout (5 s on Store connections) for the
	// reader; shortened here (one connection: MaxOpenConns 1)
	if _, err := s.DB.ExecContext(ctx, `PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckpointWAL(ctx); err != nil {
		t.Errorf("checkpoint with a reader: %v", err)
	}
}
