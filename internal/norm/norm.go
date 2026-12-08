// Package norm turns Misskey notes (and Mastodon API statuses) into compact NormNotes and decides which
// of them may be sent to an LLM.
package norm

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

// MaxTextRunes is the per-note text cap sent to the LLM.
const MaxTextRunes = 200

type NormNote struct {
	ID        string `json:"id"`
	CreatedMs int64  `json:"created_ms"`
	AuthorID  string `json:"author_id"`
	Author    string `json:"author"`
	IsBot     bool   `json:"is_bot"`
	Text      string `json:"text"`
	HasCW     bool   `json:"has_cw"`
	CW        string `json:"cw,omitempty"`
	Vis       string `json:"visibility"`
	FilesAlt  string `json:"files_alt,omitempty"`
	Reactions int    `json:"reactions"`
	Renotes   int    `json:"renotes"`
	Replies   int    `json:"replies"`
	// RenotedBy lists who renoted/boosted the note into the timeline.
	RenotedBy []string `json:"renoted_by,omitempty"`
	ReplyID   string   `json:"reply_id,omitempty"`
	URL       string   `json:"url"`
	// URI is the note's canonical ActivityPub URI (Misskey note.uri,
	// Mastodon uri); "" when the server did not give one. It is the
	// identity used to merge the same post seen through several
	// sources (DedupByURI).
	URI string `json:"uri,omitempty"`
	// Sources lists the fetch sources this note was seen through
	// (run_sources.source_key: "htl" / "ltl" / "acc:<account_id>").
	// More than one after DedupByURI merges sightings.
	Sources []string `json:"sources,omitempty"`
	// Key is the note's identity inside a run: source_key + "\x1f" +
	// note_id (see Ref). Note ids alone collide across servers, so
	// every pipeline-internal reference (screening decisions, chunk
	// note_ids, map/reduce citations) uses the pair. It is not
	// stored in norm_json: run_notes.source_key carries the source
	// half, and the loader rebuilds Key from the row.
	Key string `json:"-"`
	// Aliases are the Keys of this post's other sightings, merged
	// away by DedupByURI: a reply fetched through another source
	// names its parent by that source's id, so MergeThreads looks
	// parents up by alias as well. In-memory only, like Key.
	Aliases   []string `json:"-"`
	LowSignal bool     `json:"low_signal"`
	// ThreadText is set on the first note of a self-reply thread (the same
	// author replying to themselves within the run): its text followed by
	// the texts of the replies merged into it (see MergeThreads), at most
	// MaxThreadRunes. The LLM sees it instead of Text. Recomputed from the
	// notes on every screening pass, so re-running screening is harmless.
	ThreadText string `json:"thread_text,omitempty"`
	// ThreadPrivate: a followers-only reply was merged into this note, so
	// the merged text may only go to a local model.
	ThreadPrivate bool `json:"thread_private,omitempty"`
	// ThreadCount: replies merged into this conversation head (0 = none).
	ThreadCount int `json:"thread_count,omitempty"`
	// ThreadLastMs: the latest reply's time in this conversation
	// (the head's own time when there are no replies). Allocation
	// and time-bucket thinning place a conversation by this time,
	// so a still-going conversation is not thinned away as old.
	ThreadLastMs int64 `json:"thread_last_ms,omitempty"`
}

// Ref is the note's run-internal identity: source_key + "\x1f" +
// note_id. Key carries it when the loader set it; otherwise the
// first source (or "" for a note stored before sources were
// recorded) stands in, which is the same pair the row would give.
func (n NormNote) Ref() string {
	if n.Key != "" {
		return n.Key
	}
	src := ""
	if len(n.Sources) > 0 {
		src = n.Sources[0]
	}
	return src + "\x1f" + n.ID
}

// AuthorKey is an author's identity for cross-server matching
// (the group mute union): "user@host", lower-cased. author is an
// acct as one server shows it ("@user" for its own users,
// "@user@host" for remote ones); a missing host is filled with
// sourceHost, the host of the account whose timeline (or mute
// list) the acct came from. "" when author is empty.
func AuthorKey(author, sourceHost string) string {
	a := strings.TrimPrefix(strings.TrimSpace(author), "@")
	if a == "" {
		return ""
	}
	if !strings.Contains(a, "@") {
		if sourceHost == "" {
			return strings.ToLower(a)
		}
		a += "@" + sourceHost
	}
	return strings.ToLower(a)
}

// MaxThreadRunes caps a merged self-reply thread's text (3 notes' worth).
const MaxThreadRunes = 3 * MaxTextRunes

// MaxConvRunes caps a merged conversation with more than one author.
const MaxConvRunes = 6 * MaxTextRunes

// MaxConvReplies: replies kept in a merged text; more keep the first
// convKeepFirst and the latest ones.
const (
	MaxConvReplies = 7
	convKeepFirst  = 3
)

// NeedsLocal reports whether the note's LLM input contains followers-only
// text (the note itself or a merged reply), which only a local model may see.
func (n NormNote) NeedsLocal() bool { return n.Vis == "followers" || n.ThreadPrivate }

// LoginOnly reports a note visible only to the logged-in users of its
// server (kmyblue's "login"). It may be summarized like a home note, but
// the summary page then needs the owner's login.
func (n NormNote) LoginOnly() bool { return n.Vis == "login" }

// Exclusion reasons.
const (
	Included        = ""
	ExcludedPrivate = "private"
	ExcludedBot     = "bot"
	ExcludedNoBot   = "nobot"
	ExcludedLow     = "low_signal"
	// ExcludedMuted: the author (or a renoter) is muted on one of
	// the group's accounts (the mute union; group runs only).
	ExcludedMuted = "muted"
	// ExcludedThread: a reply merged into its conversation's first note.
	ExcludedThread = "thread"
	// ExcludedAllocated: included, but dropped by allocation /
	// time-bucket thinning when the run overflowed its total cap.
	ExcludedAllocated = "allocated_out"
)

// Policy controls which visibilities are summarized.
type Policy struct {
	IncludeHome      bool // Misskey "home" (unlisted-like)
	IncludeFollowers bool // only allowed with local LLM
}

var reNoBot = regexp.MustCompile(`(?i)(^|[\s　])#nobot\b`)

// HasNoBot reports whether a profile description opts out of bots.
func HasNoBot(desc *string) bool { return desc != nil && reNoBot.MatchString(*desc) }

// FromNote normalizes a timeline note. A pure renote is folded into the
// renoted note with RenotedBy set. Returns ok=false for unusable notes.
func FromNote(c *misskey.Client, n misskey.Note) (NormNote, bool) {
	src := n
	var renotedBy []string
	if n.Renote != nil && (n.Text == nil || *n.Text == "") && len(n.Files) == 0 {
		src = *n.Renote
		renotedBy = []string{n.User.Acct()}
	}
	text := ""
	if src.Text != nil {
		text = mfm.Truncate(mfm.Strip(*src.Text), MaxTextRunes)
	}
	var alts []string
	for _, f := range src.Files {
		if f.Comment != nil && *f.Comment != "" {
			if alt := mfm.Truncate(mfm.Strip(*f.Comment), 80); alt != "" {
				alts = append(alts, alt)
			}
		}
	}
	nn := NormNote{
		ID:        src.ID,
		CreatedMs: src.CreatedAt.UnixMilli(),
		AuthorID:  src.UserID,
		Author:    src.User.Acct(),
		IsBot:     src.User.IsBot,
		Text:      text,
		Vis:       src.Visibility,
		FilesAlt:  strings.Join(alts, " / "),
		Reactions: src.ReactionTotal(),
		Renotes:   src.RenoteCount,
		Replies:   src.RepliesCount,
		RenotedBy: renotedBy,
		URL:       c.NoteURL(src),
	}
	if src.URI != nil {
		nn.URI = *src.URI
	}
	if src.ReplyID != nil {
		nn.ReplyID = *src.ReplyID
	}
	if src.CW != nil {
		nn.HasCW = true
		nn.CW = mfm.Truncate(mfm.Strip(*src.CW), 60)
	}
	if nn.ID == "" {
		return nn, false
	}
	nn.LowSignal = isLowSignal(nn)
	return nn, true
}

// Merge combines two sightings of the same note in one timeline (say, the
// post itself and a renote of it, or two renotes). The newer copy wins for
// counts and text; the renoters are united.
func Merge(old, cur NormNote) NormNote {
	out := cur
	seen := map[string]bool{}
	out.RenotedBy = nil
	for _, a := range append(append([]string{}, old.RenotedBy...), cur.RenotedBy...) {
		if !seen[a] {
			seen[a] = true
			out.RenotedBy = append(out.RenotedBy, a)
		}
	}
	out.Sources = unionStrings(old.Sources, cur.Sources)
	out.Aliases = unionStrings(old.Aliases, cur.Aliases)
	if out.Key == "" {
		out.Key = old.Key
	}
	out.ThreadLastMs = max(old.ThreadLastMs, cur.ThreadLastMs)
	if out.URI == "" {
		out.URI = old.URI
	}
	out.LowSignal = isLowSignal(out)
	return out
}

// unionStrings is a ∪ b, in first-seen order.
func unionStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range append(append([]string{}, a...), b...) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// ExcludedDuplicate: the same post was already kept from another
// sighting (DedupByURI).
const ExcludedDuplicate = "duplicate"

// DedupByURI merges sightings of the same post across sources: notes
// with the same canonical URI become one, keeping the first sighting's
// text and time and uniting Sources and RenotedBy. A note without a
// URI merges only with the same id from the same source, unless
// sameServer says every source reads the same server (both: one
// account's home and local timelines, where a local post often has
// no URI and the server-local id is the identity).
// It returns the kept notes, their indexes in the input (so the
// caller can mark the merged-away rows), and how many sightings
// were merged away. Input order is kept.
func DedupByURI(notes []NormNote, sameServer bool) (kept []NormNote, keptIdx []int, merged int) {
	return dedupByURI(notes, func(n NormNote) string {
		if sameServer {
			return "\x00id\x00" + n.ID
		}
		return "\x00" + strings.Join(n.Sources, "\x00") + "\x00" + n.ID
	})
}

// DedupByURIHosts is DedupByURI for sources on several servers
// (a group whose members each read home / local / both): a
// URI-less note merges by server-local id within the server its
// source read from (sourceHost: source key -> host), and by
// canonical URI across servers. A source with no known host
// merges only with itself.
func DedupByURIHosts(notes []NormNote, sourceHost map[string]string) (kept []NormNote, keptIdx []int, merged int) {
	return dedupByURI(notes, func(n NormNote) string {
		if len(n.Sources) > 0 {
			if host := sourceHost[n.Sources[0]]; host != "" {
				return "\x00host\x00" + host + "\x00" + n.ID
			}
		}
		return "\x00" + strings.Join(n.Sources, "\x00") + "\x00" + n.ID
	})
}

func dedupByURI(notes []NormNote, localKey func(NormNote) string) (kept []NormNote, keptIdx []int, merged int) {
	seen := map[string]int{} // identity -> index in kept
	for i, n := range notes {
		key := n.URI
		if key == "" {
			key = localKey(n)
		}
		if j, ok := seen[key]; ok {
			// keep the first sighting; take the union of attribution,
			// and remember the merged sighting's Key as an alias so
			// replies naming the parent by that source's id still
			// find it (MergeThreads)
			srcs := unionStrings(kept[j].Sources, n.Sources)
			aliases := unionStrings(kept[j].Aliases, append([]string{n.Ref()}, n.Aliases...))
			kept[j] = Merge(n, kept[j])
			kept[j].Sources = srcs
			kept[j].Aliases = aliases
			merged++
			continue
		}
		seen[key] = len(kept)
		kept = append(kept, n)
		keptIdx = append(keptIdx, i)
	}
	return kept, keptIdx, merged
}

func isLowSignal(n NormNote) bool {
	if n.HasCW || n.FilesAlt != "" {
		return false
	}
	t := strings.TrimSpace(n.Text)
	if utf8.RuneCountInString(t) <= 3 && n.Reactions < 5 {
		return true
	}
	return false
}

// Decide returns the exclusion reason ("" when included). nobot is looked up
// by the caller from the author cache.
func Decide(n NormNote, p Policy, nobot bool) string {
	switch n.Vis {
	case "public":
	case "home", "login":
		if !p.IncludeHome {
			return ExcludedPrivate
		}
	case "followers":
		if !p.IncludeFollowers {
			return ExcludedPrivate
		}
	default:
		return ExcludedPrivate
	}
	if n.IsBot {
		return ExcludedBot
	}
	if nobot {
		return ExcludedNoBot
	}
	if n.LowSignal {
		return ExcludedLow
	}
	return Included
}

// Line renders the one-line LLM input form: "[n:ID] @author R12 RN3 | text".
// CW notes contribute only their CW label, never the hidden body.
func Line(n NormNote) string { return LineRef(n, "n:"+n.ID) }

// LineRef is Line with ref in the brackets instead of "n:ID". The map step
// uses a short per-chunk number ("[12]") so that the model cites notes with
// a few tokens instead of a 16-character ID.
func LineRef(n NormNote, ref string) string {
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(ref)
	b.WriteString("] ")
	b.WriteString(n.Author)
	if n.Reactions > 0 {
		b.WriteString(" R")
		b.WriteString(itoa(n.Reactions))
	}
	if n.Renotes > 0 || len(n.RenotedBy) > 0 {
		b.WriteString(" RN")
		b.WriteString(itoa(n.Renotes))
	}
	b.WriteString(" | ")
	if n.HasCW {
		b.WriteString("[CW: ")
		b.WriteString(n.CW)
		b.WriteString("]")
	} else {
		text := n.Text
		if n.ThreadText != "" {
			text = n.ThreadText
		}
		b.WriteString(strings.ReplaceAll(text, "\n", " "))
		if n.FilesAlt != "" {
			b.WriteString(" [画像: ")
			b.WriteString(n.FilesAlt)
			b.WriteString("]")
		}
	}
	return b.String()
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	p := len(buf)
	for i > 0 {
		p--
		buf[p] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[p:])
}

// EstimateTokens is a conservative token estimate (≈1 token per rune for
// CJK-heavy text, ≈4 chars per token for ASCII).
func EstimateTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	return other + ascii/4 + 1
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// MergeThreads folds reply chains into their first note: a note whose
// ReplyID points (directly or through other such notes) to a note in notes
// is merged into that conversation's first note (its root in this run),
// which then counts as one note. Since 2026-12-05 this covers replies by
// anyone, not only the author's own (a self-reply thread is the special
// case with one author). decisions maps note id to Decide's verdict and is
// updated in place: merged replies become ExcludedThread. It returns the
// notes with ThreadText / ThreadPrivate / ThreadCount set on conversation
// heads (cleared on all others), in the input order.
//
// decisions is keyed by Ref (source_key + note_id), and a reply's
// parent is looked up under every source the reply was seen
// through (its ReplyID is that server's id for the parent), plus
// the aliases DedupByURI recorded: a conversation fetched through
// several accounts still folds into one head.
//
// Rules (privacy first):
//   - only notes that are summarized on their own (Included) or only short
//     (ExcludedLow) take part; a note excluded for any other reason (bot,
//     #nobot, private, CW) breaks the chain there: its replies start their
//     own conversation; a head that is merely short becomes Included when
//     a reply is merged into it;
//   - CW notes take part in neither direction (their body never reaches
//     the LLM, and a merged text would expose it under the head's line);
//   - a followers-only reply marks the head ThreadPrivate, so the merged
//     text goes to a local model only;
//   - replies are appended oldest first, joined by " / "; with more than
//     one author each reply is prefixed "@author: " (and "@author→@parent: "
//     when it answers an earlier reply than the one before it); more than
//     MaxConvReplies replies keep the first and the latest ones around a
//     "(N件省略)" marker; the text is capped at MaxThreadRunes (one author)
//     or MaxConvRunes; counts (reactions, renotes) stay the head's own.
func MergeThreads(notes []NormNote, decisions map[string]string) []NormNote {
	byRef := map[string]int{}
	byID := map[string]int{} // bare id, only while it is unique
	for i := range notes {
		notes[i].ThreadText, notes[i].ThreadPrivate, notes[i].ThreadCount = "", false, 0
		notes[i].ThreadLastMs = notes[i].CreatedMs
		byRef[notes[i].Ref()] = i
		for _, a := range notes[i].Aliases {
			byRef[a] = i
		}
		if _, dup := byID[notes[i].ID]; dup {
			byID[notes[i].ID] = -1
		} else {
			byID[notes[i].ID] = i
		}
	}
	// parent finds the note a reply answers: the ReplyID under
	// each of the reply's sources first, then the bare id when it
	// is unique in the run (notes stored before sources).
	parent := func(n NormNote) (int, bool) {
		if n.ReplyID == "" {
			return 0, false
		}
		for _, src := range n.Sources {
			if p, ok := byRef[src+"\x1f"+n.ReplyID]; ok {
				return p, true
			}
		}
		if p, ok := byRef["\x1f"+n.ReplyID]; ok {
			return p, true
		}
		if p, ok := byID[n.ReplyID]; ok && p >= 0 {
			return p, true
		}
		return 0, false
	}
	// decisionOf reads a note's verdict by Ref, falling back to
	// the bare id for callers that keyed the map that way (only
	// unambiguous when the caller did; the pipeline keys by Ref).
	decisionOf := func(n NormNote) string {
		if d, ok := decisions[n.Ref()]; ok {
			return d
		}
		return decisions[n.ID]
	}
	setDecision := func(n NormNote, d string) {
		decisions[n.Ref()] = d
		if _, ok := decisions[n.ID]; ok {
			decisions[n.ID] = d
		}
	}
	usable := func(n NormNote) bool {
		d := decisionOf(n)
		return !n.HasCW && (d == Included || d == ExcludedLow)
	}
	head := func(i int) int {
		cur := i
		for steps := 0; steps < 1000; steps++ {
			p, ok := parent(notes[cur])
			if !ok || p == cur || !usable(notes[p]) {
				return cur
			}
			cur = p
		}
		return cur
	}
	children := map[int][]int{}
	for i, n := range notes {
		if n.ReplyID == "" || !usable(n) {
			continue
		}
		if h := head(i); h != i {
			children[h] = append(children[h], i)
		}
	}
	heads := make([]int, 0, len(children))
	for h := range children {
		heads = append(heads, h)
	}
	sort.Ints(heads)
	for _, h := range heads {
		cs := children[h]
		sort.Slice(cs, func(a, b int) bool {
			x, y := notes[cs[a]], notes[cs[b]]
			if x.CreatedMs != y.CreatedMs {
				return x.CreatedMs < y.CreatedMs
			}
			return x.ID < y.ID
		})
		multi := false
		for _, c := range cs {
			if notes[c].CreatedMs > notes[h].ThreadLastMs {
				notes[h].ThreadLastMs = notes[c].CreatedMs
			}
			if notes[c].AuthorID != notes[h].AuthorID {
				multi = true
			}
			if notes[c].Vis == "followers" {
				notes[h].ThreadPrivate = true
			}
			setDecision(notes[c], ExcludedThread)
		}
		parts := []string{notes[h].Text}
		prev := notes[h].ID
		for k, c := range cs {
			if len(cs) > MaxConvReplies && k == convKeepFirst {
				parts = append(parts, "("+itoa(len(cs)-MaxConvReplies)+"件省略)")
			}
			if len(cs) > MaxConvReplies && k >= convKeepFirst && k < len(cs)-(MaxConvReplies-convKeepFirst) {
				prev = notes[c].ID
				continue
			}
			t := strings.TrimSpace(notes[c].Text)
			if multi {
				who := notes[c].Author
				if notes[c].ReplyID != prev {
					if p, ok := parent(notes[c]); ok {
						who += "→" + notes[p].Author
					}
				}
				t = who + ": " + t
			}
			prev = notes[c].ID
			if strings.TrimSpace(notes[c].Text) != "" {
				parts = append(parts, t)
			}
		}
		limit := MaxThreadRunes
		if multi {
			limit = MaxConvRunes
		}
		notes[h].ThreadText = truncRunes(strings.Join(parts, " / "), limit)
		notes[h].ThreadCount = len(cs)
		if decisionOf(notes[h]) == ExcludedLow {
			setDecision(notes[h], Included)
		}
	}
	return notes
}
