package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// rekey re-seals every stored secret with the current key (spec §22.3) and
// returns how many values are still not on it. With check it only counts.
func rekey(ctx context.Context, st *store.Store, box *secret.Box, out io.Writer, check, logoutAll bool) (int, error) {
	if logoutAll {
		n, err := st.DeleteAllWebSessions(ctx)
		if err != nil {
			return 0, err
		}
		fmt.Fprintf(out, "deleted %d login sessions\n", n)
	}
	if !check {
		for _, c := range store.SealedColumns {
			rs, err := st.Rekey(ctx, c, box.KID(), func(v string) (string, error) {
				if c.IsPlain(v) {
					return box.Seal(v)
				}
				p, err := box.Open(v)
				if err != nil {
					return "", err
				}
				return box.Seal(p)
			})
			if err != nil {
				return 0, fmt.Errorf("rekey %s: %w", c.Name(), err)
			}
			fmt.Fprintf(out, "%s: rewrote %d, unreadable %d, changed meanwhile %d\n", c.Name(), rs.Rewritten, rs.Failed, rs.Changed)
		}
	}
	counts, err := st.SealedKIDs(ctx)
	if err != nil {
		return 0, err
	}
	left := 0
	for _, c := range store.SealedColumns {
		m := counts[c.Name()]
		for _, k := range slices.Sorted(maps.Keys(m)) {
			label := "unknown key"
			switch {
			case k == box.KID():
				label = "current"
			case box.Has(k):
				label = "previous"
			case k == store.KIDLegacy:
				label = "old format, needs rekey"
			case k == store.KIDPlain:
				label = "plaintext, needs rekey"
			}
			if k != box.KID() {
				left += m[k]
			}
			fmt.Fprintf(out, "%s\t%s\t%d\t%s\n", c.Name(), k, m[k], label)
		}
	}
	if left == 0 {
		fmt.Fprintf(out, "all stored secrets use the current key %s\n", box.KID())
	} else {
		fmt.Fprintf(out, "%d stored values are not on the current key %s\n", left, box.KID())
	}
	return left, nil
}
