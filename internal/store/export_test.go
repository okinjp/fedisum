package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

// Every table of the schema is either exported or deliberately left out,
// so a new table cannot silently miss the export.
func TestExportCoversEveryTable(t *testing.T) {
	defs := schemaTables()
	if len(defs) < 13 {
		t.Fatalf("schema parse found %d tables", len(defs))
	}
	in := map[string]bool{}
	for _, tb := range exportTables {
		if _, ok := defs[tb]; !ok {
			t.Errorf("exported table %s is not in the schema", tb)
		}
		if _, ok := notExported[tb]; ok {
			t.Errorf("%s is both exported and not", tb)
		}
		in[tb] = true
	}
	for tb, d := range defs {
		if _, ok := notExported[tb]; !ok && !in[tb] {
			t.Errorf("table %s is neither exported nor listed in notExported", tb)
		}
		if len(d.pk) == 0 || len(d.cols) == 0 {
			t.Errorf("table %s: columns %v pk %v", tb, d.cols, d.pk)
		}
	}
	// the per-server bot_state keys: each listed with a reason and skipped
	if len(localKeys) != len(notExportedKeys) {
		t.Errorf("localKeys %v vs notExportedKeys %v", localKeys, notExportedKeys)
	}
	for _, k := range localKeys {
		if notExportedKeys[k.(string)] == "" {
			t.Errorf("bot_state key %v skipped without a reason", k)
		}
	}
	for _, k := range []string{MaintenanceKey, MaintenanceMessageKey} {
		if _, ok := notExportedKeys[k]; !ok {
			t.Errorf("bot_state key %s would be exported", k)
		}
	}
	if c := defs["runs"].cols; c[5].name != "cursor" || !isIntType(defs["runs"].cols[6].typ) {
		t.Errorf("runs columns: %v", c)
	}
	if !reflect.DeepEqual(defs["run_notes"].pk, []string{"run_id", "note_id", "kind"}) {
		t.Errorf("run_notes pk %v", defs["run_notes"].pk)
	}
}

func exec(t *testing.T, s *Store, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// fillSource puts rows in every table: some to carry, some that the export
// leaves out (sessions, expired rows, the freeze flag).
func fillSource(t *testing.T, s *Store) {
	t.Helper()
	now := Now()
	old := now - 40*24*3600*1000
	exec(t, s,
		`INSERT INTO accounts(id,host,remote_user_id,username,token_enc,settings_json,filters_json,created_ms) VALUES('a1','h.example','u1','alice','v1.0123abcd.xx','{}',NULL,1)`,
		fmt.Sprintf(`INSERT INTO passive_users(id,host,username,bot_user_id,created_ms) VALUES('p1','h.example','bob','b1',%d)`, now),
		fmt.Sprintf(`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,owner_key,active_key,lease_until,lease_owner,`+"`cursor`"+`) VALUES('r1','a1',0,1,'mapping',0,0,%d,%d,'a1','a1',%d,'w1','c')`, now, now, now+60000),
		fmt.Sprintf(`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,result_json,public_id,finished_ms,mode) VALUES('r2','p1',0,1,'done',0,0,%d,%d,'{"version":2,"t":"日本語"}','pub2',%d,'passive')`, now, now, now),
		fmt.Sprintf(`INSERT INTO runs(id,account_id,since_ms,until_ms,state,next_ms,attempts,created_ms,updated_ms,finished_ms) VALUES('r3','a1',0,1,'done',0,0,%d,%d,%d)`, old, old, old),
		fmt.Sprintf(`INSERT INTO run_quota(run_id,owner_key,created_ms,counted) VALUES('r1','a1',%d,1),('r0','a1',%d,1)`, now, old),
		`INSERT INTO run_chunks(run_id,idx,note_ids,state) VALUES('r1',0,'["n"]','pending')`,
		`INSERT INTO run_followees(run_id,user_id,acct,is_local,state,notes,`+"`cursor`"+`) VALUES('r1','f1','@f',1,'pending',0,'cur')`,
		`INSERT INTO bot_state(k,v) VALUES('mentions_cursor','9z'),('maintenance','1'),('maintenance_message','old server')`,
		fmt.Sprintf(`INSERT INTO bot_seen(note_id,created_ms,done) VALUES('m1',%d,1),('m0',%d,1)`, now, old),
		fmt.Sprintf(`INSERT INTO author_cache(host,user_id,nobot,fetched_ms) VALUES('h','u',1,%d),('h','v',0,%d)`, now, old),
		`INSERT INTO llm_state(provider,state) VALUES('mistral','{"until":5}')`,
		fmt.Sprintf(`INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES('s1','a1',%d,%d)`, now, now+1e9),
		fmt.Sprintf(`INSERT INTO miauth_sessions(session,host,created_ms) VALUES('ms','h',%d)`, now),
	)
	// enough notes for more than one INSERT batch, and a value that is not UTF-8
	notes := make([]RunNote, 0, importBatch+30)
	for i := range importBatch + 30 {
		notes = append(notes, RunNote{NoteID: fmt.Sprintf("n%04d", i), Kind: "tl", CreatedMs: int64(i), AuthorID: "x", NormJSON: `{"text":"ノート"}`})
	}
	if err := s.PutNotes(context.Background(), "r1", notes); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE run_notes SET norm_json=? WHERE note_id='n0001'`, string([]byte{0xff, 'a'})); err != nil {
		t.Fatal(err)
	}
}

// dump returns a table's rows in primary-key order as strings.
func dump(t *testing.T, s *Store, table string) []string {
	t.Helper()
	pk := schemaTables()[table].pk
	rows, err := s.DB.Query(`SELECT * FROM ` + table + ` ORDER BY ` + strings.Join(pk, ","))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		v := make([]any, len(cols))
		p := make([]any, len(cols))
		for i := range v {
			p[i] = &v[i]
		}
		if err := rows.Scan(p...); err != nil {
			t.Fatal(err)
		}
		for i, x := range v {
			if b, ok := x.([]byte); ok {
				v[i] = string(b)
			}
		}
		out = append(out, fmt.Sprint(v))
	}
	return out
}

func exportOf(t *testing.T, s *Store) []byte {
	t.Helper()
	var buf bytes.Buffer
	st, err := s.Export(context.Background(), &buf, ExportOptions{AppVersion: "test", BaseURL: "https://sum.example",
		KID: func(c SealedColumn, v string) string { return v[3:11] }})
	if err != nil {
		t.Fatal(err)
	}
	if st.Rows["run_notes"] != importBatch+30 {
		t.Fatalf("export stats %+v", st)
	}
	return buf.Bytes()
}

func TestExportImportRoundTrip(t *testing.T) {
	ctx := context.Background()
	src, _ := openTest(t)
	fillSource(t, src)
	file := exportOf(t, src)

	dst, _ := openTest(t)
	// a column the file lacks takes its default
	exec(t, dst, `ALTER TABLE llm_state ADD COLUMN extra VARCHAR(8) NOT NULL DEFAULT 'd'`)
	var hdr Header
	st, err := dst.Import(ctx, bytes.NewReader(file), ImportOptions{Check: func(h Header) error { hdr = h; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Format != ExportFormat || hdr.Version != 1 || hdr.AppVersion != "test" || hdr.BaseURL != "https://sum.example" ||
		!reflect.DeepEqual(hdr.KIDs, []string{"0123abcd"}) || hdr.Dialect != "sqlite" || hdr.CreatedMs == 0 {
		t.Errorf("header %+v", hdr)
	}
	if st.Rows["runs"] != 2 || st.Rows["bot_seen"] != 1 || st.Rows["author_cache"] != 1 || st.Rows["run_quota"] != 1 || st.Dropped != 0 {
		t.Errorf("rows %+v", st.Rows)
	}
	for _, tb := range []string{"accounts", "passive_users", "run_notes", "run_chunks", "run_followees", "run_quota", "bot_seen", "author_cache"} {
		want := dump(t, src, tb)
		switch tb { // the expired row stays behind
		case "run_quota", "bot_seen": // r0 / m0 sort first
			want = want[1:]
		case "author_cache": // (h,v) sorts last
			want = want[:1]
		}
		if got := dump(t, dst, tb); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", tb, got, want)
		}
	}
	if got := dump(t, dst, "llm_state"); len(got) != 1 || !strings.HasSuffix(got[0], " d]") {
		t.Errorf("llm_state %v", got)
	}
	var bad string
	if err := dst.DB.QueryRow(`SELECT norm_json FROM run_notes WHERE note_id='n0001'`).Scan(&bad); err != nil || bad != string([]byte{0xff, 'a'}) {
		t.Errorf("binary value: %q %v", bad, err)
	}
	// runs: the old finished one is left out; the running one keeps its
	// work but loses its lease
	r1, err := dst.GetRun(ctx, "r1")
	if err != nil || r1.State != StateMapping || r1.Cursor.String != "c" {
		t.Errorf("r1 %v %+v", err, r1)
	}
	if n := count(t, dst, `SELECT COUNT(*) FROM runs WHERE id='r1' AND lease_until IS NULL AND lease_owner IS NULL AND active_key='a1'`); n != 1 {
		t.Error("r1 kept its lease or lost its slot")
	}
	if r2, err := dst.GetRun(ctx, "r2"); err != nil || r2.ResultJSON.String != `{"version":2,"t":"日本語"}` || r2.PublicID.String != "pub2" {
		t.Errorf("r2 %v %+v", err, r2)
	}
	if _, err := dst.GetRun(ctx, "r3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired run imported: %v", err)
	}
	if got := dump(t, dst, "bot_state"); !reflect.DeepEqual(got, []string{"[mentions_cursor 9z]"}) {
		t.Errorf("bot_state %v", got)
	}
	if n := count(t, dst, `SELECT COUNT(*) FROM web_sessions`) + count(t, dst, `SELECT COUNT(*) FROM miauth_sessions`); n != 0 {
		t.Errorf("sessions imported: %d", n)
	}

	// a second import needs --replace
	if _, err := dst.Import(ctx, bytes.NewReader(file), ImportOptions{}); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("non-empty: %v", err)
	}
	exec(t, dst, `INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES('s9','a1',1,2)`, `INSERT INTO bot_state(k,v) VALUES('maintenance','1'),('maintenance_message','m')`)
	st, err = dst.Import(ctx, bytes.NewReader(file), ImportOptions{Replace: true, DropActive: true})
	if err != nil || st.Dropped != 1 {
		t.Fatalf("replace: %v %+v", err, st)
	}
	r1, _ = dst.GetRun(ctx, "r1")
	if r1.State != StateFailed || r1.Error.String != ErrMoved {
		t.Errorf("dropped run %+v", r1)
	}
	if n := count(t, dst, `SELECT COUNT(*) FROM runs WHERE id='r1' AND active_key IS NULL AND finished_ms IS NOT NULL`); n != 1 {
		t.Error("dropped run kept its slot")
	}
	if n := count(t, dst, `SELECT COUNT(*) FROM run_notes`) + count(t, dst, `SELECT COUNT(*) FROM web_sessions`); n != 0 {
		t.Errorf("left after replace / drop: %d", n)
	}
	if n := count(t, dst, `SELECT counted FROM run_quota WHERE run_id='r1'`); n != 0 {
		t.Error("dropped run still counted")
	}
	if n := count(t, dst, `SELECT COUNT(*) FROM bot_state WHERE k IN ('maintenance','maintenance_message')`); n != 2 {
		t.Error("replace removed this server's freeze flag or message")
	}
}

func regzip(t *testing.T, file []byte, edit func(string) string) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(edit(string(raw))))
	zw.Close()
	return buf.Bytes()
}

// A damaged or cut-off file changes nothing.
func TestImportRollsBack(t *testing.T) {
	ctx := context.Background()
	src, _ := openTest(t)
	fillSource(t, src)
	file := exportOf(t, src)
	cases := map[string][]byte{
		"cut stream": file[:len(file)/2],
		"no footer": regzip(t, file, func(s string) string {
			return s[:strings.Index(s, `{"footer"`)]
		}),
		"bad checksum": regzip(t, file, func(s string) string {
			return strings.Replace(s, `"sha256":"`, `"sha256":"00`, 1)
		}),
		"changed row": regzip(t, file, func(s string) string { return strings.Replace(s, "alice", "mallory", 1) }),
		"wrong count": regzip(t, file, func(s string) string { return strings.Replace(s, `"accounts":1`, `"accounts":2`, 1) }),
		"unknown column": regzip(t, file, func(s string) string {
			return strings.Replace(s, `"columns":["provider","state"]`, `"columns":["provider","state2"]`, 1)
		}),
		"unknown table": regzip(t, file, func(s string) string { return strings.Replace(s, `"name":"llm_state"`, `"name":"llm_future"`, 1) }),
		"newer version": regzip(t, file, func(s string) string { return strings.Replace(s, `"version":1`, `"version":2`, 1) }),
		"not gzip":      []byte("hello"),
	}
	for name, f := range cases {
		dst, _ := openTest(t)
		if _, err := dst.Import(ctx, bytes.NewReader(f), ImportOptions{}); err == nil {
			t.Errorf("%s: imported", name)
		}
		for _, tb := range exportTables {
			if n := count(t, dst, `SELECT COUNT(*) FROM `+tb); n != 0 {
				t.Errorf("%s: %d rows left in %s", name, n, tb)
			}
		}
	}
	// the header check runs before anything is written
	dst, _ := openTest(t)
	stop := errors.New("unknown key")
	if _, err := dst.Import(ctx, bytes.NewReader(file), ImportOptions{Check: func(Header) error { return stop }}); !errors.Is(err, stop) {
		t.Errorf("check: %v", err)
	}
}

func TestSnapshotBeginSQL(t *testing.T) {
	if got := SQLite.snapshotBegin(); !reflect.DeepEqual(got, []string{"BEGIN"}) {
		t.Errorf("sqlite %v", got)
	}
	if got := MySQL.snapshotBegin(); len(got) != 2 || !strings.Contains(got[0], "REPEATABLE READ") || !strings.Contains(got[1], "WITH CONSISTENT SNAPSHOT") {
		t.Errorf("mysql %v", got)
	}
}
