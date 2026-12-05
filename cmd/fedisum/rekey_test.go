package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// rekey moves every sealed value (prefixed with an old kid, legacy
// unprefixed, plaintext filters) onto the current key across several
// batches, leaves unreadable values alone, and is idempotent.
func TestRekey(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	oldM, newM := []byte(strings.Repeat("o", 32)), []byte(strings.Repeat("n", 32))
	old, _ := secret.New(oldM)
	box, _ := secret.New(newM, oldM)
	const n = 2*store.RekeyBatch + 7
	for i := range n {
		enc, _ := old.Seal(fmt.Sprintf("tok%d", i))
		switch i % 3 {
		case 1: // legacy: no "v1.<kid>." prefix
			enc = enc[strings.LastIndexByte(enc, '.')+1:]
		case 2:
			enc, _ = box.Seal(fmt.Sprintf("tok%d", i))
		}
		id, err := st.UpsertAccount(ctx, store.Account{ID: fmt.Sprintf("a%03d", i), Host: "h", RemoteUserID: fmt.Sprint(i), Username: "u", TokenEnc: enc})
		if err != nil {
			t.Fatal(err)
		}
		f := `{"users":[]}`
		if i%2 == 0 {
			f, _ = old.Seal(f)
		}
		if err := st.SetFilters(ctx, id, f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.UpsertAccount(ctx, store.Account{ID: "bad", Host: "h", RemoteUserID: "bad", Username: "u", TokenEnc: "v1.ffffffff.AAAA"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO web_sessions(id,account_id,created_ms,expires_ms) VALUES('s','a000',1,9999999999999)`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	left, err := rekey(ctx, st, box, &out, true, false)
	if err != nil || left != n-n/3+n+1 {
		t.Fatalf("check before: %d %v\n%s", left, err, out.String())
	}
	out.Reset()
	left, err = rekey(ctx, st, box, &out, false, true)
	if err != nil || left != 1 { // the unreadable one stays
		t.Fatalf("rekey: %d %v\n%s", left, err, out.String())
	}
	if !strings.Contains(out.String(), "deleted 1 login sessions") || !strings.Contains(out.String(), "ffffffff\t1\tunknown key") {
		t.Errorf("output:\n%s", out.String())
	}
	for i := range n {
		a, err := st.GetAccount(ctx, fmt.Sprintf("a%03d", i))
		if err != nil {
			t.Fatal(err)
		}
		if secret.KIDOf(a.TokenEnc) != box.KID() || secret.KIDOf(a.FiltersJSON.String) != box.KID() {
			t.Fatalf("a%03d not rekeyed: %q %q", i, a.TokenEnc, a.FiltersJSON.String)
		}
		if p, _ := box.Open(a.TokenEnc); p != fmt.Sprintf("tok%d", i) {
			t.Fatalf("a%03d token %q", i, p)
		}
		if p, _ := box.Open(a.FiltersJSON.String); p != `{"users":[]}` {
			t.Fatalf("a%03d filters %q", i, p)
		}
	}
	// again: nothing to do; the new key alone now opens everything
	out.Reset()
	if left, err = rekey(ctx, st, box, &out, false, false); err != nil || left != 1 || !strings.Contains(out.String(), "rewrote 0, unreadable 1") {
		t.Errorf("second rekey: %d %v\n%s", left, err, out.String())
	}
	if _, err := st.DB.ExecContext(ctx, `DELETE FROM accounts WHERE id='bad'`); err != nil {
		t.Fatal(err)
	}
	only, _ := secret.New(newM)
	if left, err = rekey(ctx, st, only, &out, true, false); err != nil || left != 0 {
		t.Errorf("check after: %d %v", left, err)
	}
}
