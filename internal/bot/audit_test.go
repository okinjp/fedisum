package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

type botEnv struct {
	f    *fake
	st   *store.Store
	b    *Bot
	host string
	path string
	box  *secret.Box
}

func newBotEnv(t *testing.T) *botEnv {
	t.Helper()
	ctx := context.Background()
	f := &fake{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	path := filepath.Join(t.TempDir(), "b.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	b := newBot(host, st)
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return &botEnv{f: f, st: st, b: b, host: host, path: path, box: box}
}

func newBot(host string, st *store.Store) *Bot {
	c := misskey.New(host, "bottok")
	c.Scheme = "http"
	return &Bot{Client: c, Host: host, Store: st, BaseURL: "https://sum.example", Log: slog.Default(),
		Limits: pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 2}, MaxMentionAge: 24 * time.Hour}
}

func (e *botEnv) register(t *testing.T, user string) string {
	t.Helper()
	enc, _ := e.box.Seal("tok")
	id, err := e.st.UpsertAccount(context.Background(), store.Account{ID: "acc-" + user, Host: e.host, RemoteUserID: user, Username: user, TokenEnc: enc})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *botEnv) texts() []string {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	var out []string
	for _, p := range e.f.posts {
		out = append(out, p["text"].(string))
	}
	return out
}

func countRuns(t *testing.T, st *store.Store) int {
	var n int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A reply that fails with 5xx or 429 leaves the mention for the next poll
// (the cursor does not move past it); once it succeeds it is answered once,
// and the run it started is not started twice.
func TestPollRetriesFailedReply(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{500, 429} {
		e := newBotEnv(t)
		e.register(t, "alice")
		e.f.createStatus = []int{status}
		e.f.mention("m100", "alice", "alice", nil, "@sum まとめ", false)
		e.f.mention("m101", "bob", "bob", "remote.example", "@sum まとめ", false)
		if _, err := e.b.Poll(ctx); err == nil {
			t.Fatalf("%d: poll should report the failure", status)
		}
		if cur, _ := e.st.GetKV(ctx, cursorKey); cur == "m100" || cur == "m101" {
			t.Fatalf("%d: cursor moved past a failed mention: %s", status, cur)
		}
		if n, err := e.b.Poll(ctx); err != nil || n != 2 {
			t.Fatalf("%d: retry: %d %v", status, n, err)
		}
		if n, _ := e.b.Poll(ctx); n != 0 {
			t.Fatalf("%d: handled again", status)
		}
		got := e.texts()
		if len(got) != 2 || !strings.Contains(got[0], "始めました") || countRuns(t, e.st) != 1 {
			t.Errorf("%d: replies %v runs %d", status, got, countRuns(t, e.st))
		}
	}
}

// A refusal that will not pass (4xx) is logged and the mention given up.
func TestPollGivesUpOn4xx(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	e.f.createStatus = []int{400}
	e.f.mention("m100", "bob", "bob", "remote.example", "@sum まとめ", false)
	if n, err := e.b.Poll(ctx); err != nil || n != 1 {
		t.Fatalf("poll: %d %v", n, err)
	}
	if n, _ := e.b.Poll(ctx); n != 0 || e.f.creates != 1 {
		t.Errorf("given-up mention retried: creates=%d", e.f.creates)
	}
}

// The trigger mention is gone by the time of the reply: sent without replyId.
func TestReplyWithoutGoneTrigger(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	e.f.createStatus = []int{400} // first try (with replyId) refused ...
	e.b.Client.HTTP.Transport = &codeTransport{code: "NO_SUCH_REPLY_TARGET", inner: e.b.Client.HTTP.Transport}
	e.f.mention("m100", "bob", "bob", "remote.example", "@sum まとめ", false)
	if _, err := e.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.f.posts) != 1 || e.f.posts[0]["replyId"] != nil {
		t.Errorf("posts: %v", e.f.posts)
	}
}

// serve and a cron "work" polling at once answer every mention once.
func TestTwoPollers(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	st2, _ := store.Open(e.path)
	defer st2.DB.Close()
	b2 := newBot(e.host, st2)
	if err := b2.Init(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		e.f.mention(fmt.Sprintf("m%03d", 100+i), fmt.Sprintf("u%d", i), fmt.Sprintf("u%d", i), "remote.example", "@sum まとめ", false)
	}
	var wg sync.WaitGroup
	for _, b := range []*Bot{e.b, b2} {
		wg.Add(1)
		go func(b *Bot) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if _, err := b.Poll(ctx); err != nil {
					t.Error(err)
				}
			}
		}(b)
	}
	wg.Wait()
	seen := map[string]int{}
	for _, p := range e.f.posts {
		seen[p["replyId"].(string)]++
	}
	if len(seen) != 10 {
		t.Errorf("answered %d of 10", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s answered %d times", id, n)
		}
	}
}

// Mentions older than max_mention_age are skipped (and not answered).
func TestOldMentionIgnored(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	e.f.mentionAt("m100", "bob", "bob", "remote.example", "@sum まとめ", false, time.Now().Add(-25*time.Hour))
	e.f.mention("m101", "carl", "carl", "remote.example", "@sum まとめ", false)
	if n, err := e.b.Poll(ctx); err != nil || n != 2 {
		t.Fatalf("poll: %d %v", n, err)
	}
	if len(e.f.posts) != 1 || e.f.posts[0]["replyId"] != "m101" {
		t.Errorf("posts: %v", e.f.posts)
	}
}

func TestHelpDisallowedForget(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	e.b.AllowedHosts = []string{strings.ToUpper(e.host)} // compared case-insensitively
	e.f.mention("m100", "alice", "alice", nil, "@sum help", false)
	e.f.mention("m101", "bob", "bob", "Other.Example", "@sum まとめ", false)
	e.f.mention("m102", "alice", "alice", nil, "@sum 登録解除", false)
	e.f.mention("m103", "alice", "alice", nil, "@sum まとめ", false)
	if _, err := e.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	got := e.texts()
	if len(got) != 4 || !strings.Contains(got[0], "「登録解除」") || !strings.Contains(got[1], "other.example のアカウントには対応していません") ||
		got[2] != "@alice@"+strings.ToLower(e.host)+" 登録はありません。" || !strings.Contains(got[3], "まだ登録されていません") {
		t.Errorf("replies: %q", got)
	}
	e.b.Passive = true
	e.f.mention("m104", "alice", "alice", nil, "@sum help", false)
	_, _ = e.b.Poll(ctx)
	if got := e.texts(); !strings.Contains(got[len(got)-1], "簡易モード") || !strings.Contains(got[len(got)-1], "フォロー一覧が公開されている場合") {
		t.Errorf("passive help: %q", got[len(got)-1])
	}
}

// The period of a mention handled late ends at the mention's time; the cap
// shows in the reply; the limit reply says when the next run is possible.
func TestMentionPeriodAndReplies(t *testing.T) {
	ctx := context.Background()
	e := newBotEnv(t)
	acc := e.register(t, "alice")
	_ = e.st.SetLastUntil(ctx, acc, time.Now().Add(-10*24*time.Hour).UnixMilli())
	at := time.Now().Add(-2 * time.Hour).Truncate(time.Millisecond)
	e.f.mentionAt("m100", "alice", "alice", nil, "@sum まとめ", false, at)
	if _, err := e.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := e.st.RunByTrigger(ctx, "m100")
	if err != nil || r.UntilMs != at.UnixMilli() || r.UntilMs-r.SinceMs != (7*24*time.Hour).Milliseconds() {
		t.Fatalf("run %+v %v", r, err)
	}
	if got := e.texts(); !strings.Contains(got[0], "前回以降(上限の7日で切りました)のまとめを始めました") {
		t.Errorf("ack: %q", got[0])
	}
	_ = e.st.Advance(ctx, r.ID, store.StateDone, nil, 0)
	e.f.mention("m101", "alice", "alice", nil, "@sum まとめ", false)
	_, _ = e.b.Poll(ctx)
	r2, _ := e.st.RunByTrigger(ctx, "m101")
	_ = e.st.Advance(ctx, r2.ID, store.StateDone, nil, 0)
	e.f.mention("m102", "alice", "alice", nil, "@sum まとめ", false)
	_, _ = e.b.Poll(ctx)
	got := e.texts()
	if last := got[len(got)-1]; !strings.Contains(last, "24時間に2回") || !strings.Contains(last, "次は") {
		t.Errorf("limit reply: %q", last)
	}
}

// codeTransport rewrites the error code of 400 replies (to simulate a
// specific Misskey error with the generic fake).
type codeTransport struct {
	code  string
	inner http.RoundTripper
}

func (c *codeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	inner := c.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	res, err := inner.RoundTrip(r)
	if err != nil || res.StatusCode != 400 {
		return res, err
	}
	res.Body.Close()
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": c.code}})
	res.Body = io.NopCloser(bytes.NewReader(b))
	return res, nil
}

// Passive: a followee's users/notes answering 5xx is retried, not dropped.
func TestPassiveUsersNotes5xxRetried(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.fail5xx = map[string]int{"f050": 1}
	p.f.mention("m300", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3000; i++ {
		if _, err := p.eng.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		_, _ = p.st.DB.Exec(`UPDATE runs SET next_ms=0 WHERE state NOT IN ('done','failed')`)
		var n int
		_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE state NOT IN ('done','failed')`).Scan(&n)
		if n == 0 {
			break
		}
	}
	var id string
	_ = p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id)
	run, _ := p.st.GetRun(ctx, id)
	var res pipeline.Result
	_ = json.Unmarshal([]byte(run.ResultJSON.String), &res)
	if run.State != store.StateDone || res.Coverage.Errors != 0 || p.f.notesCall["f050"] != 2 {
		t.Errorf("state=%s coverage=%+v calls=%d", run.State, res.Coverage, p.f.notesCall["f050"])
	}
}

// Passive: re-running followee steps from stale snapshots stores no
// duplicates.
func TestPassiveResumeNoDuplicates(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.mention("m400", "dave", "dave", "@sum 3時間 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	var id string
	_ = p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id)
	for i := 0; i < 3000; i++ {
		r, _ := p.st.GetRun(ctx, id)
		if r.State == store.StateDone || r.State == store.StateFailed {
			break
		}
		if r.NextMs > store.Now() {
			_, _ = p.st.DB.Exec(`UPDATE runs SET next_ms=0 WHERE id=?`, id)
			continue
		}
		a, b := *r, *r
		if err := p.eng.Step(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if r.State == store.StateFollowing || r.State == store.StateFolloweeNotes {
			if err := p.eng.Step(ctx, &b); err != nil {
				t.Fatal(err)
			}
		}
	}
	run, _ := p.st.GetRun(ctx, id)
	var res pipeline.Result
	_ = json.Unmarshal([]byte(run.ResultJSON.String), &res)
	if run.State != store.StateDone || res.Stats.Fetched != 360 || res.Coverage.Followees != 120 {
		t.Errorf("state=%s stats=%+v coverage=%+v", run.State, res.Stats, res.Coverage)
	}
}
