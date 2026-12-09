package pipeline_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// recordSleep injects the wait between mute-list pages and records it.
type recordSleep struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *recordSleep) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = append(s.waits, d)
	return nil
}

func (s *recordSleep) n() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waits)
}

func (f *srv) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

// mallorySetup puts a note by mallory on alice's home timeline and
// mallory on bob's mute list (so only the union removes her).
func mallorySetup(e *env, f2 *srv) {
	m := note("x0001", 2*time.Minute, "mallory", "ミュートした人の話題は除かれます", "public")
	m["user"] = map[string]any{"id": "mallory", "username": "mallory", "host": "origin.example"}
	e.f.tl = append(e.f.tl, m, note("a0001", 3*time.Minute, "dave", "アリス側だけの話題です", "public"))
	f2.tl = append(f2.tl, note("b0001", time.Minute, "frank", "ボブ側だけの話題です", "public"))
	f2.mutes = []map[string]any{{"id": "mallory", "username": "mallory", "host": "origin.example"}}
}

// Review M6: the mute lists are fetched once per run, however many
// screening passes the author lookups take, and their pages are paced
// by the injected wait.
func TestGroupMuteListFetchedOncePerRun(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	rs := &recordSleep{}
	e.eng.Opt.MutePacing = fedi.MutePacing{Delay: 7 * time.Millisecond, Sleep: rs.sleep}
	for i := 0; i < 450; i++ {
		e.f.tl = append(e.f.tl, note(fmt.Sprintf("a%04d", 9999-i), time.Duration(i+1)*time.Second, fmt.Sprintf("u%d", i), "それぞれ別の著者による話題の投稿です", "public"))
	}
	f2.tl = append(f2.tl, note("b0001", time.Minute, "z", "ボブ側だけの話題です", "public"))
	// bob's list is three pages (100 a page)
	for i := 0; i < 250; i++ {
		f2.mutes = append(f2.mutes, map[string]any{"id": fmt.Sprintf("m%d", i), "username": fmt.Sprintf("m%d", i), "host": "else.example"})
	}
	run := startGroup(t, e, 0)
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	if n := e.f.count("/api/users/show"); n < 3 {
		t.Fatalf("only %d screening passes with author lookups; the test needs at least 3", n)
	}
	if a, b := e.f.count("/api/mute/list"), f2.count("/api/mute/list"); a != 1 || b != 3 {
		t.Errorf("mute/list calls: alice %d (want 1), bob %d (want 3 pages, once)", a, b)
	}
	if rs.n() != 2 {
		t.Errorf("waits between pages: %v, want 2", rs.waits)
	}
	for _, d := range rs.waits {
		if d != 7*time.Millisecond {
			t.Errorf("wait %v, want the injected 7ms", d)
		}
	}
	if res := result(t, r); len(res.Warnings) != 0 {
		t.Errorf("warnings %v", res.Warnings)
	}
}

// A 429 on a member's mute list with no earlier list at hand: the run
// goes on (it does not wait or retry), mallory is not excluded by
// bob's mutes, and the summary warns that they may not be reflected.
func TestGroupMuteListRateLimitedWarnsAndContinues(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	mallorySetup(e, f2)
	f2.fail("/api/mute/list", 1, 429, "RATE_LIMIT_EXCEEDED")
	run := startGroup(t, e, 0)
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Stats.ExcludedMuted != 0 {
		t.Errorf("muted %d, want 0 (bob's list was not read)", res.Stats.ExcludedMuted)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "@bob@") ||
		!strings.Contains(res.Warnings[0], "ミュートは他のアカウント分に反映されていない可能性があります") {
		t.Errorf("warnings %v", res.Warnings)
	}
	if n := f2.count("/api/mute/list"); n != 1 {
		t.Errorf("bob's mute/list calls %d, want 1 (no retry)", n)
	}
}

// A failing mute list (5xx) with no earlier list: the run still
// finishes, with the same warning instead of failing.
func TestGroupMuteListErrorWarnsAndContinues(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	mallorySetup(e, f2)
	f2.fail("/api/mute/list", -1, 500, "INTERNAL_ERROR")
	run := startGroup(t, e, 0)
	r := e.drive(run.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("state %s err %s, want done with a warning", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Stats.ExcludedMuted != 0 {
		t.Errorf("muted %d, want 0 (bob's list was not read)", res.Stats.ExcludedMuted)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "@bob@") ||
		!strings.Contains(res.Warnings[0], "ミュートは他のアカウント分に反映されていない可能性があります") {
		t.Errorf("warnings %v", res.Warnings)
	}
	if n := f2.count("/api/mute/list"); n != 1 {
		t.Errorf("bob's mute/list calls %d, want 1 (no retry)", n)
	}
}

// With an earlier complete list in memory (a previous run of this
// process), a failed fetch uses it, mallory stays excluded, and the
// summary says the earlier list was used.
func TestGroupMuteListErrorUsesLastList(t *testing.T) {
	e, f2, _ := groupEnv(t, envOpt{})
	mallorySetup(e, f2)
	first := startGroup(t, e, 0)
	if r := e.drive(first.ID, true); r.State != store.StateDone {
		t.Fatalf("first run %s %s", r.State, r.Error.String)
	}
	f2.fail("/api/mute/list", -1, 500, "INTERNAL_ERROR")
	second := startGroup(t, e, 24*time.Hour)
	r := e.drive(second.ID, true)
	if r.State != store.StateDone {
		t.Fatalf("second run %s %s", r.State, r.Error.String)
	}
	res := result(t, r)
	if res.Stats.ExcludedMuted != 1 {
		t.Errorf("mallory not excluded with the earlier list: %+v", res.Stats)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "前回読めた一覧を他のアカウント分に適用しています") {
		t.Errorf("warnings %v", res.Warnings)
	}
}
