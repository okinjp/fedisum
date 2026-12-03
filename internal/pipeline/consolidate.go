package pipeline

import (
	"strings"
	"unicode"
)

// consolidate cleans the reduce step's topics and repairs the two ways small
// models fail to merge:
//
//  1. the same map candidate (input index "from") is claimed by two topics;
//  2. two topics are paraphrases of each other ("技術・ソフトウェアの議論" vs
//     "開発・技術の話題（ソフトウェア・ツール）").
//
// A later topic that hits either case is folded into the earlier one (output
// order is importance order, so the earlier one wins). Representative note IDs
// come from the source candidates; the model is not asked for them, which keeps
// the reply well under max_output_tokens.
func consolidate(topics []reduceTopic, cands []mapTopic, valid map[string]bool) []reduceTopic {
	claimed := map[int]int{} // candidate index -> output topic index
	var out []reduceTopic
	var grams []map[string]bool
	for _, t := range topics {
		t.Title = strings.TrimSpace(t.Title)
		if t.Title == "" {
			continue
		}
		if t.Importance < 1 || t.Importance > 5 {
			t.Importance = 3
		}
		// sources this topic may still claim
		var fresh []int
		target := -1
		for _, i := range t.From {
			if i < 0 || i >= len(cands) {
				continue
			}
			if o, ok := claimed[i]; ok {
				if target < 0 {
					target = o
				}
				continue
			}
			fresh = append(fresh, i)
		}
		if target >= 0 && len(fresh) > 0 {
			target = -1 // shares a source but also brings its own: keep separate
		}
		g := bigrams(t.Title)
		if target < 0 {
			for o := range out {
				if similar(g, grams[o]) {
					target = o
					break
				}
			}
		}
		ids := filterIDs(t.NoteIDs, valid, 5)
		ids = fillFrom(ids, fresh, cands, valid, 5)
		if target >= 0 {
			m := &out[target]
			m.NoteIDs = filterIDs(append(m.NoteIDs, ids...), valid, 5)
			if t.Importance > m.Importance {
				m.Importance = t.Importance
			}
			for _, i := range fresh {
				claimed[i] = target
				m.From = append(m.From, i)
			}
			continue
		}
		if len(ids) == 0 {
			continue
		}
		t.NoteIDs = ids
		t.From = fresh
		for _, i := range fresh {
			claimed[i] = len(out)
		}
		out = append(out, t)
		grams = append(grams, g)
	}
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

// fillFrom tops ids up to max, taking one note from each source candidate in
// turn so that every merged candidate gets a representative.
func fillFrom(ids []string, from []int, cands []mapTopic, valid map[string]bool, max int) []string {
	ids = filterIDs(ids, valid, max)
	for k := 0; len(ids) < max; k++ {
		more := false
		for _, i := range from {
			if k < len(cands[i].NoteIDs) {
				more = true
				ids = filterIDs(append(ids, cands[i].NoteIDs[k]), valid, max)
			}
		}
		if !more {
			break
		}
	}
	return ids
}

// genericTitleWords are stripped before comparing titles; they make unrelated
// titles look alike ("〜の話題", "〜関連").
var genericTitleWords = []string{"について", "に関する", "関連", "話題", "議論", "投稿", "の話", "など", "情報"}

func bigrams(title string) map[string]bool {
	t := title
	for _, w := range genericTitleWords {
		t = strings.ReplaceAll(t, w, " ")
	}
	var rs []rune
	for _, r := range strings.ToLower(t) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			rs = append(rs, r)
		} else {
			rs = append(rs, ' ')
		}
	}
	g := map[string]bool{}
	for i := 0; i+1 < len(rs); i++ {
		if rs[i] == ' ' || rs[i+1] == ' ' || rs[i] == 'の' || rs[i+1] == 'の' {
			continue
		}
		g[string(rs[i:i+2])] = true
	}
	return g
}

// similar uses the overlap coefficient |A∩B| / min(|A|,|B|) so that a short
// title contained in a longer one counts as a duplicate.
func similar(a, b map[string]bool) bool {
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	if len(small) < 3 {
		return false
	}
	n := 0
	for k := range small {
		if large[k] {
			n++
		}
	}
	return float64(n)/float64(len(small)) >= 0.6
}
