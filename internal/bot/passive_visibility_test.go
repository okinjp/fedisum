package bot

import (
	"context"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// followingVisibility is honored even when the server would return the
// follow list anyway: a non-public requester is refused at mention time,
// with no run created and users/following never called.
func TestPassiveFollowingVisibilityRefusedAtStart(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.vis = map[string]string{"priv": "private", "fol": "followers"}
	p.f.mention("m600", "priv", "priv", "@sum まとめ")
	p.f.mention("m601", "fol", "fol", "@sum まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	reg := pipeline.RegisterURL("https://sum.example", p.b.Host, "")
	if len(p.f.posts) != 2 {
		t.Fatalf("posts: %d", len(p.f.posts))
	}
	for _, post := range p.f.posts {
		text := post["text"].(string)
		if !strings.Contains(text, "フォロー一覧が公開されていないため、登録なしの簡易モードではまとめを作れません") || !strings.Contains(text, reg) {
			t.Errorf("refusal: %q", text)
		}
		if strings.Contains(text, "private") || strings.Contains(text, "followers") {
			t.Errorf("refusal names the setting value: %q", text)
		}
	}
	var runs, users int
	_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&runs)
	_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM passive_users`).Scan(&users)
	if runs != 0 || users != 0 {
		t.Errorf("runs=%d passive_users=%d, want none", runs, users)
	}
	if p.f.followingCall != 0 {
		t.Errorf("users/following called %d times", p.f.followingCall)
	}
}

// A public setting proceeds as before. (The missing-field case is the
// existing end-to-end test: the fake omits followingVisibility there.)
func TestPassiveFollowingVisibilityPublicProceeds(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.vis = map[string]string{"dave": "public"}
	p.f.mention("m610", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	p.drain(t)
	var id string
	_ = p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id)
	run, _ := p.st.GetRun(ctx, id)
	if run.State != store.StateDone {
		t.Fatalf("state=%s err=%s", run.State, run.Error.String)
	}
	if p.f.followingCall == 0 {
		t.Error("users/following never called for a public requester")
	}
}

// The stepFollowing re-check catches a setting that turned non-public
// after the mention (or was not judged at start): the run is refused
// with the existing message, exactly one DM, no list read, and the
// refused run does not count toward the daily cap.
func TestPassiveFollowingVisibilityRecheckRefuses(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.vis = map[string]string{"dave": "public"}
	p.f.mention("m620", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	p.f.vis["dave"] = "private" // changed after the mention
	p.drain(t)
	var id string
	_ = p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id)
	run, _ := p.st.GetRun(ctx, id)
	if run.State != store.StateFailed || run.Error.String != "following hidden" {
		t.Fatalf("state=%s err=%q", run.State, run.Error.String)
	}
	if p.f.followingCall != 0 {
		t.Errorf("users/following called %d times", p.f.followingCall)
	}
	reg := pipeline.RegisterURL("https://sum.example", p.b.Host, "")
	refusals := 0
	for _, post := range p.f.posts {
		if strings.Contains(post["text"].(string), "フォロー一覧が公開されていない") {
			refusals++
			if !strings.Contains(post["text"].(string), reg) {
				t.Errorf("refusal lacks registration link: %q", post["text"])
			}
		}
	}
	if refusals != 1 {
		t.Errorf("refusal DMs: %d (posts %d)", refusals, len(p.f.posts))
	}
	var counted int
	_ = p.st.DB.QueryRow(`SELECT counted FROM run_quota WHERE run_id=?`, id).Scan(&counted)
	if counted != 0 {
		t.Errorf("refused run counts toward the daily cap")
	}
}

// A failed lookup at mention time does not drop the mention: the run is
// queued, and the stepFollowing re-check judges the setting instead.
func TestPassiveFollowingVisibilityLookupErrorAtStart(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.vis = map[string]string{"dave": "private"}
	p.f.showErr = map[string]int{"dave": 1} // startPassive lookup fails
	p.f.mention("m630", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id); err != nil {
		t.Fatalf("no run queued after a failed lookup: %v", err)
	}
	p.drain(t)
	run, _ := p.st.GetRun(ctx, id)
	if run.State != store.StateFailed || run.Error.String != "following hidden" {
		t.Fatalf("state=%s err=%q", run.State, run.Error.String)
	}
	if p.f.followingCall != 0 {
		t.Errorf("users/following called %d times", p.f.followingCall)
	}
}

// A failed re-check in stepFollowing fails closed: the list is not read
// unjudged, the step is retried, and once the lookup works the run
// proceeds.
func TestPassiveFollowingVisibilityRecheckErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.vis = map[string]string{"dave": "public"}
	p.f.mention("m640", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	p.f.showErr = map[string]int{"dave": 1} // the re-check fails once
	for i := 0; i < 10 && p.f.followingCall == 0; i++ {
		did, err := p.eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
		var state string
		var attempts int
		_ = p.st.DB.QueryRow(`SELECT state, attempts FROM runs`).Scan(&state, &attempts)
		if attempts > 0 {
			if state != store.StateFollowing {
				t.Fatalf("state=%s after failed re-check", state)
			}
			break
		}
	}
	if p.f.followingCall != 0 {
		t.Fatalf("users/following called %d times despite the failed re-check", p.f.followingCall)
	}
	// retry time is in the future (backoff); make the run due and finish
	if _, err := p.st.DB.Exec(`UPDATE runs SET next_ms=0`); err != nil {
		t.Fatal(err)
	}
	p.drain(t)
	var id string
	_ = p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id)
	run, _ := p.st.GetRun(ctx, id)
	if run.State != store.StateDone {
		t.Fatalf("state=%s err=%s", run.State, run.Error.String)
	}
}
