package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The MySQL and PostgreSQL statements cannot be run here (no driver for
// either is linked, by policy), so their text is checked; the SQLite ones
// run in the tests below. PostgreSQL takes the SQLite upsert shape with
// GREATEST and FOR UPDATE from the MySQL side; its ? placeholders become
// $n only when the statement is sent (rebind, tested below).
func TestUpsertSQL(t *testing.T) {
	my := &Store{Dialect: MySQL}
	lite := &Store{Dialect: SQLite}
	pg := &Store{Dialect: PostgreSQL}
	cases := []struct {
		name                 string
		mysql, sqlit, postgr string
		got                  func(*Store) string
	}{
		{"run_notes",
			"INSERT INTO run_notes(run_id,source_key,note_id,kind,created_ms,author_id,norm_json) VALUES(?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE norm_json=VALUES(norm_json), created_ms=GREATEST(run_notes.created_ms,VALUES(created_ms))",
			"INSERT INTO run_notes(run_id,source_key,note_id,kind,created_ms,author_id,norm_json) VALUES(?,?,?,?,?,?,?) ON CONFLICT(run_id,source_key,note_id,kind) DO UPDATE SET norm_json=excluded.norm_json, created_ms=MAX(run_notes.created_ms,excluded.created_ms)",
			"INSERT INTO run_notes(run_id,source_key,note_id,kind,created_ms,author_id,norm_json) VALUES(?,?,?,?,?,?,?) ON CONFLICT(run_id,source_key,note_id,kind) DO UPDATE SET norm_json=excluded.norm_json, created_ms=GREATEST(run_notes.created_ms,excluded.created_ms)",
			(*Store).putNotesSQL},
		{"author_cache",
			"INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE nobot=VALUES(nobot), fetched_ms=VALUES(fetched_ms)",
			"INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES(?,?,?,?) ON CONFLICT(host,user_id) DO UPDATE SET nobot=excluded.nobot, fetched_ms=excluded.fetched_ms",
			"INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES(?,?,?,?) ON CONFLICT(host,user_id) DO UPDATE SET nobot=excluded.nobot, fetched_ms=excluded.fetched_ms",
			(*Store).putAuthorSQL},
		{"bot_state",
			"INSERT INTO bot_state(k,v) VALUES(?,?) ON DUPLICATE KEY UPDATE v=VALUES(v)",
			"INSERT INTO bot_state(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v",
			"INSERT INTO bot_state(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v",
			(*Store).setKVSQL},
		{"bot_seen",
			"INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT ?,?,?,? FROM DUAL WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON DUPLICATE KEY UPDATE note_id=note_id",
			"INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON CONFLICT(note_id) DO NOTHING",
			"INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON CONFLICT(note_id) DO NOTHING",
			(*Store).claimMentionSQL},
		{"runs insert",
			"INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,owner_key,active_key,lang,period_kind,target,group_id) SELECT ?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,?,? FROM DUAL WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance')",
			"INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,owner_key,active_key,lang,period_kind,target,group_id) SELECT ?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance')",
			"INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,owner_key,active_key,lang,period_kind,target,group_id) SELECT ?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance')",
			(*Store).insertRunSQL},
		{"llm_state init",
			"INSERT INTO llm_state(provider,state) VALUES(?,?) ON DUPLICATE KEY UPDATE provider=provider",
			"INSERT INTO llm_state(provider,state) VALUES(?,?) ON CONFLICT(provider) DO NOTHING",
			"INSERT INTO llm_state(provider,state) VALUES(?,?) ON CONFLICT(provider) DO NOTHING",
			(*Store).stateInitSQL},
		{"llm_state read",
			"SELECT state FROM llm_state WHERE provider=? FOR UPDATE",
			"SELECT state FROM llm_state WHERE provider=?",
			"SELECT state FROM llm_state WHERE provider=? FOR UPDATE",
			(*Store).stateReadSQL},
	}
	for _, c := range cases {
		if got := c.got(my); got != c.mysql {
			t.Errorf("%s mysql:\n got %s\nwant %s", c.name, got, c.mysql)
		}
		if got := c.got(lite); got != c.sqlit {
			t.Errorf("%s sqlite:\n got %s\nwant %s", c.name, got, c.sqlit)
		}
		if got := c.got(pg); got != c.postgr {
			t.Errorf("%s postgres:\n got %s\nwant %s", c.name, got, c.postgr)
		}
		if strings.Contains(c.got(my), "ON CONFLICT") || strings.Contains(c.got(my), "excluded.") {
			t.Errorf("%s: SQLite syntax in MySQL statement", c.name)
		}
	}
}

// Schema text has no SQLite-only parts left for MySQL: statements run one by
// one, indexes are created separately, and the reserved word is quoted.
func TestSchemaPortable(t *testing.T) {
	for _, q := range statements(SQLite.schema()) {
		if strings.Contains(q, ";") || strings.Contains(strings.ToUpper(q), "CREATE INDEX") {
			t.Errorf("statement not split / index inline: %s", q)
		}
		if strings.Contains(q, " cursor ") {
			t.Errorf("unquoted cursor column: %s", q)
		}
	}
	if got := MySQL.createIndex(indexes[0]); got != "CREATE INDEX runs_due ON runs (state, next_ms)" {
		t.Errorf("mysql index: %s", got)
	}
	if got := SQLite.createIndex(indexes[0]); got != "CREATE INDEX IF NOT EXISTS runs_due ON runs (state, next_ms)" {
		t.Errorf("sqlite index: %s", got)
	}
	if got := PostgreSQL.createIndex(indexes[0]); got != "CREATE INDEX IF NOT EXISTS runs_due ON runs (state, next_ms)" {
		t.Errorf("postgres index: %s", got)
	}
	// The schema reaches PostgreSQL through the wrapper's rewrite: no
	// backticks survive it, and the cursor column is double-quoted.
	for _, q := range statements(SQLite.schema()) {
		r := PostgreSQL.rebind(q)
		if strings.Contains(r, "`") {
			t.Errorf("backtick left in postgres schema statement: %s", r)
		}
	}
	if r := PostgreSQL.rebind(PostgreSQL.schema()); !strings.Contains(r, `"cursor" VARCHAR(64)`) {
		t.Errorf("postgres schema lacks quoted cursor: %.200s", r)
	}
	if got := PostgreSQL.String(); got != "postgres" {
		t.Errorf("postgres String: %s", got)
	}
	if got := PostgreSQL.snapshotBegin(); len(got) != 1 || !strings.Contains(got[0], "REPEATABLE READ") || !strings.Contains(got[0], "READ ONLY") {
		t.Errorf("postgres snapshotBegin: %v", got)
	}
	for _, m := range []string{
		`ERROR: duplicate key value violates unique constraint "runs_pkey" (SQLSTATE 23505)`, // pgx
		`pq: duplicate key value violates unique constraint "runs_pkey"`,                     // lib/pq
	} {
		if !isUniqueViolation(errString(m)) {
			t.Errorf("postgres unique violation not recognized: %s", m)
		}
	}
	for _, col := range []string{"`cursor`"} {
		if !strings.Contains(runCols, col) {
			t.Errorf("runCols lacks %s", col)
		}
	}
}

// The upserts behave the same on SQLite as before the dialect split.
func TestUpsertsSQLite(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i, err)
		}
	}
	if st, _ := s.ClaimMention(ctx, "n1", time.Minute); st != MentionClaimed {
		t.Error("first claim should win")
	}
	if st, _ := s.ClaimMention(ctx, "n1", time.Minute); st != MentionBusy {
		t.Errorf("second claim while leased: %d", st)
	}
	_ = s.DoneMention(ctx, "n1")
	if st, _ := s.ClaimMention(ctx, "n1", time.Minute); st != MentionDone {
		t.Errorf("claim after done: %d", st)
	}
	_ = s.SetKV(ctx, "k", "1")
	_ = s.SetKV(ctx, "k", "2")
	if v, _ := s.GetKV(ctx, "k"); v != "2" {
		t.Errorf("kv = %q", v)
	}
	_ = s.PutAuthor(ctx, "h", "u", false)
	_ = s.PutAuthor(ctx, "h", "u", true)
	if k, _ := s.AuthorNoBot(ctx, "h", []string{"u"}, 60000); !k["u"] {
		t.Errorf("author cache not updated: %v", k)
	}
	_ = s.CreateRun(ctx, Run{ID: "r", AccountID: "acc"})
	put := func(ms int64, js string) {
		if err := s.PutNotes(ctx, "r", []RunNote{{NoteID: "a", Kind: "tl", CreatedMs: ms, AuthorID: "x", NormJSON: js}}); err != nil {
			t.Fatal(err)
		}
	}
	put(200, `{"v":1}`)
	put(100, `{"v":2}`) // older sighting: json replaced, time kept
	ns, _ := s.Notes(ctx, "r", "tl")
	if len(ns) != 1 || ns[0].CreatedMs != 200 || ns[0].NormJSON != `{"v":2}` {
		t.Errorf("notes: %+v", ns)
	}
	put(300, `{"v":3}`)
	ns, _ = s.Notes(ctx, "r", "tl")
	if ns[0].CreatedMs != 300 {
		t.Errorf("newer sighting should raise created_ms: %+v", ns)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('runs_due','accounts_acct','runs_active','runs_trigger','run_quota_owner','run_quota_created')`).Scan(&n)
	if n != 6 {
		t.Errorf("indexes: %d", n)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// The PostgreSQL rewrite turns ? into $1, $2, ... and `name` into "name",
// and leaves ? and backticks inside literals, quoted identifiers and
// comments alone. SQLite and MySQL statements pass through unchanged.
func TestRebind(t *testing.T) {
	cases := []struct{ in, want string }{
		{`SELECT * FROM runs WHERE id=? AND state=?`,
			`SELECT * FROM runs WHERE id=$1 AND state=$2`},
		{`INSERT INTO t(a,b) VALUES(?,?),(?,?)`,
			`INSERT INTO t(a,b) VALUES($1,$2),($3,$4)`},
		// numbering runs past 9
		{`SELECT ?,?,?,?,?,?,?,?,?,?,?`,
			`SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11`},
		{`SELECT ` + "`cursor`" + ` FROM runs WHERE ` + "`cursor`" + `=?`,
			`SELECT "cursor" FROM runs WHERE "cursor"=$1`},
		// ? and backticks inside a string literal are data
		{`SELECT * FROM t WHERE v='what? ` + "`x`" + `' AND k=?`,
			`SELECT * FROM t WHERE v='what? ` + "`x`" + `' AND k=$1`},
		{`SELECT 'it''s ?', ?`, `SELECT 'it''s ?', $1`},
		// E'...' : the backslash-escaped quote does not end the literal
		{`SELECT E'\' ?', ?`, `SELECT E'\' ?', $1`},
		// a double-quoted identifier is left as it is
		{`SELECT "we?ird" FROM t WHERE k=?`,
			`SELECT "we?ird" FROM t WHERE k=$1`},
		// a doubled backtick is a literal backtick in the name; a double
		// quote in the name is doubled
		{"SELECT `we``ird`, `a\"b` FROM t WHERE k=?",
			`SELECT "we` + "`" + `ird", "a""b" FROM t WHERE k=$1`},
		{"SELECT ? -- why? `x`\nWHERE k=?",
			"SELECT $1 -- why? `x`\nWHERE k=$2"},
		{`SELECT /* ? /* nested ? */ still ? */ ?`,
			`SELECT /* ? /* nested ? */ still ? */ $1`},
		{`SELECT $$what?$$, $tag$` + "`x`" + `?$tag$, ?`,
			`SELECT $$what?$$, $tag$` + "`x`" + `?$tag$, $1`},
		// no placeholder, no change
		{`DELETE FROM runs WHERE state='done'`,
			`DELETE FROM runs WHERE state='done'`},
	}
	for _, c := range cases {
		if got := PostgreSQL.rebind(c.in); got != c.want {
			t.Errorf("rebind postgres:\n in   %s\n got  %s\n want %s", c.in, got, c.want)
		}
		for _, d := range []Dialect{SQLite, MySQL} {
			if got := d.rebind(c.in); got != c.in {
				t.Errorf("rebind %s changed the statement:\n in  %s\n got %s", d, c.in, got)
			}
		}
	}
	// A whole generated statement, as the driver receives it.
	pg := &Store{Dialect: PostgreSQL}
	want := "INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT $1,$2,$3,$4 WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON CONFLICT(note_id) DO NOTHING"
	if got := PostgreSQL.rebind(pg.claimMentionSQL()); got != want {
		t.Errorf("claimMention postgres:\n got  %s\n want %s", got, want)
	}
}

// The long-text type is per dialect: MEDIUMTEXT on MySQL (TEXT there is
// capped at 64 KiB), TEXT on SQLite and PostgreSQL (which has no
// MEDIUMTEXT). No template placeholder survives into a schema.
func TestSchemaTextType(t *testing.T) {
	for _, d := range []Dialect{SQLite, MySQL, PostgreSQL} {
		sch := d.schema()
		if strings.Contains(sch, "{text}") || strings.Contains(sch, "{cursor}") {
			t.Errorf("%s schema has a placeholder left", d)
		}
		if d == MySQL {
			if !strings.Contains(sch, "result_json MEDIUMTEXT") {
				t.Error("mysql schema lacks MEDIUMTEXT result_json")
			}
			// no bare TEXT column (MEDIUMTEXT contains the word, so
			// look for it as its own word)
			for _, q := range statements(sch) {
				for _, w := range strings.Fields(q) {
					if w == "TEXT" {
						t.Errorf("mysql schema has a bare TEXT column: %s", q)
					}
				}
			}
		} else {
			if strings.Contains(sch, "MEDIUMTEXT") {
				t.Errorf("%s schema has MEDIUMTEXT", d)
			}
			if !strings.Contains(sch, "result_json TEXT") {
				t.Errorf("%s schema lacks TEXT result_json", d)
			}
		}
	}
	// The widening migration derives its column list from the template:
	// every {text} column is in it, including the ones known to grow.
	cols := textColumns()
	n := 0
	for _, cs := range cols {
		n += len(cs)
	}
	if n != 16 {
		t.Errorf("textColumns: %d columns, want 16 (%v)", n, cols)
	}
	for table, col := range map[string]string{
		"runs": "result_json", "accounts": "settings_json",
		"run_chunks": "result_json", "run_notes": "norm_json",
	} {
		found := false
		for _, c := range cols[table] {
			if c == col {
				found = true
			}
		}
		if !found {
			t.Errorf("textColumns lacks %s.%s", table, col)
		}
	}
	if got := mediumTextAlter("runs", "result_json", "utf8mb4", "utf8mb4_bin", false); got !=
		"ALTER TABLE `runs` MODIFY `result_json` MEDIUMTEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin" {
		t.Errorf("mediumTextAlter: %s", got)
	}
	if got := mediumTextAlter("accounts", "token_enc", "utf8mb4", "utf8mb4_unicode_ci", true); got !=
		"ALTER TABLE `accounts` MODIFY `token_enc` MEDIUMTEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL" {
		t.Errorf("mediumTextAlter not null: %s", got)
	}
}

// The MySQL race/lock error classifiers match the driver messages and
// nothing else (a unique violation is not a lock error, and a longer
// error number starting with the same digits does not match).
func TestMySQLErrorClassifiers(t *testing.T) {
	lock := []string{
		"Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction",
		"Error 1205 (HY000): Lock wait timeout exceeded; try restarting transaction",
	}
	for _, m := range lock {
		if !isMySQLLockError(errString(m)) {
			t.Errorf("lock error not recognized: %s", m)
		}
	}
	notLock := []string{
		"Error 1062 (23000): Duplicate entry 'x' for key 'runs_active'",
		"Error 12130 (HY000): something else",
		"Error 1406 (22001): Data too long for column 'result_json'",
	}
	for _, m := range notLock {
		if isMySQLLockError(errString(m)) {
			t.Errorf("non-lock error matched as lock: %s", m)
		}
	}
	if !isDuplicateIndex(errString("Error 1061 (42000): Duplicate key name 'runs_due'")) {
		t.Error("1061 not recognized")
	}
	if isDuplicateIndex(errString("Error 1062 (23000): Duplicate entry")) {
		t.Error("1062 matched as duplicate index")
	}
	for _, m := range []string{
		"Error 1060 (42S21): Duplicate column name 'mode'",
		`ERROR: column "mode" of relation "runs" already exists (SQLSTATE 42701)`,
		"duplicate column name: mode",
	} {
		if !isDuplicateColumn(errString(m)) {
			t.Errorf("duplicate column not recognized: %s", m)
		}
	}
	if isDuplicateColumn(errString("Error 1054 (42S22): Unknown column 'mode'")) {
		t.Error("unknown column matched as duplicate column")
	}
	if isMySQLLockError(nil) || isDuplicateIndex(nil) || isDuplicateColumn(nil) {
		t.Error("nil error matched")
	}
}
