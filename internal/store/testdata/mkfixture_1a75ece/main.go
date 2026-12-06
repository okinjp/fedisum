// mkfixture builds a SQLite database with the store API of fedisum 1a75ece
// (2026-12-05) and prints it as SQL (schema + INSERTs): the source of
// ../upgrade_from_1a75ece.sql. It does not build against the current tree
// (the old API differs); to regenerate:
//
//	git worktree add --detach /tmp/fedisum-1a75ece 1a75ece
//	mkdir -p /tmp/fedisum-1a75ece/cmd/mkfixture
//	cp internal/store/testdata/mkfixture_1a75ece/main.go /tmp/fedisum-1a75ece/cmd/mkfixture/
//	(cd /tmp/fedisum-1a75ece && go run ./cmd/mkfixture) > internal/store/testdata/upgrade_from_1a75ece.sql
//
// Timestamps written with Now() differ on each run; the test does not
// depend on them.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	ctx := context.Background()
	dir, _ := os.MkdirTemp("", "mkfixture")
	defer os.RemoveAll(dir)
	st, err := store.Open(filepath.Join(dir, "old.db"))
	must(err)
	must(st.Migrate(ctx))
	box, err := secret.New([]byte(strings.Repeat("x", 32)))
	must(err)
	enc, _ := box.Seal("old-token")

	const host = "mi.example"
	id, err := st.UpsertAccount(ctx, store.Account{ID: "acc-old", Host: host, RemoteUserID: "uid-old", Username: "olduser", TokenEnc: enc})
	must(err)
	fil, _ := box.Seal(`{"users":["spam@mi.example"]}`)
	must(st.SetFilters(ctx, id, fil))
	must(st.SetLastUntil(ctx, id, 1764986400000))
	owner := store.OwnerKey(host, "uid-old")

	// a finished run with its result
	must(st.CreateRun(ctx, store.Run{ID: "run-done", AccountID: id, OwnerKey: owner, SinceMs: 1764900000000, UntilMs: 1764986400000, PeriodKind: store.PeriodSinceLast, Lang: "ja"}))
	var res pipeline.Result
	res.Version, res.RunID, res.Lang = pipeline.ResultVersion, "run-done", "ja"
	res.Period.SinceMs, res.Period.UntilMs = 1764900000000, 1764986400000
	f := false
	res.Private = &f
	res.Account, res.Headline = "@olduser@mi.example", "旧版で作ったまとめ"
	res.Stats.Fetched, res.Stats.Summarized = 3, 2
	res.Topics = []pipeline.Topic{{Title: "旧版の話題", Summary: "アップグレード試験用", Importance: 2,
		Notes: []pipeline.NoteRef{{URL: "https://mi.example/notes/n1", Author: "@u1", Excerpt: "こんにちは", Acct: "u1@mi.example"}}}}
	res.Notable = []pipeline.Notable{}
	res.Mentions = []pipeline.NoteRef{}
	rj, _ := json.Marshal(res)
	must(st.Finish(ctx, "run-done", "pub-old", `{"fetched":3}`, string(rj)))
	must(st.Advance(ctx, "run-done", store.StateDone, nil, 0))

	// an unfinished run with intermediate rows
	must(st.CreateRun(ctx, store.Run{ID: "run-open", AccountID: id, OwnerKey: owner, SinceMs: 1764986400000, UntilMs: 1765000000000, PeriodKind: store.PeriodExplicit}))
	cur := "n9"
	must(st.Advance(ctx, "run-open", store.StateMapping, &cur, 0))
	must(st.PutNotes(ctx, "run-open", []store.RunNote{
		{NoteID: "n2", Kind: "tl", CreatedMs: 1764990000000, AuthorID: "a1", NormJSON: `{"id":"n2","text":"ノート2"}`},
		{NoteID: "n3", Kind: "mention", CreatedMs: 1764990001000, AuthorID: "a2", NormJSON: `{"id":"n3","text":"メンション"}`, Excluded: sql.NullString{String: "private", Valid: true}},
	}))
	must(st.PutChunks(ctx, "run-open", []store.Chunk{{Idx: 0, NoteIDs: `["n2"]`}}))

	// a failed run
	must(st.CreateRun(ctx, store.Run{ID: "run-failed", AccountID: id, OwnerKey: owner, SinceMs: 1, UntilMs: 2}))
	_, err = st.Fail(ctx, "run-failed", "llm: http 500", store.Now(), 1)
	must(err)

	must(st.PutAuthor(ctx, host, "a1", false))
	must(st.SetKV(ctx, "bot_since", "n0"))
	must(st.CreateWebSession(ctx, "sess-old", id, time.Hour))
	must(st.UpdateLLMState(ctx, "local", func(s *llm.State) error { return nil }))
	_, err = st.UpsertPassiveUser(ctx, store.PassiveUser{ID: "pas-old", Host: host, Username: "passive", BotUserID: "bot-u1"})
	must(err)

	dump(st.DB)
}

func dump(db *sql.DB) {
	w := os.Stdout
	fmt.Fprintln(w, "-- fedisum 1a75ece (2026-12-05) SQLite database, made by its store API.")
	fmt.Fprintln(w, "-- Schema from sqlite_master, then every row. Used by TestUpgradeFrom1a75ece.")
	rows, err := db.Query(`SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END, name`)
	must(err)
	type obj struct{ typ, name, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		must(rows.Scan(&o.typ, &o.name, &o.sql))
		objs = append(objs, o)
	}
	rows.Close()
	fmt.Fprintln(w, "BEGIN;")
	for _, o := range objs {
		if o.typ == "table" {
			fmt.Fprintf(w, "%s;\n", o.sql)
		}
	}
	for _, o := range objs {
		if o.typ != "table" {
			continue
		}
		r, err := db.Query(`SELECT * FROM "` + o.name + `" ORDER BY 1`)
		must(err)
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			must(r.Scan(ptrs...))
			lits := make([]string, len(vals))
			for i, v := range vals {
				switch x := v.(type) {
				case nil:
					lits[i] = "NULL"
				case int64:
					lits[i] = fmt.Sprint(x)
				case float64:
					lits[i] = fmt.Sprint(x)
				case []byte:
					lits[i] = "'" + strings.ReplaceAll(string(x), "'", "''") + "'"
				case string:
					lits[i] = "'" + strings.ReplaceAll(x, "'", "''") + "'"
				default:
					panic(fmt.Sprintf("%T", v))
				}
			}
			fmt.Fprintf(w, "INSERT INTO %s(%s) VALUES(%s);\n", o.name, quoteCols(cols), strings.Join(lits, ","))
		}
		r.Close()
	}
	for _, o := range objs {
		if o.typ != "table" {
			fmt.Fprintf(w, "%s;\n", o.sql)
		}
	}
	fmt.Fprintln(w, "COMMIT;")
}

func quoteCols(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = `"` + c + `"`
	}
	return strings.Join(q, ",")
}
