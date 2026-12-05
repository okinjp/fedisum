package store

import (
	"strings"
)

// Dialect is the SQL flavor of the database behind a Store. Almost all SQL in
// this package is the subset SQLite and MySQL share; the few statements that
// differ (upserts, idempotent index creation) are built through a Dialect so
// the PHP port can reuse the same text. The Go binary links only the SQLite
// driver (no new dependencies); MySQL is reachable with OpenDB and a
// *sql.DB from a driver the embedder provides.
type Dialect int

const (
	SQLite Dialect = iota
	MySQL
)

func (d Dialect) String() string {
	if d == MySQL {
		return "mysql"
	}
	return "sqlite"
}

// New refers to the value a conflicting INSERT tried to write into col, for
// use inside an upsert's update list.
//
//	SQLite: excluded.col
//	MySQL:  VALUES(col)
//
// MySQL 8.0.20+ prefers a row alias (INSERT ... AS new ... new.col); its
// manual (8.4, 26.10) calls VALUES() deprecated and subject to removal, but
// it still works there, and also on MySQL 5.7 and MariaDB, which shared
// hosting still runs and which lack the alias form. Switch here if MySQL
// drops VALUES().
func (d Dialect) New(col string) string {
	if d == MySQL {
		return "VALUES(" + col + ")"
	}
	return "excluded." + col
}

// Max is the two-argument maximum (SQLite MAX(a,b), MySQL GREATEST(a,b)).
func (d Dialect) Max(a, b string) string {
	if d == MySQL {
		return "GREATEST(" + a + "," + b + ")"
	}
	return "MAX(" + a + "," + b + ")"
}

// ForUpdate is the row-lock suffix of a SELECT inside a transaction
// (MySQL " FOR UPDATE"; SQLite has none and locks the whole database on
// the transaction's first write instead).
func (d Dialect) ForUpdate() string {
	if d == MySQL {
		return " FOR UPDATE"
	}
	return ""
}

// snapshotBegin starts the read transaction of an export on one
// connection. SQLite: a deferred BEGIN reads one snapshot from its first
// SELECT on (WAL: writers are not blocked). MySQL: a consistent snapshot
// needs REPEATABLE READ, which a server may not default to.
func (d Dialect) snapshotBegin() []string {
	if d == MySQL {
		return []string{
			`SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`,
			`START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY`,
		}
	}
	return []string{`BEGIN`}
}

// Upsert builds "INSERT INTO table(cols) VALUES(?,...)" that, when a row with
// the same key (the table's primary key or a unique key) exists, applies the
// assignments in set instead ("col=expr", see New). With no assignments the
// conflicting row is left as it is (insert-or-ignore), and RowsAffected is 0
// for it on both databases (MySQL: the no-op "k=k" update counts as 0 rows
// unless the driver sets CLIENT_FOUND_ROWS).
func (d Dialect) Upsert(table string, cols, key []string, set ...string) string {
	ph := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	return "INSERT INTO " + table + "(" + strings.Join(cols, ",") + ") VALUES(" + ph + ")" + d.onConflict(key, set)
}

// UpsertWhere is Upsert whose row is inserted only when cond (an SQL
// condition, e.g. NOT EXISTS (...)) holds, checked in the same statement:
//
//	SQLite: INSERT INTO t(cols) SELECT ?,... WHERE cond ON CONFLICT(key) ...
//	MySQL:  INSERT INTO t(cols) SELECT ?,... FROM DUAL WHERE cond ON DUPLICATE KEY UPDATE ...
//
// (SQLite needs the WHERE for an upsert on INSERT ... SELECT anyway: it
// tells the ON CONFLICT clause from a join's ON.) A row skipped by cond is
// RowsAffected 0, like a conflict left alone.
func (d Dialect) UpsertWhere(table string, cols, key []string, cond string, set ...string) string {
	return d.InsertWhere(table, cols, cond) + d.onConflict(key, set)
}

// InsertWhere builds "INSERT INTO table(cols) SELECT ?,... WHERE cond"
// (MySQL: FROM DUAL before WHERE). cols may carry a literal instead of a
// placeholder as "col=literal" (e.g. "attempts=0").
func (d Dialect) InsertWhere(table string, cols []string, cond string) string {
	names := make([]string, len(cols))
	vals := make([]string, len(cols))
	for i, c := range cols {
		names[i], vals[i] = c, "?"
		if n, v, ok := strings.Cut(c, "="); ok {
			names[i], vals[i] = n, v
		}
	}
	from := ""
	if d == MySQL {
		from = " FROM DUAL"
	}
	return "INSERT INTO " + table + "(" + strings.Join(names, ",") + ") SELECT " + strings.Join(vals, ",") + from + " WHERE " + cond
}

func (d Dialect) onConflict(key, set []string) string {
	if d == MySQL {
		if len(set) == 0 {
			set = []string{key[0] + "=" + key[0]}
		}
		return " ON DUPLICATE KEY UPDATE " + strings.Join(set, ", ")
	}
	if len(set) == 0 {
		return " ON CONFLICT(" + strings.Join(key, ",") + ") DO NOTHING"
	}
	return " ON CONFLICT(" + strings.Join(key, ",") + ") DO UPDATE SET " + strings.Join(set, ", ")
}

// index is a secondary index created by Migrate.
type index struct {
	name, table, cols string
	unique            bool
}

var indexes = []index{
	{name: "runs_due", table: "runs", cols: "state, next_ms"},
	{name: "accounts_acct", table: "accounts", cols: "host, username"},
	// One unfinished run per user: active_key is the owner key while the
	// run is unfinished and NULL afterwards. Both SQLite and MySQL allow any
	// number of NULLs in a UNIQUE index.
	{name: "runs_active", table: "runs", cols: "active_key", unique: true},
	{name: "runs_trigger", table: "runs", cols: "reply_note_id"},
	{name: "run_quota_owner", table: "run_quota", cols: "owner_key, created_ms"},
	{name: "runs_finished", table: "runs", cols: "finished_ms"},
	{name: "runs_account", table: "runs", cols: "account_id"},
}

// createIndex returns the statement for ix. SQLite has CREATE INDEX IF NOT
// EXISTS; MySQL does not (MariaDB does), so for MySQL Migrate first asks
// information_schema (indexExistsSQL) and runs the plain CREATE INDEX only
// when the index is missing.
func (d Dialect) createIndex(ix index) string {
	kw := "CREATE INDEX "
	if ix.unique {
		kw = "CREATE UNIQUE INDEX "
	}
	if d == MySQL {
		return kw + ix.name + " ON " + ix.table + " (" + ix.cols + ")"
	}
	return kw + "IF NOT EXISTS " + ix.name + " ON " + ix.table + " (" + ix.cols + ")"
}

// isUniqueViolation reports a duplicate-key error (SQLite "UNIQUE constraint
// failed", MySQL error 1062 "Duplicate entry"). Drivers differ in error
// types, so the message is matched.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "UNIQUE constraint failed") || strings.Contains(m, "Duplicate entry") || strings.Contains(m, "1062")
}

const indexExistsSQL = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`

// statements splits a multi-statement script (no semicolons inside literals)
// into single statements: MySQL drivers reject multi-statement Exec unless
// specially configured.
func statements(script string) []string {
	var out []string
	for _, s := range strings.Split(script, ";") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
