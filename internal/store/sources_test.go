package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A version 4 database (runs without target/group_id, run_notes with
// the old primary key, run_quota without weight/kind) upgrades to
// version 5: columns and tables appear, timeline notes get the htl
// source key, quota weight mirrors counted, and the step itself is
// idempotent (a half-migrated MySQL database runs it again).
func TestStepSourcesFromV4(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "v4.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	// The version 4 shape of the tables step 5 touches, with data.
	// (Migrate's baseline creates the rest; schema_meta says 4, so only
	// step 5 runs.)
	for _, q := range []string{
		`CREATE TABLE schema_meta (id SMALLINT PRIMARY KEY, version INT NOT NULL, updated_ms BIGINT NOT NULL)`,
		`INSERT INTO schema_meta VALUES(1, 4, 1)`,
		`CREATE TABLE accounts (id VARCHAR(32) PRIMARY KEY, host VARCHAR(255) NOT NULL, remote_user_id VARCHAR(32) NOT NULL, username VARCHAR(128) NOT NULL, token_enc TEXT NOT NULL, settings_json TEXT NOT NULL, last_until_ms BIGINT, daily_hour SMALLINT, daily_last_ms BIGINT, api VARCHAR(16) NOT NULL DEFAULT 'misskey', created_ms BIGINT NOT NULL, UNIQUE (host, remote_user_id))`,
		"CREATE TABLE runs (id VARCHAR(32) PRIMARY KEY, account_id VARCHAR(32) NOT NULL, since_ms BIGINT NOT NULL, until_ms BIGINT NOT NULL, state VARCHAR(16) NOT NULL, `cursor` VARCHAR(64), next_ms BIGINT NOT NULL, attempts INT NOT NULL, error TEXT, public_id VARCHAR(32) UNIQUE, stats_json TEXT, result_json TEXT, trigger_kind VARCHAR(8) NOT NULL DEFAULT 'web', reply_note_id VARCHAR(32), reply_user_id VARCHAR(32), reply_acct VARCHAR(300), owner_key VARCHAR(300), active_key VARCHAR(300), lease_until BIGINT, lease_owner VARCHAR(32), dm_state VARCHAR(8), notice VARCHAR(16), lang VARCHAR(8), period_kind VARCHAR(12), finished_ms BIGINT, feed_short SMALLINT NOT NULL DEFAULT 0, created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL)",
		`CREATE TABLE run_notes (run_id VARCHAR(32) NOT NULL, note_id VARCHAR(32) NOT NULL, kind VARCHAR(8) NOT NULL, created_ms BIGINT NOT NULL, author_id VARCHAR(32) NOT NULL, norm_json TEXT NOT NULL, excluded VARCHAR(16), PRIMARY KEY (run_id, note_id, kind))`,
		`CREATE TABLE run_quota (run_id VARCHAR(32) PRIMARY KEY, owner_key VARCHAR(300) NOT NULL, created_ms BIGINT NOT NULL, counted SMALLINT NOT NULL)`,
		`INSERT INTO accounts VALUES('a1','h.example','u1','alice','enc','{}',NULL,NULL,NULL,'misskey',1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r1','a1',0,1,'mapping',0,0,1,1)`,
		`INSERT INTO run_notes VALUES('r1','n1','tl',1,'x','{}',NULL),('r1','n2','mention',1,'x','{}',NULL)`,
		`INSERT INTO run_quota VALUES('r1','h.example/u1',1,1),('r0','h.example/u1',1,0)`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.DatabaseVersion(ctx); v != SchemaVersion() {
		t.Errorf("version %d, want %d", v, SchemaVersion())
	}
	r, err := s.GetRun(ctx, "r1")
	if err != nil || r.Target != TargetHTL || r.GroupID != "" {
		t.Errorf("old run: %+v %v", r, err)
	}
	notes, err := s.Notes(ctx, "r1", "tl")
	if err != nil || len(notes) != 1 || notes[0].SourceKey != "htl" {
		t.Errorf("tl notes: %+v %v", notes, err)
	}
	mentions, err := s.Notes(ctx, "r1", "mention")
	if err != nil || len(mentions) != 1 || mentions[0].SourceKey != "" {
		t.Errorf("mentions: %+v %v", mentions, err)
	}
	pk, err := primaryKeyCols(ctx, s, s.DB, "run_notes")
	if err != nil || !slices.Equal(pk, []string{"run_id", "source_key", "note_id", "kind"}) {
		t.Errorf("run_notes pk %v %v", pk, err)
	}
	var w1, w0 int
	var kind string
	if err := s.DB.QueryRow(`SELECT weight, kind FROM run_quota WHERE run_id='r1'`).Scan(&w1, &kind); err != nil || w1 != 1 || kind != QuotaRun {
		t.Errorf("quota r1: weight %d kind %q %v", w1, kind, err)
	}
	if err := s.DB.QueryRow(`SELECT weight FROM run_quota WHERE run_id='r0'`).Scan(&w0); err != nil || w0 != 0 {
		t.Errorf("quota r0: weight %d %v", w0, err)
	}
	for _, table := range []string{"run_sources", "groups", "group_members"} {
		ok, err := tableExistsQ(ctx, s, s.DB, table)
		if err != nil || !ok {
			t.Errorf("table %s missing: %v", table, err)
		}
	}
	// The step again (idempotent), and Migrate again.
	if err := stepSources(ctx, s, s.DB); err != nil {
		t.Errorf("step again: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Errorf("migrate again: %v", err)
	}
	notes, _ = s.Notes(ctx, "r1", "tl")
	if len(notes) != 1 {
		t.Errorf("notes after re-step: %v", notes)
	}
}

// The same note id from two sources is two rows; quota weight is
// summed, and a weight-2 run needs two slots.
func TestSourceNotesAndQuotaWeight(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if err := s.CreateRun(ctx, Run{ID: "r", AccountID: "a1", Target: TargetBoth}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.RunSources(ctx, "r")
	if err != nil || len(rows) != 2 || rows[0].SourceKey != "htl" || rows[1].SourceKey != "ltl" {
		t.Errorf("both sources: %+v %v", rows, err)
	}
	err = s.PutNotes(ctx, "r", []RunNote{
		{NoteID: "n", SourceKey: "htl", Kind: "tl", CreatedMs: 1, AuthorID: "x", NormJSON: "{}"},
		{NoteID: "n", SourceKey: "ltl", Kind: "tl", CreatedMs: 2, AuthorID: "x", NormJSON: "{}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountNotes(ctx, "r", "tl"); n != 2 {
		t.Errorf("notes %d, want 2", n)
	}
	if n, _ := s.CountSourceNotes(ctx, "r", "ltl"); n != 1 {
		t.Errorf("ltl notes %d, want 1", n)
	}

	// weight: limit 3, a weight-2 run fits, another does not, a
	// weight-1 run still does.
	mk := func(id string, weight int) (*Run, bool, error) {
		return s.CreateRunOnce(ctx, Run{ID: id, AccountID: "a1", OwnerKey: "h/u", Weight: weight}, 3)
	}
	if _, created, err := mk("w2a", 2); err != nil || !created {
		t.Fatalf("w2a: %v %v", created, err)
	}
	// the first run is unfinished, so finish it to free the slot
	if err := s.Advance(ctx, "w2a", StateDone, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mk("w2b", 2); err == nil {
		t.Errorf("second weight-2 run accepted over the limit")
	} else if le, ok := err.(*LimitError); !ok || le.NextMs == 0 {
		t.Errorf("limit error: %v", err)
	}
	if _, created, err := mk("w1", 1); err != nil || !created {
		t.Errorf("weight-1 run: %v %v", created, err)
	}
	if used, _, err := s.QuotaUsage(ctx, "h/u", 3); err != nil || used != 3 {
		t.Errorf("used %d %v, want 3", used, err)
	}
	// a failed run returns its weight
	if _, err := s.Fail(ctx, "w1", "boom", Now(), 1); err != nil {
		t.Fatal(err)
	}
	if used, _, err := s.QuotaUsage(ctx, "h/u", 3); err != nil || used != 2 {
		t.Errorf("used after failure %d %v, want 2", used, err)
	}
}

// A v3 export (no version 5 tables or columns) imports into a version
// 5 database: source_key and weight are backfilled.
func TestImportV3Export(t *testing.T) {
	ctx := context.Background()
	src, _ := openTest(t)
	exec(t, src,
		`INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,created_ms) VALUES('a1','h.example','u1','alice','enc','{}',1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms) VALUES('r1','a1',0,1,'mapping',0,0,1,1)`,
		`INSERT INTO run_notes(run_id,source_key,note_id,kind,created_ms,author_id,norm_json) VALUES('r1','htl','n1','tl',1,'x','{}')`,
		`INSERT INTO run_sources(run_id,source_key,account_id,kind,state) VALUES('r1','htl','a1','htl','fetching')`,
	)
	if _, err := src.DB.Exec(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted,weight,kind) VALUES('r1','h.example/u1',?,1,1,'run')`, Now()); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := src.Export(ctx, &buf, ExportOptions{AppVersion: "test"}); err != nil {
		t.Fatal(err)
	}
	// Rewrite the v4 file as a v3 file: drop the new tables and columns.
	v3 := downgradeExport(t, buf.Bytes())
	dst, _ := openTest(t)
	st, err := dst.Import(ctx, bytes.NewReader(v3), ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Header.Version != 3 {
		t.Errorf("header version %d", st.Header.Version)
	}
	notes, err := dst.Notes(ctx, "r1", "tl")
	if err != nil || len(notes) != 1 || notes[0].SourceKey != "htl" {
		t.Errorf("imported notes: %+v %v", notes, err)
	}
	if used, _, err := dst.QuotaUsage(ctx, "h.example/u1", 3); err != nil || used != 1 {
		t.Errorf("imported quota used %d %v, want 1", used, err)
	}
	if r, err := dst.GetRun(ctx, "r1"); err != nil || r.Target != TargetHTL {
		t.Errorf("imported run: %+v %v", r, err)
	}
}

// downgradeExport rewrites a v4 export as a v3 one: the version 5
// tables and columns are removed, the header version becomes 3, and
// the footer's row counts and checksum are recomputed.
func downgradeExport(t *testing.T, file []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	dropTables := map[string]bool{"groups": true, "group_members": true, "run_sources": true}
	dropCols := map[string]map[string]bool{
		"runs":      {"target": true, "group_id": true},
		"run_notes": {"source_key": true},
		"run_quota": {"weight": true, "kind": true},
	}
	var out []string
	rows := map[string]int{}
	table := ""
	keep := []bool{} // per column of the current table
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		switch {
		case m["header"] != nil:
			var hd Header
			if err := json.Unmarshal(m["header"], &hd); err != nil {
				t.Fatal(err)
			}
			hd.Version = 3
			b, _ := json.Marshal(map[string]any{"header": hd})
			out = append(out, string(b))
		case m["table"] != nil:
			var tl tableLine
			if err := json.Unmarshal(m["table"], &tl); err != nil {
				t.Fatal(err)
			}
			table = tl.Name
			if dropTables[table] {
				continue
			}
			keep = keep[:0]
			var cols []string
			for _, c := range tl.Columns {
				k := !dropCols[table][c]
				keep = append(keep, k)
				if k {
					cols = append(cols, c)
				}
			}
			rows[table] = 0
			b, _ := json.Marshal(map[string]any{"table": tableLine{Name: table, Columns: cols}})
			out = append(out, string(b))
		case m["row"] != nil:
			if dropTables[table] {
				continue
			}
			var vals []json.RawMessage
			if err := json.Unmarshal(m["row"], &vals); err != nil {
				t.Fatal(err)
			}
			var kept []json.RawMessage
			for i, v := range vals {
				if keep[i] {
					kept = append(kept, v)
				}
			}
			rows[table]++
			b, _ := json.Marshal(map[string]any{"row": kept})
			out = append(out, string(b))
		case m["footer"] != nil:
			// appended below, after the checksum
		}
	}
	body := strings.Join(out, "\n") + "\n"
	sum := sha256.Sum256([]byte(body))
	fb, _ := json.Marshal(map[string]any{"footer": footer{Rows: rows, SHA256: hex.EncodeToString(sum[:])}})
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(body))
	zw.Write(append(fb, '\n'))
	zw.Close()
	return buf.Bytes()
}
