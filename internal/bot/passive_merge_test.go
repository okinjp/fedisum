package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// mergeFake serves followees whose notes lie at given minutes before now.
// Note ids sort with time (larger = newer), as Misskey's do.
type mergeFake struct {
	mu       sync.Mutex
	now      time.Time
	follows  []string         // users/following order (newest follow first)
	minutes  map[string][]int // per followee, minutes ago, ascending (newest first)
	calls    map[string]int
	mentions []map[string]any
	posts    []map[string]any
	renoteOf map[string]string // followee -> "owner:minutesAgo" of a pure renote at minute 0
	// long: notes are 3000 characters ending in "TAIL", and every
	// even-minute note has a CW (its body starts with "CWBODY")
	long bool

	// what the run had stored when it reached chunking (intermediate data
	// is deleted when the run ends)
	kept    []string          // tl note ids, newest first
	keptRaw map[string]string // note id -> norm_json
	pending int               // followees still pending
}

func noteID(user string, minAgo int) string { return fmt.Sprintf("%s-%06d", user, 999999-minAgo) }

func (f *mergeFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	user := func(id string) map[string]any {
		return map[string]any{"id": id, "username": id, "host": nil, "isBot": false, "description": "hi", "followingCount": len(f.follows)}
	}
	note := func(owner string, m int) map[string]any {
		n := map[string]any{"id": noteID(owner, m), "createdAt": f.now.Add(-time.Duration(m) * time.Minute).Format(time.RFC3339Nano),
			"userId": owner, "user": user(owner), "text": fmt.Sprintf("%s のノート、%d分前の話題について少し長めに書いています", owner, m),
			"visibility": "public", "reactions": map[string]int{}}
		if f.long {
			n["text"] = fmt.Sprintf("%s の長文 %d ", owner, m) + strings.Repeat("長", 2990) + "TAIL"
			if m%2 == 0 {
				n["text"] = "CWBODY " + n["text"].(string)
				n["cw"] = fmt.Sprintf("注意書き%d", m)
			}
		}
		return n
	}
	switch r.URL.Path {
	case "/api/i":
		enc.Encode(map[string]any{"id": "bot", "username": "sum"})
	case "/api/notes/mentions":
		since, _ := body["sinceId"].(string)
		out := []map[string]any{}
		for i := len(f.mentions) - 1; i >= 0; i-- {
			if m := f.mentions[i]; since == "" || m["id"].(string) > since {
				out = append(out, m)
			}
		}
		enc.Encode(out)
	case "/api/notes/create":
		f.posts = append(f.posts, body)
		enc.Encode(map[string]any{"createdNote": map[string]any{"id": fmt.Sprintf("p%d", len(f.posts))}})
	case "/api/users/show":
		var out []map[string]any
		for _, id := range body["userIds"].([]any) {
			out = append(out, user(id.(string)))
		}
		enc.Encode(out)
	case "/api/users/following":
		out := []map[string]any{}
		if body["untilId"] == nil {
			for i, id := range f.follows {
				out = append(out, map[string]any{"id": fmt.Sprintf("fl%03d", 999-i), "followeeId": id, "followee": user(id)})
			}
		}
		enc.Encode(out)
	case "/api/users/notes":
		uid := body["userId"].(string)
		until, _ := body["untilId"].(string)
		sinceMs := int64(body["sinceDate"].(float64))
		limit := int(body["limit"].(float64))
		if limit == 1 {
			enc.Encode([]any{})
			return
		}
		f.calls[uid]++
		var all []map[string]any
		if src, ok := f.renoteOf[uid]; ok { // a pure renote, posted just before the mention (the period is [since, until))
			var owner string
			var m int
			fmt.Sscanf(strings.Replace(src, ":", " ", 1), "%s %d", &owner, &m)
			rn := map[string]any{"id": noteID(uid, 0), "createdAt": f.now.Add(-30 * time.Second).Format(time.RFC3339Nano), "userId": uid, "user": user(uid),
				"visibility": "public", "reactions": map[string]int{}, "renoteId": noteID(owner, m), "renote": note(owner, m)}
			all = append(all, rn)
		}
		for _, m := range f.minutes[uid] {
			all = append(all, note(uid, m))
		}
		out := []map[string]any{}
		for _, n := range all {
			at, _ := time.Parse(time.RFC3339Nano, n["createdAt"].(string))
			if (until != "" && n["id"].(string) >= until) || at.UnixMilli() < sinceMs {
				continue
			}
			out = append(out, n)
			if len(out) == limit {
				break
			}
		}
		enc.Encode(out)
	default:
		w.WriteHeader(404)
	}
}

func span(from, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = from + i
	}
	return out
}

func runMerge(t *testing.T, f *mergeFake, maxNotes int) (*store.Store, *store.Run) {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ls := httptest.NewServer(fakeLLM())
	t.Cleanup(ls.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	newClient := func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c }
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	bc := newClient(host, "bottok")
	b := &Bot{Client: bc, Host: host, Store: st, BaseURL: "https://sum.example", Log: slog.Default(), Passive: true,
		Limits: pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 5}, Now: func() time.Time { return f.now }}
	eng := &pipeline.Engine{Store: st, Box: box, Bot: bc, NewClient: newClient,
		LLM: &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(llm.ProviderConfig{Name: "x", BaseURL: ls.URL, Model: "m", MaxInputTokens: 60000, MaxOutputTokens: 4000}, "")}},
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", MaxFollowing: 100, MaxNotes: maxNotes,
			Policy: norm.Policy{IncludeHome: true}}}
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	f.mentions = append(f.mentions, map[string]any{"id": "m1", "createdAt": f.now.Format(time.RFC3339Nano), "userId": "req",
		"user": map[string]any{"id": "req", "username": "req", "host": nil}, "text": "@sum 24時間 まとめ", "visibility": "public", "reactions": map[string]int{}})
	if _, err := b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		did, err := eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := st.GetRun(ctx, id)
		if r.State == store.StateChunking && f.keptRaw == nil {
			f.kept = storedIDs(t, st, id)
			f.keptRaw = map[string]string{}
			ns, _ := st.Notes(ctx, id, "tl")
			for _, n := range ns {
				f.keptRaw[n.NoteID] = n.NormJSON
			}
			_ = st.DB.QueryRow(`SELECT COUNT(*) FROM run_followees WHERE run_id=? AND state='pending'`, id).Scan(&f.pending)
		}
		if r.State == store.StateDone || r.State == store.StateFailed {
			if n, _ := st.CountNotes(ctx, id, "tl"); n != 0 {
				t.Errorf("finished run kept %d notes", n)
			}
			return st, r
		}
		if !did {
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Fatal("run did not finish")
	return nil, nil
}

// storedIDs returns the run's tl note ids, newest first.
func storedIDs(t *testing.T, st *store.Store, runID string) []string {
	rows, err := st.DB.Query(`SELECT note_id FROM run_notes WHERE run_id=? AND kind='tl' ORDER BY created_ms DESC, note_id DESC`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		out = append(out, id)
	}
	return out
}

// B (followed first) has many old notes, A many new ones. The kept notes are
// the newest MaxNotes across both — not B's notes because B came first — and
// no page beyond the ones that can still matter is read.
func TestPassiveKeepsNewestAcrossFollowees(t *testing.T) {
	f := &mergeFake{now: time.Now().Truncate(time.Minute), calls: map[string]int{},
		follows: []string{"bbb", "aaa", "ccc"},
		minutes: map[string][]int{
			"aaa": span(1, 250),   // 1..250 min ago
			"bbb": span(120, 250), // 120..369 min ago
			"ccc": {30, 150, 500},
		}}
	const max = 150
	_, r := runMerge(t, f, max)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	type tn struct {
		id string
		m  int
	}
	var all []tn
	for u, ms := range f.minutes {
		for _, m := range ms {
			all = append(all, tn{noteID(u, m), m})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].m < all[j].m })
	want := map[string]bool{}
	for _, x := range all[:max] {
		want[x.id] = true
	}
	got := f.kept
	if len(got) != max {
		t.Fatalf("kept %d notes, want %d", len(got), max)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("kept %s, which is not among the newest %d", id, max)
		}
	}
	// A: 2 pages (its 2nd page reaches 200 min, beyond the cut-off);
	// B: only its first page (frontier 219 min, older than the cut-off); C: 1.
	if f.calls["aaa"] != 2 || f.calls["bbb"] != 1 || f.calls["ccc"] != 1 {
		t.Errorf("pages read: %v", f.calls)
	}
	var res pipeline.Result
	_ = json.Unmarshal([]byte(r.ResultJSON.String), &res)
	if res.Stats.Fetched != max || !res.Stats.Truncated || res.Coverage.Fetched != 3 {
		t.Errorf("stats %+v coverage %+v", res.Stats, res.Coverage)
	}
	if f.pending != 0 {
		t.Errorf("%d followees left pending", f.pending)
	}
}

// Below the cap every page of every followee is read.
func TestPassiveReadsAllUnderCap(t *testing.T) {
	f := &mergeFake{now: time.Now().Truncate(time.Minute), calls: map[string]int{},
		follows: []string{"bbb", "aaa"},
		minutes: map[string][]int{"aaa": span(1, 250), "bbb": span(120, 250)}}
	runMerge(t, f, 2000)
	if got := f.kept; len(got) != 500 {
		t.Errorf("stored %d", len(got))
	}
	if f.calls["aaa"] != 3 || f.calls["bbb"] != 3 {
		t.Errorf("pages read: %v", f.calls)
	}
}

// A note renoted just now by another followee ranks by the renote's time
// (it is on the timeline now). When the post itself is read too, the post
// and the renote become one row that is not "renote only"; when paging stops
// before the post, only the renote sighting is kept.
func TestPassiveRenoteTimeAndMerge(t *testing.T) {
	for _, c := range []struct {
		max        int
		onlyRenote bool
	}{{200, false}, {20, true}} {
		f := &mergeFake{now: time.Now().Truncate(time.Minute), calls: map[string]int{},
			follows:  []string{"aaa", "ddd"},
			minutes:  map[string][]int{"aaa": span(1, 150), "ddd": {}},
			renoteOf: map[string]string{"ddd": "aaa:140"}}
		runMerge(t, f, c.max)
		got := f.kept
		want := c.max
		if want > 150 {
			want = 150
		}
		if len(got) != want || got[0] != noteID("aaa", 140) {
			t.Fatalf("max %d: renoted note should rank first among %d: %d %v", c.max, want, len(got), got[:3])
		}
		var nn norm.NormNote
		_ = json.Unmarshal([]byte(f.keptRaw[noteID("aaa", 140)]), &nn)
		if len(nn.RenotedBy) != 1 || nn.OnlyRenote != c.onlyRenote {
			t.Errorf("max %d: merged note renoted_by=%v only_renote=%v", c.max, nn.RenotedBy, nn.OnlyRenote)
		}
	}
}

// Passive results keep only URL + excerpt (or the CW text): no note body,
// no "match" copy for word mutes, nothing long.
func TestPassiveResultKeepsOnlyExcerpts(t *testing.T) {
	f := &mergeFake{now: time.Now().Truncate(time.Minute), calls: map[string]int{}, long: true,
		follows: []string{"aaa"}, minutes: map[string][]int{"aaa": {1, 2}}}
	_, r := runMerge(t, f, 2000)
	if r.State != store.StateDone {
		t.Fatalf("state %s %s", r.State, r.Error.String)
	}
	raw := r.ResultJSON.String
	for _, s := range []string{"TAIL", "CWBODY", `"match"`, `"text"`, strings.Repeat("長", 41)} {
		if strings.Contains(raw, s) {
			t.Errorf("passive result holds %q: %s", s, raw)
		}
	}
	var res pipeline.Result
	_ = json.Unmarshal([]byte(raw), &res)
	seen := 0
	for _, tp := range res.Topics {
		for _, n := range tp.Notes {
			seen++
			switch {
			case strings.HasSuffix(n.URL, noteID("aaa", 2)):
				if !n.CW || n.Excerpt != "注意書き2" {
					t.Errorf("CW note: %+v", n)
				}
			case strings.HasSuffix(n.URL, noteID("aaa", 1)):
				if n.CW || !strings.HasPrefix(n.Excerpt, "aaa の長文 1 長") || utf8.RuneCountInString(n.Excerpt) != 41 {
					t.Errorf("long note: %+v", n)
				}
			}
			if n.Acct == "" {
				t.Errorf("no acct: %+v", n)
			}
		}
	}
	if seen != 2 {
		t.Errorf("notes in topics: %d", seen)
	}
}
