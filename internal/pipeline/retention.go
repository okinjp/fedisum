package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// DefaultExcerptChars is retention.excerpt_chars' default.
const DefaultExcerptChars = 40

// MigrateStats counts what MigrateResults did.
type MigrateStats struct {
	Converted int // results rewritten in the current format
	Deleted   int // results that could not be read (deleted)
}

// MigrateResults rewrites results saved before 2026-11-28 (no "version")
// in the current format, so no stored result keeps a note's text:
//
//   - a note reference keeps url, author, acct, renoted_by and channel; its
//     id, text and match (passive: the raw "cw\ntext" up to 3000
//     characters) are dropped. Topic and notable notes never had a text of
//     their own, so their excerpt is empty (the raw match cannot be split
//     into CW and body safely);
//   - a mention's text (up to 200 characters, or "[CW: …]") becomes an
//     excerpt of excerptChars (the CW text for a CW mention);
//   - a result that is not valid JSON of the old shape is deleted (its page
//     then answers 410 like an expired one).
//
// Results already in the current format are left alone, so it runs on
// every start (after store.Migrate).
func MigrateResults(ctx context.Context, st *store.Store, excerptChars int) (MigrateStats, error) {
	var ms MigrateStats
	if excerptChars <= 0 {
		excerptChars = DefaultExcerptChars
	}
	rs, err := st.Results(ctx)
	if err != nil {
		return ms, err
	}
	for _, r := range rs {
		out, ok, err := convertResult(r.JSON, excerptChars)
		if err == nil && !ok {
			continue // current format
		}
		if err != nil {
			out = ""
			ms.Deleted++
		} else {
			ms.Converted++
		}
		if err := st.ReplaceResult(ctx, r.RunID, out); err != nil {
			return ms, err
		}
	}
	return ms, nil
}

var errBadResult = errors.New("unreadable result")

// convertResult returns the result in the current format and true, or
// false when it already is.
func convertResult(raw string, excerptChars int) (string, bool, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return "", false, errBadResult
	}
	if v, ok := m["version"].(float64); ok && int(v) >= ResultVersion {
		return "", false, nil
	}
	ref := func(v any, mention bool) (map[string]any, error) {
		o, ok := v.(map[string]any)
		if !ok {
			return nil, errBadResult
		}
		n := map[string]any{"url": str(o["url"]), "author": str(o["author"]), "excerpt": ""}
		for _, k := range []string{"acct", "renoted_by", "channel"} {
			if x, ok := o[k]; ok {
				n[k] = x
			}
		}
		if mention {
			t := str(o["text"])
			if strings.HasPrefix(t, "[CW: ") && strings.HasSuffix(t, "]") {
				n["excerpt"] = mfm.Excerpt("", strings.TrimSuffix(strings.TrimPrefix(t, "[CW: "), "]"), true, excerptChars)
				n["cw"] = true
			} else {
				n["excerpt"] = mfm.Excerpt(t, "", false, excerptChars)
			}
		}
		return n, nil
	}
	list := func(key string, f func(any) (any, error)) error {
		v, ok := m[key]
		if !ok || v == nil {
			return nil
		}
		arr, ok := v.([]any)
		if !ok {
			return errBadResult
		}
		for i, x := range arr {
			y, err := f(x)
			if err != nil {
				return err
			}
			arr[i] = y
		}
		return nil
	}
	err := list("topics", func(t any) (any, error) {
		to, ok := t.(map[string]any)
		if !ok {
			return nil, errBadResult
		}
		if ns, ok := to["notes"].([]any); ok {
			for i, n := range ns {
				r, err := ref(n, false)
				if err != nil {
					return nil, err
				}
				ns[i] = r
			}
		} else if to["notes"] != nil {
			return nil, errBadResult
		}
		return to, nil
	})
	if err == nil {
		err = list("notable", func(x any) (any, error) {
			o, ok := x.(map[string]any)
			if !ok {
				return nil, errBadResult
			}
			r, err := ref(o["note"], false)
			if err != nil {
				return nil, err
			}
			o["note"] = r
			return o, nil
		})
	}
	if err == nil {
		err = list("mentions", func(x any) (any, error) { return ref(x, true) })
	}
	if err != nil {
		return "", false, err
	}
	m["version"] = ResultVersion
	b, err := json.Marshal(m)
	if err != nil {
		return "", false, err
	}
	var check Result // the converted value must read as a Result
	if err := json.Unmarshal(b, &check); err != nil {
		return "", false, errBadResult
	}
	return string(b), true, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
