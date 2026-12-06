package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// SealedColumn is a column holding secret.Box ciphertext. Every column
// written with Seal must be listed in SealedColumns so `fedisum rekey`
// re-encrypts it and export records its key ids (spec §22.3).
type SealedColumn struct {
	Table, Key, Col string
	// PlainPrefix marks legacy plaintext values that may still be stored
	// (filters_json before 2026-11-28 began with '{'); "" if none.
	PlainPrefix string
}

var SealedColumns = []SealedColumn{
	{Table: "accounts", Key: "id", Col: "token_enc"},
	{Table: "accounts", Key: "id", Col: "filters_json", PlainPrefix: "{"},
	{Table: "account_tokens", Key: "id", Col: "token_enc"},
	{Table: "token_revocations", Key: "id", Col: "token_enc"},
	{Table: "oauth_apps", Key: "host", Col: "client_secret_enc"},
	{Table: "oauth_states", Key: "state", Col: "verifier_enc"},
}

// Name is "table.column".
func (c SealedColumn) Name() string { return c.Table + "." + c.Col }

// Key-id buckets reported by SealedKIDs besides the 8-hex key ids.
const (
	KIDLegacy = "legacy" // unprefixed ciphertext from before key rotation
	KIDPlain  = "plain"  // legacy plaintext (PlainPrefix)
)

// SealedKIDs counts the stored values of each sealed column by key id
// ("v1.<kid>." prefix), KIDLegacy or KIDPlain. SUBSTR and LIKE are the
// same in SQLite, MySQL and PostgreSQL.
func (s *Store) SealedKIDs(ctx context.Context) (map[string]map[string]int, error) {
	out := map[string]map[string]int{}
	for _, c := range SealedColumns {
		plain := "'-'"
		if c.PlainPrefix != "" {
			plain = "'" + c.PlainPrefix + "%'"
		}
		q := fmt.Sprintf(`SELECT CASE WHEN %[1]s LIKE 'v1.%%' THEN SUBSTR(%[1]s,4,8) WHEN %[1]s LIKE %[3]s THEN '%[4]s' ELSE '%[5]s' END, COUNT(*) FROM %[2]s WHERE %[1]s IS NOT NULL AND %[1]s <> '' GROUP BY 1`,
			c.Col, c.Table, plain, KIDPlain, KIDLegacy)
		rows, err := s.DB.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		m := map[string]int{}
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				rows.Close()
				return nil, err
			}
			m[k] += n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out[c.Name()] = m
	}
	return out, nil
}

// RekeyStats is what Rekey did to one column.
type RekeyStats struct {
	Rewritten int // re-sealed with the current key
	Failed    int // could not be opened with any key (left as is)
	Changed   int // changed by someone else between read and write (left; the writer used the current key)
}

// RekeyBatch: rows per short transaction.
const RekeyBatch = 100

// Rekey re-seals every value of c not already sealed with currentKID,
// RekeyBatch rows per transaction in primary-key order, so it can run while
// fedisum serves and can be stopped and re-run (it is idempotent). reseal
// turns a stored value into one sealed with the current key; an error
// leaves the row as it is and counts it as Failed. A row is only written if
// it still holds the value that was read, so a concurrent update (a new
// login, a filter refresh) is never overwritten.
func (s *Store) Rekey(ctx context.Context, c SealedColumn, currentKID string, reseal func(string) (string, error)) (RekeyStats, error) {
	var st RekeyStats
	sel := fmt.Sprintf(`SELECT %[1]s, %[2]s FROM %[3]s WHERE %[2]s IS NOT NULL AND %[2]s <> '' AND %[2]s NOT LIKE ? AND %[1]s > ? ORDER BY %[1]s LIMIT %[4]d`,
		c.Key, c.Col, c.Table, RekeyBatch)
	upd := fmt.Sprintf(`UPDATE %[3]s SET %[2]s=? WHERE %[1]s=? AND %[2]s=?`, c.Key, c.Col, c.Table)
	cur := "v1." + currentKID + ".%"
	last := ""
	for {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		n, err := s.rekeyBatch(ctx, sel, upd, cur, &last, reseal, &st)
		if err != nil {
			return st, err
		}
		if n < RekeyBatch {
			return st, nil
		}
	}
}

func (s *Store) rekeyBatch(ctx context.Context, sel, upd, cur string, last *string, reseal func(string) (string, error), st *RekeyStats) (n int, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	rows, err := tx.QueryContext(ctx, sel, cur, *last)
	if err != nil {
		return 0, err
	}
	type kv struct{ k, v string }
	var batch []kv
	for rows.Next() {
		var r kv
		if err = rows.Scan(&r.k, &r.v); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	for _, r := range batch {
		*last = r.k
		nv, rerr := reseal(r.v)
		if rerr != nil {
			st.Failed++
			continue
		}
		var res sql.Result
		if res, err = tx.ExecContext(ctx, upd, nv, r.k, r.v); err != nil {
			return 0, err
		}
		if a, _ := res.RowsAffected(); a == 1 {
			st.Rewritten++
		} else {
			st.Changed++
		}
	}
	return len(batch), tx.Commit()
}

// DeleteAllWebSessions logs everyone out (rekey --logout-all, after a leak).
func (s *Store) DeleteAllWebSessions(ctx context.Context) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// IsPlain reports a legacy plaintext value of c.
func (c SealedColumn) IsPlain(v string) bool {
	return c.PlainPrefix != "" && strings.HasPrefix(v, c.PlainPrefix)
}
