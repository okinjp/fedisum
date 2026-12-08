package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// Export / import (spec §22.1): the whole database as gzip-compressed JSON
// lines, so a server can move without stopping (ssh old 'fedisum export -o -'
// | ssh new 'fedisum import -i -'). Format v4, shared with the PHP port
// (v1 carried the passive-mode tables, removed with schema version 3;
// v3 adds api_tokens, so a move does not kill users' API tokens. The file
// then holds token hashes: it is a secret and must be kept as one;
// v4 adds the schema version 5 tables and columns: groups, group_members,
// run_sources, runs.target/group_id, run_notes.source_key and
// run_quota.weight/kind. A v3 file still imports: the missing tables
// read as empty and the missing columns take their defaults, with
// run_notes.source_key and run_quota.weight backfilled from kind and
// counted):
//
//	{"header":{"format":"fedisum-export","version":1,"app_version":…,"created_ms":…,"dialect":…,"kids":[…],"base_url":…}}
//	{"table":{"name":"accounts","columns":["id",…]}}
//	{"row":["…",1,null,{"b64":"…"}]}          one per row, primary-key order
//	…
//	{"footer":{"rows":{"accounts":12,…},"sha256":"<hex>"}}
//
// sha256 covers every byte (uncompressed) before the footer line. Values
// are JSON numbers, strings or null; a string that is not valid UTF-8 is
// written as {"b64": standard base64}.

// ExportFormat and ExportVersion identify the file.
const (
	ExportFormat  = "fedisum-export"
	ExportVersion = 4
)

// MaintenanceKey is the bot_state key of the freeze flag (spec §22.2). It
// belongs to one server and is never exported.
const MaintenanceKey = "maintenance"

// MaintenanceMessageKey is the bot_state key of the administrator's message
// shown while frozen (fedisum freeze -message). Like the flag it belongs
// to one server and is never exported.
const MaintenanceMessageKey = "maintenance_message"

// notExportedKeys lists the bot_state keys that belong to one server, with
// the reason: export leaves them out, and import neither counts them (an
// empty database may be frozen) nor deletes them with -replace.
var notExportedKeys = map[string]string{
	MaintenanceKey:        "the freeze flag of the old server",
	MaintenanceMessageKey: "the old server's maintenance message",
	HeartbeatWorkKey:      "the old server's work loop heartbeat",
	HeartbeatBotOKKey:     "the old server's last bot poll",
	HeartbeatBotErrKey:    "the old server's last failed bot poll",
}

// localKeysCond is the WHERE that skips notExportedKeys; localKeys are its
// arguments (in a fixed order).
var (
	localKeys     = []any{MaintenanceKey, MaintenanceMessageKey, HeartbeatWorkKey, HeartbeatBotOKKey, HeartbeatBotErrKey}
	localKeysCond = ` WHERE k NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(localKeys)), ",") + `)`
)

// ErrMoved is runs.error of an unfinished run dropped by import --drop-active.
const ErrMoved = "moved: dropped while moving servers"

// exportTables lists the tables an export carries, in insert order (owners
// before what refers to them; the schema declares no foreign keys, but a
// reader of a partial import should never see a run without its owner).
var exportTables = []string{
	"accounts", "groups", "group_members",
	"account_tokens", "api_tokens", "token_revocations", "oauth_apps",
	"runs", "run_sources", "run_quota",
	"run_notes", "run_chunks",
	"bot_state", "bot_seen", "author_cache", "llm_state",
}

// notExported lists the tables an export leaves out, with the reason.
// Every table in the schema is in exactly one of the two lists (a test
// checks it, so a new table cannot be forgotten).
var notExported = map[string]string{
	"web_sessions":    "logins: users sign in again on the new server",
	"miauth_sessions": "sign-ins in progress (15 minutes)",
	"oauth_states":    "OAuth sign-ins in progress (10 minutes)",
	"schema_meta":     "the schema version of this database; the importing server's Migrate sets its own",
}

// Header is the first line of an export.
type Header struct {
	Format     string   `json:"format"`
	Version    int      `json:"version"`
	AppVersion string   `json:"app_version"`
	CreatedMs  int64    `json:"created_ms"`
	Dialect    string   `json:"dialect"`
	KIDs       []string `json:"kids"`
	BaseURL    string   `json:"base_url,omitempty"`
}

type tableLine struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
}

type footer struct {
	Rows   map[string]int `json:"rows"`
	SHA256 string         `json:"sha256"`
}

// column is a column of the schema with its declared type.
type column struct{ name, typ string }

type tableDef struct {
	cols []column
	pk   []string
}

// schemaTables parses schemaTmpl: table name -> columns and primary key.
func schemaTables() map[string]tableDef {
	out := map[string]tableDef{}
	for _, stmt := range statements(schemaTmpl) {
		f := strings.Fields(stmt)
		if len(f) < 6 || !strings.EqualFold(f[0], "CREATE") || !strings.EqualFold(f[1], "TABLE") {
			continue
		}
		name := strings.Trim(f[5], "`")
		body := stmt[strings.IndexByte(stmt, '(')+1 : strings.LastIndexByte(stmt, ')')]
		var td tableDef
		for _, l := range strings.Split(body, "\n") {
			l = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(l), ","))
			if l == "" {
				continue
			}
			up := strings.ToUpper(l)
			if strings.HasPrefix(up, "PRIMARY KEY") {
				in := l[strings.IndexByte(l, '(')+1 : strings.IndexByte(l, ')')]
				for _, c := range strings.Split(in, ",") {
					td.pk = append(td.pk, strings.TrimSpace(c))
				}
				continue
			}
			if strings.HasPrefix(up, "UNIQUE") {
				continue
			}
			w := strings.Fields(l)
			c := column{name: strings.Trim(w[0], "{}"), typ: strings.ToUpper(w[1])}
			if strings.Contains(up, "PRIMARY KEY") {
				td.pk = append(td.pk, c.name)
			}
			td.cols = append(td.cols, c)
		}
		out[name] = td
	}
	return out
}

func isIntType(t string) bool {
	return strings.HasPrefix(t, "BIGINT") || strings.HasPrefix(t, "INT") || strings.HasPrefix(t, "SMALLINT")
}

// q quotes a column name the way this package writes it; the DB wrapper
// turns the backticks into double quotes for PostgreSQL.
func q(col string) string { return "`" + col + "`" }

// ExportOptions describes the source for the header.
type ExportOptions struct {
	AppVersion string
	BaseURL    string
	Retention  Retention // run records past RunMeta are left out
	// KID names the key that sealed a stored secret ("" if none opens it;
	// such a value is exported but adds no key id). Plaintext values of a
	// SealedColumn are not passed.
	KID func(c SealedColumn, v string) string
}

// ExportStats is what an export wrote.
type ExportStats struct {
	Rows       map[string]int
	Unreadable int // sealed values no key opened (see ExportOptions.KID)
}

// exportFilter leaves out rows retention would delete anyway: finished
// runs past their record term, intermediate rows of finished runs, and the
// fixed-term tables past their term. The freeze flag stays behind.
func exportFilter(table string, now int64, keep Retention) (string, []any) {
	if keep.RunMeta <= 0 {
		keep.RunMeta = DefaultRunMetaKeep
	}
	switch table {
	case "runs":
		return ` WHERE NOT (state IN ('done','failed') AND finished_ms < ?)`, []any{now - keep.RunMeta.Milliseconds()}
	case "run_notes", "run_chunks":
		return ` WHERE run_id IN (SELECT id FROM runs WHERE state NOT IN ('done','failed'))`, nil
	case "run_sources":
		// kept with the run record (its statistics), like runs itself
		return ` WHERE run_id IN (SELECT id FROM runs WHERE NOT (state IN ('done','failed') AND finished_ms < ?))`, []any{now - keep.RunMeta.Milliseconds()}
	case "run_quota":
		return ` WHERE created_ms >= ? OR kind='reserve'`, []any{now - quotaKeep.Milliseconds()}
	case "bot_seen":
		return ` WHERE created_ms >= ?`, []any{now - BotSeenKeep.Milliseconds()}
	case "author_cache":
		return ` WHERE fetched_ms >= ?`, []any{now - AuthorCacheKeep.Milliseconds()}
	case "bot_state":
		return localKeysCond, append([]any(nil), localKeys...)
	}
	return "", nil
}

// Export writes the database to w (format v4) from one read snapshot:
// SQLite reads inside one transaction (WAL lets writers go on), MySQL uses
// START TRANSACTION WITH CONSISTENT SNAPSHOT, PostgreSQL a REPEATABLE READ
// READ ONLY transaction. Rows stream one at a time.
func (s *Store) Export(ctx context.Context, w io.Writer, opt ExportOptions) (ExportStats, error) {
	st := ExportStats{Rows: map[string]int{}}
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return st, err
	}
	defer conn.Close()
	for _, q := range s.Dialect.snapshotBegin() {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return st, err
		}
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`) // read only: nothing to keep

	now := Now()
	kids, unreadable, err := s.exportKIDs(ctx, conn, opt.KID)
	if err != nil {
		return st, err
	}
	st.Unreadable = unreadable
	gz := gzip.NewWriter(w)
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(gz, h), 64<<10)
	put := func(l any) error {
		b, err := json.Marshal(l)
		if err != nil {
			return err
		}
		if _, err := bw.Write(b); err != nil {
			return err
		}
		return bw.WriteByte('\n')
	}
	hd := Header{Format: ExportFormat, Version: ExportVersion, AppVersion: opt.AppVersion, CreatedMs: now,
		Dialect: s.Dialect.String(), KIDs: kids, BaseURL: opt.BaseURL}
	if err := put(map[string]any{"header": hd}); err != nil {
		return st, err
	}
	defs := schemaTables()
	for _, t := range exportTables {
		n, err := s.exportTable(ctx, conn, t, defs[t], now, opt.Retention, put)
		if err != nil {
			return st, fmt.Errorf("export %s: %w", t, err)
		}
		st.Rows[t] = n
	}
	if err := bw.Flush(); err != nil {
		return st, err
	}
	fb, err := json.Marshal(map[string]any{"footer": footer{Rows: st.Rows, SHA256: hex.EncodeToString(h.Sum(nil))}})
	if err != nil {
		return st, err
	}
	if _, err := gz.Write(append(fb, '\n')); err != nil {
		return st, err
	}
	return st, gz.Close()
}

// exportKIDs collects the key ids of the stored secrets (in the snapshot).
func (s *Store) exportKIDs(ctx context.Context, conn *Conn, kid func(SealedColumn, string) string) ([]string, int, error) {
	set := map[string]bool{}
	bad := 0
	for _, c := range SealedColumns {
		rows, err := conn.QueryContext(ctx, `SELECT `+q(c.Col)+` FROM `+c.Table+` WHERE `+q(c.Col)+` IS NOT NULL AND `+q(c.Col)+` <> ''`)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return nil, 0, err
			}
			k := ""
			if kid != nil {
				k = kid(c, v)
			}
			if k == "" {
				bad++
				continue
			}
			set[k] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
	}
	return slices.Sorted(maps.Keys(set)), bad, nil
}

func (s *Store) exportTable(ctx context.Context, conn *Conn, t string, td tableDef, now int64, keep Retention, put func(any) error) (int, error) {
	where, args := exportFilter(t, now, keep)
	order := make([]string, len(td.pk))
	for i, c := range td.pk {
		order[i] = q(c)
	}
	rows, err := conn.QueryContext(ctx, `SELECT * FROM `+q(t)+where+` ORDER BY `+strings.Join(order, ","), args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	types := map[string]string{}
	for _, c := range td.cols {
		types[c.name] = c.typ
	}
	if err := put(map[string]any{"table": tableLine{Name: t, Columns: cols}}); err != nil {
		return 0, err
	}
	n := 0
	dest := make([]any, len(cols))
	for i, c := range cols {
		if isIntType(types[c]) {
			dest[i] = new(sql.NullInt64)
		} else {
			dest[i] = new(sql.NullString)
		}
	}
	row := make([]any, len(cols))
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return n, err
		}
		for i, d := range dest {
			switch v := d.(type) {
			case *sql.NullInt64:
				row[i] = nil
				if v.Valid {
					row[i] = v.Int64
				}
			case *sql.NullString:
				row[i] = nil
				if v.Valid {
					if utf8.ValidString(v.String) {
						row[i] = v.String
					} else {
						row[i] = map[string]string{"b64": base64.StdEncoding.EncodeToString([]byte(v.String))}
					}
				}
			}
		}
		if err := put(map[string]any{"row": row}); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// ImportOptions controls an import.
type ImportOptions struct {
	Replace    bool // delete everything first (else the database must be empty)
	DropActive bool // unfinished runs (not delivering) become failed (ErrMoved) and stop counting
	// SkipAPITokens leaves the file's api_tokens out (recovering from a
	// leaked export: the tokens in it must not come back to life). The
	// default imports them, so a move keeps users' tokens working.
	SkipAPITokens bool
	// Check is called with the header before any row is written; an error
	// stops the import (key ids the server lacks, for example).
	Check func(Header) error
}

// ImportStats is what an import wrote.
type ImportStats struct {
	Header  Header
	Rows    map[string]int
	Dropped int // runs failed by DropActive
}

// ErrNotEmpty: import into a database that has data, without Replace.
var ErrNotEmpty = errors.New("the database is not empty (use --replace to overwrite it)")

// importBatch is the number of rows per multi-row INSERT.
const importBatch = 500

// Import reads an export (format v4, or v3) from r into the database in one
// transaction, committed only after the footer's row counts and checksum
// match, so a cut-off stream changes nothing. Columns are matched by name:
// a column the file lacks takes the database default, a column the
// database lacks (a newer version's file) stops the import. Leases of
// unfinished runs are cleared so the workers here pick them up again.
// Retention is not applied here; the caller runs Cleanup afterwards.
func (s *Store) Import(ctx context.Context, r io.Reader, opt ImportOptions) (ImportStats, error) {
	st := ImportStats{Rows: map[string]int{}}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return st, fmt.Errorf("import: not a gzip stream: %w", err)
	}
	br := bufio.NewReaderSize(gz, 64<<10)
	h := sha256.New()
	next := func() (map[string]json.RawMessage, []byte, error) {
		b, err := br.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil, errors.New("import: the file ends before its footer (cut off?)")
			}
			return nil, nil, fmt.Errorf("import: %w", err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil || len(m) != 1 {
			return nil, nil, fmt.Errorf("import: bad line: %.80s", b)
		}
		return m, b, nil
	}
	m, b, err := next()
	if err != nil {
		return st, err
	}
	h.Write(b)
	if err := json.Unmarshal(m["header"], &st.Header); err != nil || m["header"] == nil {
		return st, errors.New("import: no header (not a fedisum export?)")
	}
	if st.Header.Format != ExportFormat || st.Header.Version < 3 || st.Header.Version > ExportVersion {
		return st, fmt.Errorf("import: unsupported file %q version %d", st.Header.Format, st.Header.Version)
	}
	if opt.Check != nil {
		if err := opt.Check(st.Header); err != nil {
			return st, err
		}
	}

	defs := schemaTables()
	dbCols := map[string]map[string]bool{}
	for _, t := range exportTables {
		cols, err := s.tableColumns(ctx, t)
		if err != nil {
			return st, err
		}
		dbCols[t] = cols
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	if opt.Replace {
		for t := range defs {
			qq := `DELETE FROM ` + q(t)
			var args []any
			if t == "bot_state" {
				qq += localKeysCond
				args = append(args, localKeys...)
			}
			if _, err := tx.ExecContext(ctx, qq, args...); err != nil {
				return st, err
			}
		}
	} else {
		for _, t := range exportTables {
			qq := `SELECT COUNT(*) FROM ` + q(t)
			var args []any
			if t == "bot_state" {
				qq += localKeysCond
				args = append(args, localKeys...)
			}
			var n int
			if err := tx.QueryRowContext(ctx, qq, args...).Scan(&n); err != nil {
				return st, err
			}
			if n > 0 {
				return st, fmt.Errorf("import: %w (%s has %d rows)", ErrNotEmpty, t, n)
			}
		}
	}

	var (
		table    string
		cols     []string
		buf      [][]any
		seen     = map[string]bool{}
		seenCols = map[string]map[string]bool{}
	)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if opt.SkipAPITokens && table == "api_tokens" {
			buf = buf[:0] // counted in st.Rows, not written
			return nil
		}
		qc := make([]string, len(cols))
		for i, c := range cols {
			qc[i] = q(c)
		}
		ph := "(" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ")"
		var sb strings.Builder
		sb.WriteString("INSERT INTO " + q(table) + " (" + strings.Join(qc, ",") + ") VALUES ")
		args := make([]any, 0, len(buf)*len(cols))
		for i, r := range buf {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(ph)
			args = append(args, r...)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("import %s: %w", table, err)
		}
		buf = buf[:0]
		return nil
	}
	for {
		m, b, err := next()
		if err != nil {
			return st, err
		}
		if raw, ok := m["footer"]; ok {
			if err := flush(); err != nil {
				return st, err
			}
			var f footer
			if err := json.Unmarshal(raw, &f); err != nil {
				return st, fmt.Errorf("import: bad footer: %w", err)
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
				return st, errors.New("import: checksum mismatch (file damaged)")
			}
			for t, n := range f.Rows {
				if st.Rows[t] != n {
					return st, fmt.Errorf("import: %s has %d rows, footer says %d", t, st.Rows[t], n)
				}
			}
			for t, n := range st.Rows {
				if f.Rows[t] != n {
					return st, fmt.Errorf("import: %s has %d rows, footer says %d", t, n, f.Rows[t])
				}
			}
			// reading to the end also checks the gzip trailer (CRC, length)
			if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
				if err == nil {
					err = errors.New("data after the footer")
				}
				return st, fmt.Errorf("import: %w", err)
			}
			break
		}
		h.Write(b)
		if raw, ok := m["table"]; ok {
			if err := flush(); err != nil {
				return st, err
			}
			var tl tableLine
			if err := json.Unmarshal(raw, &tl); err != nil {
				return st, fmt.Errorf("import: bad table line: %w", err)
			}
			have, ok := dbCols[tl.Name]
			if !ok {
				return st, fmt.Errorf("import: unknown table %q (file from a newer version?)", tl.Name)
			}
			if seen[tl.Name] {
				return st, fmt.Errorf("import: table %q twice", tl.Name)
			}
			seen[tl.Name] = true
			for _, c := range tl.Columns {
				if !have[c] {
					return st, fmt.Errorf("import: %s.%s does not exist here (file from a newer version?)", tl.Name, c)
				}
			}
			table, cols = tl.Name, tl.Columns
			seenCols[table] = map[string]bool{}
			for _, c := range cols {
				seenCols[table][c] = true
			}
			st.Rows[table] = 0
			continue
		}
		raw, ok := m["row"]
		if !ok {
			return st, fmt.Errorf("import: unknown line: %.80s", b)
		}
		if table == "" {
			return st, errors.New("import: row before any table")
		}
		row, err := decodeRow(raw, len(cols))
		if err != nil {
			return st, fmt.Errorf("import %s row %d: %w", table, st.Rows[table]+1, err)
		}
		buf = append(buf, row)
		st.Rows[table]++
		if len(buf) >= importBatch {
			if err := flush(); err != nil {
				return st, err
			}
		}
	}
	// A v3 file has no run_notes.source_key / run_quota.weight: the
	// columns took their defaults ('' / 0) on insert, so backfill them
	// the way schema step 5 does.
	if c, ok := seenCols["run_notes"]; ok && !c["source_key"] {
		if _, err := tx.ExecContext(ctx, `UPDATE run_notes SET source_key='htl' WHERE kind='tl' AND source_key=''`); err != nil {
			return st, err
		}
	}
	if c, ok := seenCols["run_quota"]; ok && !c["weight"] {
		if _, err := tx.ExecContext(ctx, `UPDATE run_quota SET weight=counted`); err != nil {
			return st, err
		}
	}
	// the workers that held leases are on the old server
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET lease_until=NULL, lease_owner=NULL WHERE lease_until IS NOT NULL OR lease_owner IS NOT NULL`); err != nil {
		return st, err
	}
	if opt.DropActive {
		n, err := dropActive(ctx, tx)
		if err != nil {
			return st, err
		}
		st.Dropped = n
	}
	return st, tx.Commit()
}

// dropActive fails every unfinished run as ErrMoved, like an expired run:
// intermediate data deleted, slot freed, not counted toward the daily cap.
// A run already delivering has its summary and is left to finish (the same
// exception as ExpireRuns).
func dropActive(ctx context.Context, tx *Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM runs WHERE state NOT IN ('done','failed','delivering')`)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	now := Now()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET state='failed', error=?, attempts=0, next_ms=?, updated_ms=? WHERE id=?`, ErrMoved, now, now, id); err != nil {
			return 0, err
		}
		if err := finished(ctx, tx, id, StateFailed); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// tableColumns returns the column names of a table in this database.
func (s *Store) tableColumns(ctx context.Context, t string) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT * FROM `+q(t)+` WHERE 1=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range cols {
		out[c] = true
	}
	return out, nil
}

// decodeRow turns a row line into driver values: integers stay int64,
// {"b64":…} becomes []byte.
func decodeRow(raw json.RawMessage, n int) ([]any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var vals []any
	if err := d.Decode(&vals); err != nil {
		return nil, err
	}
	if len(vals) != n {
		return nil, fmt.Errorf("%d values for %d columns", len(vals), n)
	}
	for i, v := range vals {
		switch x := v.(type) {
		case json.Number:
			if k, err := x.Int64(); err == nil {
				vals[i] = k
			} else if f, err := x.Float64(); err == nil {
				vals[i] = f
			} else {
				return nil, err
			}
		case map[string]any:
			s, ok := x["b64"].(string)
			if !ok || len(x) != 1 {
				return nil, errors.New("object value other than {\"b64\":…}")
			}
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, err
			}
			vals[i] = b
		case string, nil, bool:
		default:
			return nil, fmt.Errorf("unsupported value %T", v)
		}
	}
	return vals, nil
}
