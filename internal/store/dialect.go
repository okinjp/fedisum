package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Dialect is the SQL flavor of the database behind a Store. Almost all SQL in
// this package is the subset SQLite, MySQL and PostgreSQL share, written with
// ? placeholders and backtick-quoted identifiers; the few statements that
// differ (upserts, idempotent index creation) are built through a Dialect so
// the PHP port can reuse the same text, and the DB wrapper (db.go) rewrites
// placeholders and quoting for PostgreSQL (rebind below). The Go binary links
// only the SQLite driver (no new dependencies); MySQL and PostgreSQL are
// reachable with OpenDB and a *sql.DB from a driver the embedder provides.
type Dialect int

const (
	SQLite Dialect = iota
	MySQL
	PostgreSQL
)

func (d Dialect) String() string {
	switch d {
	case MySQL:
		return "mysql"
	case PostgreSQL:
		return "postgres"
	}
	return "sqlite"
}

// textType is the long-text column type of the schema ({text} in
// schemaTmpl). MySQL TEXT holds only 64 KiB, which a result_json for a
// 2000-note run or an encrypted filters_json can exceed (error 1406), so
// MySQL gets MEDIUMTEXT (16 MiB). PostgreSQL has no MEDIUMTEXT and its
// TEXT is unbounded; SQLite TEXT likewise (and MEDIUMTEXT would only be
// an affinity name there). Every long-text column uses it, not just the
// ones known to grow: the type costs nothing at small sizes.
func (d Dialect) textType() string {
	if d == MySQL {
		return "MEDIUMTEXT"
	}
	return "TEXT"
}

// New refers to the value a conflicting INSERT tried to write into col, for
// use inside an upsert's update list.
//
//	SQLite, PostgreSQL: excluded.col
//	MySQL:              VALUES(col)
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

// Max is the two-argument maximum (SQLite MAX(a,b), MySQL and PostgreSQL
// GREATEST(a,b)).
func (d Dialect) Max(a, b string) string {
	if d == MySQL || d == PostgreSQL {
		return "GREATEST(" + a + "," + b + ")"
	}
	return "MAX(" + a + "," + b + ")"
}

// ForUpdate is the row-lock suffix of a SELECT inside a transaction
// (MySQL and PostgreSQL " FOR UPDATE"; SQLite has none and locks the whole
// database on the transaction's first write instead).
func (d Dialect) ForUpdate() string {
	if d == MySQL || d == PostgreSQL {
		return " FOR UPDATE"
	}
	return ""
}

// snapshotBegin starts the read transaction of an export on one
// connection. SQLite: a deferred BEGIN reads one snapshot from its first
// SELECT on (WAL: writers are not blocked). MySQL: a consistent snapshot
// needs REPEATABLE READ, which a server may not default to. PostgreSQL:
// REPEATABLE READ likewise reads one snapshot from its first SELECT on,
// and READ ONLY says the export writes nothing.
func (d Dialect) snapshotBegin() []string {
	if d == PostgreSQL {
		return []string{`BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`}
	}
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
// for it on every database (MySQL: the no-op "k=k" update counts as 0 rows
// unless the driver sets CLIENT_FOUND_ROWS).
func (d Dialect) Upsert(table string, cols, key []string, set ...string) string {
	ph := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	return "INSERT INTO " + table + "(" + strings.Join(cols, ",") + ") VALUES(" + ph + ")" + d.onConflict(key, set)
}

// UpsertWhere is Upsert whose row is inserted only when cond (an SQL
// condition, e.g. NOT EXISTS (...)) holds, checked in the same statement:
//
//	SQLite, PostgreSQL: INSERT INTO t(cols) SELECT ?,... WHERE cond ON CONFLICT(key) ...
//	MySQL:              INSERT INTO t(cols) SELECT ?,... FROM DUAL WHERE cond ON DUPLICATE KEY UPDATE ...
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
	// run is unfinished and NULL afterwards. SQLite, MySQL and PostgreSQL
	// all allow any number of NULLs in a UNIQUE index.
	{name: "runs_active", table: "runs", cols: "active_key", unique: true},
	{name: "runs_trigger", table: "runs", cols: "reply_note_id"},
	{name: "run_quota_owner", table: "run_quota", cols: "owner_key, created_ms"},
	// The quota prune in CreateRunOnce and Cleanup delete by created_ms
	// alone; without this index that DELETE scans (and on MySQL locks)
	// every row, which deadlocks concurrent run creation.
	{name: "run_quota_created", table: "run_quota", cols: "created_ms"},
	{name: "runs_finished", table: "runs", cols: "finished_ms"},
	{name: "runs_account", table: "runs", cols: "account_id"},
}

// createIndex returns the statement for ix. SQLite and PostgreSQL have
// CREATE INDEX IF NOT EXISTS; MySQL does not (MariaDB does), so for MySQL
// Migrate first asks information_schema (indexExistsSQL) and runs the plain
// CREATE INDEX only when the index is missing.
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
// failed", MySQL error 1062 "Duplicate entry", PostgreSQL SQLSTATE 23505
// "duplicate key value violates unique constraint"). Drivers differ in error
// types, so the message is matched.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "UNIQUE constraint failed") ||
		strings.Contains(m, "Duplicate entry") || strings.Contains(m, "1062") ||
		strings.Contains(m, "duplicate key value violates unique constraint") ||
		strings.Contains(m, "23505")
}

// isDuplicateIndex reports MySQL error 1061 (Duplicate key name), the
// loser of a concurrent Migrate racing the index-exists check.
func isDuplicateIndex(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "Error 1061 ") ||
		strings.Contains(err.Error(), "Error 1061 (") ||
		strings.Contains(err.Error(), "Duplicate key name"))
}

// isDuplicateColumn reports that an ALTER TABLE ... ADD COLUMN lost a
// race with a concurrent Migrate (MySQL error 1060, PostgreSQL SQLSTATE
// 42701, SQLite "duplicate column name").
func isDuplicateColumn(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "Error 1060 ") || strings.Contains(m, "Error 1060 (") ||
		strings.Contains(m, "Duplicate column name") ||
		strings.Contains(m, "duplicate column name") ||
		strings.Contains(m, "42701")
}

// isMySQLLockError reports an InnoDB deadlock (error 1213) or lock wait
// timeout (error 1205): the transaction was rolled back by the server
// (1213) or is rolled back by the caller (1205), so retrying the whole
// transaction is safe and is what InnoDB expects. Matched on the MySQL
// error codes and messages only; callers gate on the dialect as well.
func isMySQLLockError(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "Error 1213 ") || strings.Contains(m, "Error 1213 (") ||
		strings.Contains(m, "Error 1205 ") || strings.Contains(m, "Error 1205 (") ||
		strings.Contains(m, "Deadlock found when trying to get lock") ||
		strings.Contains(m, "Lock wait timeout exceeded")
}

// textColumns lists the schema's long-text columns ({text} in schemaTmpl)
// as table -> column names, derived from the template so the widening
// migration below cannot drift from the schema.
func textColumns() map[string][]string {
	out := map[string][]string{}
	for table, td := range schemaTables() {
		for _, c := range td.cols {
			if c.typ == "{TEXT}" {
				out[table] = append(out[table], c.name)
			}
		}
	}
	return out
}

// mediumTextAlter builds the statement widening one MySQL TEXT column to
// MEDIUMTEXT, keeping its character set, collation and nullability: a
// bare MODIFY would reset the column to the table's defaults.
func mediumTextAlter(table, col, charset, collation string, notNull bool) string {
	q := "ALTER TABLE `" + table + "` MODIFY `" + col + "` MEDIUMTEXT"
	if charset != "" {
		q += " CHARACTER SET " + charset
	}
	if collation != "" {
		q += " COLLATE " + collation
	}
	if notNull {
		q += " NOT NULL"
	}
	return q
}

func validCharsetName(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

// widenTextColumns upgrades long-text columns of a MySQL database created
// before the schema switched them to MEDIUMTEXT (see textType). Columns
// already widened report data_type mediumtext and are skipped, so this
// is a no-op once done; on SQLite and PostgreSQL it does nothing. The
// ALTER rebuilds the table on MySQL/MariaDB, once per column still on
// TEXT. A concurrent Migrate widening the same column serializes on the
// metadata lock and then re-applies the same type, which succeeds.
func (s *Store) widenTextColumns(ctx context.Context) error {
	if s.Dialect != MySQL {
		return nil
	}
	want := textColumns()
	rows, err := s.DB.QueryContext(ctx, `SELECT table_name, column_name, is_nullable, character_set_name, collation_name FROM information_schema.columns WHERE table_schema = DATABASE() AND data_type = 'text'`)
	if err != nil {
		return err
	}
	type col struct {
		table, name, charset, collation string
		notNull                         bool
	}
	var todo []col
	for rows.Next() {
		var table, name, nullable string
		var charset, collation *string
		if err := rows.Scan(&table, &name, &nullable, &charset, &collation); err != nil {
			rows.Close()
			return err
		}
		found := false
		for _, c := range want[table] {
			if c == name {
				found = true
			}
		}
		if !found {
			continue
		}
		cc := col{table: table, name: name, notNull: nullable == "NO"}
		if charset != nil {
			cc.charset = *charset
		}
		if collation != nil {
			cc.collation = *collation
		}
		todo = append(todo, cc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, c := range todo {
		if (c.charset != "" && !validCharsetName(c.charset)) ||
			(c.collation != "" && !validCharsetName(c.collation)) {
			return fmt.Errorf("store: unexpected charset/collation on %s.%s (%s/%s); widen it to MEDIUMTEXT by hand",
				c.table, c.name, c.charset, c.collation)
		}
		if _, err := s.DB.ExecContext(ctx, mediumTextAlter(c.table, c.name, c.charset, c.collation, c.notNull)); err != nil {
			return err
		}
	}
	return nil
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

// rebind rewrites a statement from the form this package writes (? placeholders,
// `backtick` identifiers) into the form the dialect's driver takes. SQLite and
// MySQL take the written form unchanged. PostgreSQL drivers (pgx, lib/pq) take
// only $1, $2, ... placeholders and double-quoted identifiers, so for
// PostgreSQL each ? outside a literal, a quoted identifier or a comment becomes
// the next $n, and each `name` becomes "name". A ? inside a string literal
// ('...', E'...', $tag$...$tag$), a quoted identifier ("..." or `...`) or a
// comment (-- or /* */) is data, not a placeholder, and is left alone; the
// package's own SQL has none of those, but the rewrite must not corrupt a
// statement that grows one. PostgreSQL's jsonb ? operator therefore cannot be
// written in this package's SQL; nothing here needs it.
func (d Dialect) rebind(q string) string {
	if d != PostgreSQL {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 8)
	n := 0
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '\'':
			j := scanQuoted(q, i, '\'', false)
			b.WriteString(q[i:j])
			i = j
		case (c == 'E' || c == 'e') && i+1 < len(q) && q[i+1] == '\'' && (i == 0 || !isIdentByte(q[i-1])):
			// E'...' escape string: a backslash escapes the next byte,
			// so \' does not end it.
			j := scanQuoted(q, i+1, '\'', true)
			b.WriteString(q[i:j])
			i = j
		case c == '"':
			j := scanQuoted(q, i, '"', false)
			b.WriteString(q[i:j])
			i = j
		case c == '`':
			i = writeBackquoted(&b, q, i)
		case c == '-' && i+1 < len(q) && q[i+1] == '-':
			j := strings.IndexByte(q[i:], '\n')
			if j < 0 {
				b.WriteString(q[i:])
				i = len(q)
			} else {
				b.WriteString(q[i : i+j])
				i += j
			}
		case c == '/' && i+1 < len(q) && q[i+1] == '*':
			j := scanBlockComment(q, i)
			b.WriteString(q[i:j])
			i = j
		case c == '$':
			if j, ok := scanDollarQuoted(q, i); ok {
				b.WriteString(q[i:j])
				i = j
			} else {
				b.WriteByte(c)
				i++
			}
		case c == '?':
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func isIdentByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c >= 0x80
}

// scanQuoted returns the index just past the quoted run starting at q[i]
// (q[i] is the quote byte). A doubled quote is an escaped quote; with
// backslash set (E'...' strings) a backslash escapes the next byte. An
// unterminated run goes to the end of the statement.
func scanQuoted(q string, i int, quote byte, backslash bool) int {
	for j := i + 1; j < len(q); j++ {
		switch {
		case backslash && q[j] == '\\':
			j++
		case q[j] == quote:
			if j+1 < len(q) && q[j+1] == quote {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(q)
}

// writeBackquoted writes the `name` identifier starting at q[i] as "name"
// and returns the index just past it. A doubled backtick is a literal
// backtick in the name; a double quote in the name is doubled.
func writeBackquoted(b *strings.Builder, q string, i int) int {
	b.WriteByte('"')
	for j := i + 1; j < len(q); j++ {
		switch q[j] {
		case '`':
			if j+1 < len(q) && q[j+1] == '`' {
				b.WriteByte('`')
				j++
				continue
			}
			b.WriteByte('"')
			return j + 1
		case '"':
			b.WriteString(`""`)
		default:
			b.WriteByte(q[j])
		}
	}
	b.WriteByte('"')
	return len(q)
}

// scanBlockComment returns the index just past the /* ... */ comment
// starting at q[i]. PostgreSQL block comments nest.
func scanBlockComment(q string, i int) int {
	depth := 0
	for j := i; j+1 < len(q); j++ {
		switch {
		case q[j] == '/' && q[j+1] == '*':
			depth++
			j++
		case q[j] == '*' && q[j+1] == '/':
			depth--
			j++
			if depth == 0 {
				return j + 1
			}
		}
	}
	return len(q)
}

// scanDollarQuoted reports whether a PostgreSQL dollar-quoted string
// ($tag$...$tag$, the tag possibly empty) starts at q[i], and if so returns
// the index just past it. A $n placeholder is not a dollar quote: the tag
// cannot start with a digit.
func scanDollarQuoted(q string, i int) (int, bool) {
	j := i + 1
	for j < len(q) && isIdentByte(q[j]) && q[j] < 0x80 {
		j++
	}
	if j >= len(q) || q[j] != '$' || (j > i+1 && '0' <= q[i+1] && q[i+1] <= '9') {
		return 0, false
	}
	tag := q[i : j+1]
	k := strings.Index(q[j+1:], tag)
	if k < 0 {
		return 0, false
	}
	return j + 1 + k + len(tag), true
}
