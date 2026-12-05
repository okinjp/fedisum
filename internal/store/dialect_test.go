package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The MySQL statements cannot be run here (no MySQL driver is linked, by
// policy), so their text is checked; the SQLite ones run in the tests below.
func TestUpsertSQL(t *testing.T) {
	my := &Store{Dialect: MySQL}
	lite := &Store{Dialect: SQLite}
	cases := []struct {
		name         string
		mysql, sqlit string
		got          func(*Store) string
	}{
		{"run_notes",
			"INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE norm_json=VALUES(norm_json), created_ms=GREATEST(created_ms,VALUES(created_ms))",
			"INSERT INTO run_notes(run_id,note_id,kind,created_ms,author_id,norm_json) VALUES(?,?,?,?,?,?) ON CONFLICT(run_id,note_id,kind) DO UPDATE SET norm_json=excluded.norm_json, created_ms=MAX(created_ms,excluded.created_ms)",
			(*Store).putNotesSQL},
		{"author_cache",
			"INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE nobot=VALUES(nobot), fetched_ms=VALUES(fetched_ms)",
			"INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES(?,?,?,?) ON CONFLICT(host,user_id) DO UPDATE SET nobot=excluded.nobot, fetched_ms=excluded.fetched_ms",
			(*Store).putAuthorSQL},
		{"bot_state",
			"INSERT INTO bot_state(k,v) VALUES(?,?) ON DUPLICATE KEY UPDATE v=VALUES(v)",
			"INSERT INTO bot_state(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v",
			(*Store).setKVSQL},
		{"bot_seen",
			"INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT ?,?,?,? FROM DUAL WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON DUPLICATE KEY UPDATE note_id=note_id",
			"INSERT INTO bot_seen(note_id,created_ms,done,lease_ms) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance') ON CONFLICT(note_id) DO NOTHING",
			(*Store).claimMentionSQL},
		{"runs insert",
			"INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,mode,owner_key,active_key,lang,period_kind) SELECT ?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,? FROM DUAL WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance')",
			"INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,trigger_kind,reply_note_id,reply_user_id,reply_acct,mode,owner_key,active_key,lang,period_kind) SELECT ?,?,?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bot_state WHERE k='maintenance')",
			(*Store).insertRunSQL},
		{"llm_state init",
			"INSERT INTO llm_state(provider,state) VALUES(?,?) ON DUPLICATE KEY UPDATE provider=provider",
			"INSERT INTO llm_state(provider,state) VALUES(?,?) ON CONFLICT(provider) DO NOTHING",
			(*Store).stateInitSQL},
		{"llm_state read",
			"SELECT state FROM llm_state WHERE provider=? FOR UPDATE",
			"SELECT state FROM llm_state WHERE provider=?",
			(*Store).stateReadSQL},
	}
	for _, c := range cases {
		if got := c.got(my); got != c.mysql {
			t.Errorf("%s mysql:\n got %s\nwant %s", c.name, got, c.mysql)
		}
		if got := c.got(lite); got != c.sqlit {
			t.Errorf("%s sqlite:\n got %s\nwant %s", c.name, got, c.sqlit)
		}
		if strings.Contains(c.got(my), "ON CONFLICT") || strings.Contains(c.got(my), "excluded.") {
			t.Errorf("%s: SQLite syntax in MySQL statement", c.name)
		}
	}
}

// Schema text has no SQLite-only parts left for MySQL: statements run one by
// one, indexes are created separately, and the reserved word is quoted.
func TestSchemaPortable(t *testing.T) {
	for _, q := range statements(schema) {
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
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('runs_due','accounts_acct','runs_active','runs_trigger','run_quota_owner')`).Scan(&n)
	if n != 5 {
		t.Errorf("indexes: %d", n)
	}
}
