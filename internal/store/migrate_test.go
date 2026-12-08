package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// openFixture opens a new SQLite database loaded with testdata/name (a
// schema + rows dump), without migrating it.
func openFixture(t *testing.T, name string) *Store {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(t.TempDir(), "up.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	if _, err := s.DB.SQLDB().Exec(string(b)); err != nil {
		t.Fatal(err)
	}
	return s
}

// sqliteSchema is the schema as SQLite stores it, to compare before/after.
func sqliteSchema(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.DB.Query(`SELECT type || ' ' || name || ' ' || COALESCE(sql,'') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		b.WriteString(l + "\n")
	}
	return b.String()
}

func metaRow(t *testing.T, s *Store) (v int, ms int64) {
	t.Helper()
	if err := s.DB.QueryRow(`SELECT version, updated_ms FROM schema_meta WHERE id=1`).Scan(&v, &ms); err != nil {
		t.Fatal(err)
	}
	return v, ms
}

// A database written by fedisum 1a75ece (2026-12-05, the last release
// without schema versions; testdata/mkfixture_1a75ece made it with that
// version's store API) upgrades to the baseline, and what it held reads
// with the current API.
func TestUpgradeFrom1a75ece(t *testing.T) {
	ctx := context.Background()
	s := openFixture(t, "upgrade_from_1a75ece.sql")

	p, err := s.PlanMigration(ctx)
	if err != nil || p.Current != 0 || !p.Baseline || p.Target != SchemaVersion() || len(p.Steps) != len(steps) {
		t.Fatalf("plan before: %+v %v", p, err)
	}
	before := sqliteSchema(t, s)
	if _, err := s.PlanMigration(ctx); err != nil || sqliteSchema(t, s) != before {
		t.Fatal("PlanMigration must not write")
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := metaRow(t, s); v != SchemaVersion() {
		t.Fatalf("version after migrate: %d", v)
	}
	// step 2: the account's token became a device-less token, sessions
	// have token_id (NULL until a device claims them)
	var tokEnc, accEnc string
	var dev sql.NullString
	if err := s.DB.QueryRow(`SELECT t.token_enc, t.device_id, a.token_enc FROM account_tokens t JOIN accounts a ON a.id=t.account_id WHERE t.account_id='acc-old'`).Scan(&tokEnc, &dev, &accEnc); err != nil ||
		tokEnc != accEnc || dev.Valid {
		t.Errorf("account_tokens copy: %v dev=%v same=%v", err, dev, tokEnc == accEnc)
	}
	var sessTok sql.NullString
	if err := s.DB.QueryRow(`SELECT token_id FROM web_sessions WHERE id='sess-old'`).Scan(&sessTok); err != nil || sessTok.Valid {
		t.Errorf("web_sessions.token_id: %v %v", sessTok, err)
	}
	// the step is idempotent: run again, nothing doubles
	if err := stepTokens(ctx, s, s.DB); err != nil {
		t.Fatal(err)
	}
	var nt int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM account_tokens`).Scan(&nt); err != nil || nt != 1 {
		t.Errorf("account_tokens after a second run: %d %v", nt, err)
	}

	// new columns with their defaults
	var api string
	if err := s.DB.QueryRow(`SELECT api FROM accounts WHERE id='acc-old'`).Scan(&api); err != nil || api != APIMisskey {
		t.Errorf("accounts.api: %q %v", api, err)
	}
	var short, n int
	if err := s.DB.QueryRow(`SELECT COUNT(*), SUM(feed_short) FROM runs`).Scan(&n, &short); err != nil || n != 3 || short != 0 {
		t.Errorf("runs.feed_short: %d rows, sum %d, %v", n, short, err)
	}

	a, err := s.GetAccount(ctx, "acc-old")
	if err != nil || a.Host != "mi.example" || a.Username != "olduser" || a.TokenEnc == "" ||
		a.LastUntilMs.Int64 != 1764986400000 || a.DailyHour.Valid {
		t.Fatalf("account: %v %+v", err, a)
	}
	if a2, err := s.FindAccountByAcct(ctx, "mi.example", "OldUser"); err != nil || a2.ID != "acc-old" {
		t.Errorf("by acct: %v %+v", err, a2)
	}

	r, err := s.GetRunByPublicID(ctx, "pub-old")
	if err != nil || r.ID != "run-done" || r.State != StateDone || r.FinishedMs == 0 ||
		!strings.Contains(r.ResultJSON.String, "旧版で作ったまとめ") || r.OwnerKey != OwnerKey("mi.example", "uid-old") || r.Lang != "ja" {
		t.Fatalf("finished run: %v %+v", err, r)
	}
	res, err := s.Results(ctx)
	if err != nil || len(res) != 1 || res[0].RunID != "run-done" {
		t.Errorf("results: %v %+v", err, res)
	}
	open, err := s.GetRun(ctx, "run-open")
	if err != nil || open.State != StateMapping || open.Cursor.String != "n9" {
		t.Fatalf("open run: %v %+v", err, open)
	}
	notes, err := s.Notes(ctx, "run-open", "tl")
	if err != nil || len(notes) != 1 || notes[0].NoteID != "n2" {
		t.Errorf("run notes: %v %+v", err, notes)
	}
	if c, err := s.NextChunk(ctx, "run-open"); err != nil || c.NoteIDs != `["n2"]` {
		t.Errorf("chunk: %v %+v", err, c)
	}
	if f, err := s.GetRun(ctx, "run-failed"); err != nil || f.State != StateFailed {
		t.Errorf("failed run: %v %+v", err, f)
	}
	if v, err := s.GetKV(ctx, "bot_since"); err != nil || v != "n0" {
		t.Errorf("bot_state: %q %v", v, err)
	}
	// step 3: passive mode is gone — its tables and columns are dropped
	for _, q := range []string{
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('passive_users','run_followees')`,
		`SELECT COUNT(*) FROM pragma_table_info('accounts') WHERE name IN ('filters_json','filters_ms')`,
		`SELECT COUNT(*) FROM pragma_table_info('runs') WHERE name='mode'`,
	} {
		var n int
		if err := s.DB.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Errorf("passive leftovers %q: %d %v", q, n, err)
		}
	}

	// export, and import into a fresh database
	var buf bytes.Buffer
	est, err := s.Export(ctx, &buf, ExportOptions{AppVersion: "test"})
	if err != nil || est.Rows["accounts"] != 1 || est.Rows["runs"] != 3 || est.Rows["run_notes"] != 2 {
		t.Fatalf("export: %v %+v", err, est)
	}
	dst, err := Open(filepath.Join(t.TempDir(), "dst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.DB.Close()
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Import(ctx, &buf, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if r, err := dst.GetRunByPublicID(ctx, "pub-old"); err != nil || r.ResultJSON.String == "" {
		t.Errorf("imported run: %v %+v", err, r)
	}

	// the second Migrate does nothing
	_, ms := metaRow(t, s)
	after := sqliteSchema(t, s)
	if p, err := s.PlanMigration(ctx); err != nil || p.Current != SchemaVersion() || p.Baseline || len(p.Steps) != 0 {
		t.Errorf("plan after: %+v %v", p, err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, ms2 := metaRow(t, s); v != SchemaVersion() || ms2 != ms || sqliteSchema(t, s) != after {
		t.Errorf("second Migrate changed something: version %d, updated %d -> %d", v, ms, ms2)
	}
}

// A fresh database is created at the latest version, its schema the same
// as an upgraded one's tables.
func TestMigrateFresh(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "new.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if v, err := s.DatabaseVersion(ctx); err != nil || v != 0 {
		t.Fatalf("empty: %d %v", v, err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := s.DatabaseVersion(ctx); err != nil || v != SchemaVersion() {
		t.Fatalf("fresh: %d %v", v, err)
	}
}

// A database upgraded by a newer fedisum is refused, untouched.
func TestMigrateRefusesNewerDatabase(t *testing.T) {
	ctx := context.Background()
	s := openFixture(t, "upgrade_from_1a75ece.sql")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE schema_meta SET version=999 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// a column the baseline would add back if it ran
	if _, err := s.DB.Exec(`ALTER TABLE runs DROP COLUMN feed_short`); err != nil {
		t.Fatal(err)
	}
	before := sqliteSchema(t, s)
	err := s.Migrate(ctx)
	if !errors.Is(err, ErrSchemaTooNew) || !strings.Contains(err.Error(), "999") || !strings.Contains(err.Error(), "backup") {
		t.Fatalf("newer database: %v", err)
	}
	if sqliteSchema(t, s) != before {
		t.Error("a refused Migrate must not change the schema")
	}
	if p, err := s.PlanMigration(ctx); !errors.Is(err, ErrSchemaTooNew) || p.Current != 999 {
		t.Errorf("plan: %+v %v", p, err)
	}
}

// Steps after the baseline run once each, in order, in a transaction that
// also records the version (SQLite).
func TestMigrateSteps(t *testing.T) {
	ctx := context.Background()
	s := openFixture(t, "upgrade_from_1a75ece.sql")
	base := SchemaVersion() // this build's own steps run first
	var ran2 atomic.Int32
	step2 := Step{Version: base + 1, Name: "dummy", Up: func(ctx context.Context, s *Store, q Querier) error {
		ran2.Add(1)
		_, err := q.ExecContext(ctx, s.Dialect.Upsert("bot_state", []string{"k", "v"}, []string{"k"}), "step2", "x")
		return err
	}}
	st := append(steps[:len(steps):len(steps)], step2)
	p, err := s.planMigration(ctx, st)
	if err != nil || !p.Baseline || p.Target != base+1 || len(p.Steps) != len(st) || p.Steps[len(st)-1].Name != "dummy" {
		t.Fatalf("plan: %+v %v", p, err)
	}
	for i := 0; i < 2; i++ {
		if err := s.migrate(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	if v, _ := metaRow(t, s); v != base+1 || ran2.Load() != 1 {
		t.Fatalf("version %d, step ran %d times", v, ran2.Load())
	}
	if v, err := s.GetKV(ctx, "step2"); err != nil || v != "x" {
		t.Errorf("step 2 wrote nothing: %v", err)
	}
	// this build (without the dummy step) refuses the database now
	if err := s.Migrate(ctx); !errors.Is(err, ErrSchemaTooNew) {
		t.Errorf("older build: %v", err)
	}

	// a failing step: its writes and its version roll back
	step3 := Step{Version: base + 2, Name: "broken", Up: func(ctx context.Context, s *Store, q Querier) error {
		if _, err := q.ExecContext(ctx, s.Dialect.Upsert("bot_state", []string{"k", "v"}, []string{"k"}), "step3", "x"); err != nil {
			return err
		}
		return errors.New("boom")
	}}
	if err := s.migrate(ctx, append(st[:len(st):len(st)], step3)); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("step %d (broken)", base+2)) {
		t.Fatalf("failing step: %v", err)
	}
	if v, _ := metaRow(t, s); v != base+1 {
		t.Errorf("version after a failed step: %d", v)
	}
	if v, err := s.GetKV(ctx, "step3"); err != nil || v != "" {
		t.Errorf("failed step's write survived: %q %v", v, err)
	}

	// misnumbered steps are a programming error
	if err := s.migrate(ctx, append(steps[:len(steps):len(steps)], Step{Version: base + 2, Name: "gap", Up: step2.Up})); err == nil {
		t.Error("a gap in step versions must be refused")
	}
}

// Several processes starting at once: the baseline may run in more than
// one, each step runs once, and the version ends at the latest.
func TestMigrateConcurrent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "c.db")
	var ran atomic.Int32
	st := []Step{{Version: 2, Name: "count", Up: func(ctx context.Context, s *Store, q Querier) error {
		ran.Add(1)
		return nil
	}}}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.DB.Close()
		// open sequentially: switching a new file to WAL (the first
		// pragma, before busy_timeout) is not what this test is about
		if err := s.DB.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.migrate(ctx, st)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("migrate %d: %v", i, err)
		}
	}
	s, _ := Open(path)
	defer s.DB.Close()
	if v, _ := metaRow(t, s); v != 2 || ran.Load() != 1 {
		t.Errorf("version %d, step ran %d times", v, ran.Load())
	}
}

// The released steps are numbered without gaps.
func TestStepsNumbered(t *testing.T) {
	if err := checkSteps(steps); err != nil {
		t.Fatal(err)
	}
	if SchemaVersion() < BaselineVersion {
		t.Fatal(SchemaVersion())
	}
}

// Step 3 on a version-2 database that still holds passive data: passive
// runs (a delivering one holding active_key included), the passive tables
// and the filter/mode columns go; active runs stay.
func TestRemovePassiveStep(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t) // fresh, current version
	for _, q := range []string{
		`CREATE TABLE passive_users (id VARCHAR(32) PRIMARY KEY, host VARCHAR(255), username VARCHAR(128), bot_user_id VARCHAR(32), created_ms BIGINT)`,
		`CREATE TABLE run_followees (run_id VARCHAR(32), user_id VARCHAR(32), acct VARCHAR(300), is_local SMALLINT, state VARCHAR(8), notes INT)`,
		`ALTER TABLE accounts ADD COLUMN filters_json TEXT`,
		`ALTER TABLE accounts ADD COLUMN filters_ms BIGINT`,
		`ALTER TABLE runs ADD COLUMN mode VARCHAR(8) NOT NULL DEFAULT 'active'`,
		`INSERT INTO passive_users VALUES('p1','h.example','bob','b1',1)`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,mode,active_key,owner_key) VALUES('pr','p1',0,1,'delivering',0,0,1,1,'passive','h.example/b1','h.example/b1')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,mode) VALUES('pr2','p1',0,1,'done',0,0,1,1,'active')`,
		`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,mode) VALUES('ar','a1',0,1,'done',0,0,1,1,'active')`,
		`INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES('pr','n','tl',1,'x','{}'),('ar','n','tl',1,'x','{}')`,
		`INSERT INTO run_followees VALUES('pr','f','@f',1,'pending',0)`,
		`UPDATE schema_meta SET version=2 WHERE id=1`,
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	for i := 0; i < 2; i++ { // idempotent
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i, err)
		}
	}
	if v, _ := metaRow(t, s); v != SchemaVersion() || v != 5 {
		t.Errorf("version %d", v)
	}
	for _, id := range []string{"pr", "pr2"} {
		if _, err := s.GetRun(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("passive run %s kept: %v", id, err)
		}
	}
	if _, err := s.GetRun(ctx, "ar"); err != nil {
		t.Errorf("active run deleted: %v", err)
	}
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM run_notes`).Scan(&n); err != nil || n != 1 {
		t.Errorf("run_notes %d %v", n, err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('passive_users','run_followees')`,
		`SELECT COUNT(*) FROM pragma_table_info('accounts') WHERE name LIKE 'filters%'`,
		`SELECT COUNT(*) FROM pragma_table_info('runs') WHERE name='mode'`,
	} {
		if err := s.DB.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Errorf("leftovers %q: %d %v", q, n, err)
		}
	}
}
