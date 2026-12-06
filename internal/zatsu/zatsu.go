// Package zatsu builds the 「雑まとめ」: a deliberately nonsensical text
// made by cutting the summary's source notes into fragments and stitching
// them back together at random (the fastnews joke, done mechanically —
// no LLM, no extra cost). It is an opt-in joke shown in the side column
// of a summary page (only when the owner turned it on), in two shapes the
// reader can switch between: one ~100-rune blob (大盛り一杯) or three
// ~60-rune ones (小鉢三つ). It never goes into the bot DM or the daily
// summary text.
//
// Safety rules (see DESIGN_NOTES.md):
//   - the material is the same set of notes the real summary used
//     (screening already dropped private notes, bots and #nobot
//     authors), restricted further to public / home notes;
//   - a CW note contributes nothing at all (even its label can leak the
//     topic the author chose to hide, and the text is shareable);
//   - no fragment may contain an author name, a mention (@…) or a URL,
//     so the stitched text can never put words in a real person's mouth
//     or attribute them to anyone;
//   - the output is a pure function of the run ID (the seed), so the
//     same run always shows the same 雑まとめ.
package zatsu

import (
	"hash/fnv"
	"math/rand"
	"strings"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// Bounds of the generated text. Lengths follow the fastnews original
// (median ~100 runes): one long blob and three short ones, stitched from
// disjoint fragments of the same shuffled pool.
const (
	minPool      = 6   // below this many fragments the joke is not worth showing
	targetLong   = 100 // 大盛り一杯
	targetShort  = 60  // 小鉢三つ, each
	shortCount   = 3
	minFragRunes = 2
	maxFragRunes = 24
)

// FromNotes builds the 雑まとめ set from the notes a run summarized (the
// included set, in any order) and the run's seed (its ID): one long text
// and up to three short ones, from disjoint fragments. It returns empty
// values when there is not enough safe material.
func FromNotes(notes []norm.NormNote, seed string) (long string, shorts []string) {
	var authors []string
	for _, n := range notes {
		if n.Author != "" {
			authors = append(authors, n.Author)
		}
	}
	var frags []string
	seen := map[string]bool{}
	for _, n := range notes {
		// 公開・ホームのみ (followers-only notes never become joke fodder;
		// home notes are profile-visible, and the card says they may be
		// mixed in, so sharing stays the owner's call). CW notes are out
		// entirely.
		if n.Vis != "public" && n.Vis != "home" {
			continue
		}
		if n.HasCW {
			continue
		}
		for _, f := range split(n.Text) {
			if !safe(f, authors) || seen[f] {
				continue
			}
			seen[f] = true
			frags = append(frags, f)
		}
	}
	if len(frags) < minPool {
		return "", nil
	}
	r := rand.New(rand.NewSource(int64(seedHash(seed))))
	r.Shuffle(len(frags), func(i, j int) { frags[i], frags[j] = frags[j], frags[i] })
	pool := frags
	long, pool = stitch(r, pool, targetLong)
	for i := 0; i < shortCount; i++ {
		var s string
		s, pool = stitch(r, pool, targetShort)
		if s == "" {
			break
		}
		shorts = append(shorts, s)
	}
	return long, shorts
}

// stitch takes fragments from the front of pool (skipping ones that would
// overshoot the target by much, leaving them for later texts) until the
// text reaches about target runes, and returns it with the remaining
// pool. It returns "" when fewer than three fragments remain.
func stitch(r *rand.Rand, pool []string, target int) (string, []string) {
	var picked, rest []string
	total := 0
	for _, f := range pool {
		n := utf8.RuneCountInString(f)
		if total < target && (total+n <= target+8 || total < target-24) {
			picked = append(picked, f)
			total += n
		} else {
			rest = append(rest, f)
		}
	}
	if len(picked) < 3 {
		return "", pool
	}
	var b strings.Builder
	for i, f := range picked {
		if i > 0 && r.Intn(3) == 0 {
			b.WriteString("、") // mostly run-on like the original
		}
		b.WriteString(f)
	}
	b.WriteString("。")
	return b.String(), rest
}

func seedHash(seed string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("zatsu:" + seed))
	return h.Sum64()
}

// safe reports whether a fragment may appear in the output: no mention,
// no URL placeholder, no author acct or bare username, no link-ish text.
func safe(f string, authors []string) bool {
	if strings.ContainsAny(f, "@＠") {
		return false
	}
	low := strings.ToLower(f)
	if strings.Contains(low, "http") || strings.Contains(low, "www.") || strings.Contains(f, "<url>") {
		return false
	}
	for _, a := range authors {
		name := strings.TrimPrefix(a, "@")
		if name == "" {
			continue
		}
		if strings.Contains(f, name) {
			return false
		}
		if user, _, ok := strings.Cut(name, "@"); ok && user != "" && strings.Contains(f, user) {
			return false
		}
	}
	return true
}

// split cuts text into fragments: sentences at 。！？!?…, then each
// sentence at 、・ and at a few calm particle / verb-ending boundaries.
// Fragments are kept between minFragRunes and maxFragRunes runes; a longer
// piece is cut at its middle boundary when it has one, else dropped from
// the front in maxFragRunes-sized pieces. This is deliberately crude —
// the crudeness is the joke.
func split(text string) []string {
	var out []string
	for _, s := range strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case '。', '！', '？', '!', '?', '…', '\n':
			return true
		}
		return false
	}) {
		out = append(out, splitSentence(s)...)
	}
	return out
}

var fragDelims = []rune{'、', '・'}

// verbEnds are calm boundaries used to cut a long fragment further.
var verbEnds = []string{"です", "ます", "した", "して", "する", "ない", "ある", "いる", "なる", "たい", "れた", "せる"}

func splitSentence(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		for _, d := range fragDelims {
			if r == d {
				return true
			}
		}
		return false
	})
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		for p != "" {
			if utf8.RuneCountInString(p) <= maxFragRunes {
				if utf8.RuneCountInString(p) >= minFragRunes {
					out = append(out, p)
				}
				break
			}
			cut := cutPoint(p)
			if cut < minFragRunes {
				// no usable boundary: take a maxFragRunes head piece
				rs := []rune(p)
				out = append(out, string(rs[:maxFragRunes]))
				p = string(rs[maxFragRunes:])
				continue
			}
			out = append(out, string([]rune(p)[:cut]))
			p = string([]rune(p)[cut:])
		}
	}
	return out
}

// cutPoint returns the rune index just past the last verb-ending boundary
// in the first maxFragRunes runes of p, or -1 when there is none.
func cutPoint(p string) int {
	rs := []rune(p)
	if len(rs) > maxFragRunes {
		rs = rs[:maxFragRunes]
	}
	best := -1
	for _, e := range verbEnds {
		er := []rune(e)
		for i := 0; i+len(er) <= len(rs); i++ {
			if string(rs[i:i+len(er)]) == e && i+len(er) > best {
				best = i + len(er)
			}
		}
	}
	return best
}
