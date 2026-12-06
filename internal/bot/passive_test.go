package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// passiveFake is the bot's own server. Requesters have no token here; every
// call must carry the bot token. Followees:
//
//	f000..f129  130 followees (the list is paged 100 + 30, cap 120 in the test)
//	f000        isBot          → never read
//	f001        #nobot profile → never read
//	f002        users/notes 400 NO_SUCH_USER → counted as error
//	f003        first users/notes call answers 429 → run is deferred, then resumes
//	f004        120 notes in the period → paged by untilId
//	every 10th  remote (host remote.example)
//	others      2 notes in the period (one public, one home), 1 followers-only,
//	            1 older than the period
type passiveFake struct {
	mu        sync.Mutex
	now       time.Time
	mentions  []map[string]any
	posts     []map[string]any
	notesCall map[string]int // users/notes calls per userId
	pages     map[string][]map[string]any
	limited   bool
	otherTok  int
	fail5xx   map[string]int // users/notes: remaining 503 answers per userId
	// followingVisibility per userId for users/show (absent = field omitted)
	vis map[string]string
	// showErr: remaining 503 answers for users/show per userId
	showErr       map[string]int
	followingCall int // users/following calls
}

func newPassiveFake(now time.Time) *passiveFake {
	return &passiveFake{now: now, notesCall: map[string]int{}, pages: map[string][]map[string]any{}}
}

func (f *passiveFake) mention(id, userID, username string, text string) {
	f.mentionFrom(id, userID, username, nil, text)
}

func (f *passiveFake) mentionFrom(id, userID, username string, host any, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mentions = append(f.mentions, map[string]any{
		"id": id, "createdAt": f.now.Format(time.RFC3339Nano), "userId": userID,
		"user": map[string]any{"id": userID, "username": username, "host": host},
		"text": text, "visibility": "public", "reactions": map[string]int{},
	})
}

func followee(i int) map[string]any {
	u := map[string]any{"id": fmt.Sprintf("f%03d", i), "username": fmt.Sprintf("user%03d", i), "host": nil, "isBot": false, "description": "hi"}
	if i%10 == 9 {
		u["host"] = "remote.example"
	}
	switch i {
	case 0:
		u["isBot"] = true
	case 1:
		u["description"] = "静かに #nobot"
	}
	return u
}

func (f *passiveFake) note(id, userID string, user map[string]any, at time.Time, vis, text string) map[string]any {
	return map[string]any{"id": id, "createdAt": at.Format(time.RFC3339Nano), "userId": userID, "user": user,
		"text": text, "visibility": vis, "reactions": map[string]int{"👍": 2}}
}

func (f *passiveFake) followeeNotes(uid string) []map[string]any {
	var i int
	fmt.Sscanf(uid, "f%03d", &i)
	u := followee(i)
	var out []map[string]any
	if i == 4 {
		for k := 0; k < 120; k++ {
			out = append(out, f.note(fmt.Sprintf("n%03d-%03d", i, 999-k), uid, u, f.now.Add(-time.Duration(k+1)*time.Minute), "public", fmt.Sprintf("長い連投 その%d", k)))
		}
		return out
	}
	out = append(out,
		f.note(fmt.Sprintf("n%03d-4", i), uid, u, f.now.Add(-10*time.Minute), "public", fmt.Sprintf("%s の公開ノート、新しいエディタの話", uid)),
		f.note(fmt.Sprintf("n%03d-3", i), uid, u, f.now.Add(-20*time.Minute), "home", fmt.Sprintf("%s のホームノート、エディタ設定", uid)),
		f.note(fmt.Sprintf("n%03d-2", i), uid, u, f.now.Add(-30*time.Minute), "followers", "secret-followers"),
		f.note(fmt.Sprintf("n%03d-1", i), uid, u, f.now.Add(-10*time.Hour), "public", "期間外の古いノート"),
	)
	return out
}

func (f *passiveFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if r.Header.Get("Authorization") != "Bearer bottok" {
		f.otherTok++
		w.WriteHeader(401)
		return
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
			id := id.(string)
			if f.showErr[id] > 0 {
				f.showErr[id]--
				w.WriteHeader(503)
				return
			}
			u := map[string]any{"id": id, "username": id, "host": nil, "description": "", "followingCount": 140}
			if v, ok := f.vis[id]; ok {
				u["followingVisibility"] = v
			}
			if strings.HasPrefix(id, "x") { // renoted strangers
				u["description"] = "#nobot です"
			}
			out = append(out, u)
		}
		enc.Encode(out)
	case "/api/users/following":
		f.followingCall++
		uid := body["userId"].(string)
		switch uid {
		case "hidden":
			w.WriteHeader(400)
			enc.Encode(map[string]any{"error": map[string]any{"code": "FORBIDDEN", "message": "Forbidden."}})
			return
		case "lonely":
			enc.Encode([]any{})
			return
		}
		until, _ := body["untilId"].(string)
		limit := int(body["limit"].(float64))
		out := []map[string]any{}
		for i := 129; i >= 0; i-- { // follow ids descend: newest follow first
			fid := fmt.Sprintf("fl%03d", i)
			if until != "" && fid >= until {
				continue
			}
			fu := followee(i)
			out = append(out, map[string]any{"id": fid, "followeeId": fu["id"], "followerId": uid, "followee": fu})
			if len(out) == limit {
				break
			}
		}
		enc.Encode(out)
	case "/api/users/notes":
		uid := body["userId"].(string)
		f.notesCall[uid]++
		if body["limit"].(float64) == 1 { // requester's own latest note (period)
			switch uid {
			case "erin":
				enc.Encode([]any{f.note("e1", "erin", map[string]any{"id": "erin", "username": "erin"}, f.now.Add(-5*time.Hour), "public", "寝ます")})
			default:
				enc.Encode([]any{})
			}
			return
		}
		// every users/notes page must carry allowPartial:false: the "short page =
		// last page" rule (pipeline.lastPage) assumes it.
		if body["withReplies"] != false || body["withRenotes"] != true || body["sinceDate"] == nil || body["allowPartial"] != false {
			w.WriteHeader(400)
			return
		}
		if uid == "f002" {
			w.WriteHeader(400)
			enc.Encode(map[string]any{"error": map[string]any{"code": "NO_SUCH_USER"}})
			return
		}
		if f.fail5xx[uid] > 0 {
			f.fail5xx[uid]--
			w.WriteHeader(503)
			return
		}
		if uid == "f003" && !f.limited {
			f.limited = true
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		all := f.followeeNotes(uid)
		if uid == "f005" { // a pure renote of a #nobot stranger: folded into the original, then excluded
			stranger := map[string]any{"id": "x1", "username": "stranger", "host": nil}
			orig := f.note("x1-note", "x1", stranger, f.now.Add(-2*time.Hour), "public", "知らない人の話")
			rn := f.note("n005-rn", "f005", followee(5), f.now.Add(-time.Minute), "public", "")
			delete(rn, "text")
			rn["renote"] = orig
			rn["renoteId"] = "x1-note"
			all = append([]map[string]any{rn}, all...)
		}
		until, _ := body["untilId"].(string)
		var untilMs int64
		if v, ok := body["untilDate"].(float64); ok {
			untilMs = int64(v)
		}
		sinceMs := int64(body["sinceDate"].(float64))
		limit := int(body["limit"].(float64))
		out := []map[string]any{}
		for _, n := range all {
			at, _ := time.Parse(time.RFC3339Nano, n["createdAt"].(string))
			if until != "" && n["id"].(string) >= until {
				continue
			}
			if untilMs != 0 && at.UnixMilli() > untilMs {
				continue
			}
			if at.UnixMilli() < sinceMs {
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

type passiveEnv struct {
	f   *passiveFake
	st  *store.Store
	b   *Bot
	eng *pipeline.Engine
}

func newPassiveEnv(t *testing.T) *passiveEnv {
	t.Helper()
	ctx := context.Background()
	f := newPassiveFake(time.Now())
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ls := httptest.NewServer(fakeLLM())
	t.Cleanup(ls.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	newClient := func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c }
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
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
		LLM: &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(llm.ProviderConfig{Name: "x", BaseURL: ls.URL, Model: "m", MaxInputTokens: 6000, RPM: 10000}, "")}},
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", MaxFollowing: 120,
			Policy: norm.Policy{IncludeHome: true, IncludeFollowers: true}}} // followers must still be dropped in passive mode
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return &passiveEnv{f: f, st: st, b: b, eng: eng}
}

// drain runs worker ticks until no run is left.
func (p *passiveEnv) drain(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 2000; i++ {
		did, err := p.eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			var n int
			_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE state NOT IN ('done','failed')`).Scan(&n)
			if n == 0 {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Fatal("runs did not finish")
}

func (p *passiveEnv) lastPost() map[string]any {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.f.posts[len(p.f.posts)-1]
}

func TestPassiveEndToEnd(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.mention("m100", "dave", "dave", "@sum 3時間分まとめて")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	ack := p.lastPost()
	if ack["replyId"] != "m100" || !strings.Contains(ack["text"].(string), "簡易モード") || !strings.Contains(ack["text"].(string), "直近3時間(指定)") {
		t.Fatalf("ack: %v", ack)
	}
	var run *store.Run
	{
		var id string
		if err := p.st.DB.QueryRow(`SELECT id FROM runs`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		run, _ = p.st.GetRun(ctx, id)
	}
	if run.Mode != store.ModePassive || run.UntilMs-run.SinceMs != (3*time.Hour).Milliseconds() {
		t.Fatalf("run: mode=%s period=%d", run.Mode, run.UntilMs-run.SinceMs)
	}
	p.drain(t)
	run, _ = p.st.GetRun(ctx, run.ID)
	if run.State != store.StateDone {
		t.Fatalf("state=%s err=%s", run.State, run.Error.String)
	}

	// delivery: a specified reply to the mention, with coverage and the registration line
	d := p.lastPost()
	text := d["text"].(string)
	ids, _ := d["visibleUserIds"].([]any)
	if d["visibility"] != "specified" || d["replyId"] != "m100" || len(ids) != 1 || ids[0] != "dave" {
		t.Errorf("delivery shape: %v", d)
	}
	reg := pipeline.RegisterURL("https://sum.example", p.b.Host, "/s/"+run.PublicID.String)
	for _, want := range []string{"エディタの話題", "簡易モード", "投稿リストの閲覧には登録が必要です", reg, "他サーバー", "このサーバーに届いたものだけ"} {
		if !strings.Contains(text, want) {
			t.Errorf("delivery text lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(reg, "next="+url.QueryEscape("/s/"+run.PublicID.String)) {
		t.Errorf("register url: %s", reg)
	}

	var res pipeline.Result
	if err := json.Unmarshal([]byte(run.ResultJSON.String), &res); err != nil {
		t.Fatal(err)
	}
	c := res.Coverage
	t.Logf("coverage=%+v stats=%+v", c, res.Stats)
	if res.Mode != "passive" || c == nil {
		t.Fatalf("result: %+v", res)
	}
	// 120 of 130 (cap), newest follows first: f129..f010. Remote = every 10th (f019, f029 ... f129) = 12.
	if c.Followees != 120 || !c.Truncated || c.Remote != 12 || c.Local != 108 || c.FollowingCount != 140 {
		t.Errorf("coverage counts: %+v", c)
	}
	// f000/f001/f002/f003/f004 fall outside the cap (newest 120 are f010..f129)
	if c.Skipped != 0 || c.Errors != 0 || c.Fetched != 120 {
		t.Errorf("coverage fetched: %+v", c)
	}
	// 2 visible + 1 followers-only per followee, older note never stored
	if res.Stats.Fetched != 360 || res.Stats.ExcludedPrivate != 120 || res.Stats.Summarized != 240 {
		t.Errorf("stats: %+v", res.Stats)
	}
	for _, tp := range res.Topics {
		for _, n := range tp.Notes {
			if n.Acct == "" || n.Excerpt == "" || !strings.Contains(n.Acct, "@") {
				t.Errorf("passive note ref lacks acct/excerpt: %+v", n)
			}
		}
	}
	if p.f.otherTok != 0 {
		t.Errorf("%d calls without the bot token", p.f.otherTok)
	}
}

// Without the cap every special followee is reached.
func TestPassiveSkipsErrorsAndPaging(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.eng.Opt.MaxFollowing = 1000
	p.f.mention("m200", "dave", "dave", "@sum 3時間 まとめ")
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
	var res pipeline.Result
	_ = json.Unmarshal([]byte(run.ResultJSON.String), &res)
	c := res.Coverage
	t.Logf("coverage=%+v stats=%+v", c, res.Stats)
	if c.Followees != 130 || c.Truncated || c.Skipped != 2 || c.Errors != 1 || c.Fetched != 127 {
		t.Errorf("coverage: %+v", c)
	}
	if p.f.notesCall["f000"] != 0 || p.f.notesCall["f001"] != 0 {
		t.Errorf("bot / #nobot followees were read: %v %v", p.f.notesCall["f000"], p.f.notesCall["f001"])
	}
	if p.f.notesCall["f003"] != 2 {
		t.Errorf("429 followee should be retried once: %d calls", p.f.notesCall["f003"])
	}
	if p.f.notesCall["f004"] != 2 {
		t.Errorf("f004 (120 notes) should take 2 pages: %d", p.f.notesCall["f004"])
	}
	// 126 ordinary followees × 3 stored + f004's 120 + the folded renote of a #nobot stranger
	want := 126*3 + 120 + 1
	if res.Stats.Fetched != want || res.Stats.Summarized != 126*2+120 || res.Stats.ExcludedPrivate != 126 {
		t.Errorf("fetched=%d want %d: %+v", res.Stats.Fetched, want, res.Stats)
	}
	if res.Stats.ExcludedBot != 1 { // the renoted #nobot stranger
		t.Errorf("excluded bot/#nobot = %d", res.Stats.ExcludedBot)
	}
}

func TestPassiveHiddenFollowing(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.mention("m300", "hidden", "hidden", "@sum まとめ")
	p.f.mention("m301", "lonely", "lonely", "@sum まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	p.drain(t)
	var hiddenMsg, lonelyMsg string
	for _, post := range p.f.posts {
		switch post["replyId"] {
		case "m300":
			hiddenMsg = post["text"].(string)
		case "m301":
			lonelyMsg = post["text"].(string)
		}
	}
	reg := pipeline.RegisterURL("https://sum.example", p.b.Host, "")
	if !strings.Contains(hiddenMsg, "フォロー一覧が公開されていない") || !strings.Contains(hiddenMsg, reg) {
		t.Errorf("hidden reply: %q", hiddenMsg)
	}
	if !strings.Contains(lonelyMsg, "見えるあなたのフォローがない") || !strings.Contains(lonelyMsg, reg) {
		t.Errorf("lonely reply: %q", lonelyMsg)
	}
	rows, _ := p.st.DB.Query(`SELECT state, error FROM runs`)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var state, msg string
		_ = rows.Scan(&state, &msg)
		if state != store.StateFailed || (msg != "following hidden" && msg != "no visible followees") {
			t.Errorf("run %s %q", state, msg)
		}
		n++
	}
	if n != 2 {
		t.Errorf("runs: %d", n)
	}
	// each requester got the ack plus exactly one explanation (no generic failure DM)
	if len(p.f.posts) != 4 {
		t.Errorf("posts: %d", len(p.f.posts))
	}
}

func TestPassivePeriodDefaults(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.mention("m400", "erin", "erin", "@sum まとめ")    // last note 5h ago
	p.f.mention("m401", "frank", "frank", "@sum まとめ")  // no earlier note → 24h
	p.f.mention("m402", "gina", "gina", "@sum 30日まとめ") // capped at max_period_days
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		d   time.Duration
		how string
	}{
		"m400": {5 * time.Hour, "直近5時間(前回の投稿以降)"},
		"m401": {24 * time.Hour, "直近1日(既定)"},
		"m402": {7 * 24 * time.Hour, "直近7日(上限)"},
	}
	for _, post := range p.f.posts {
		w := want[post["replyId"].(string)]
		if !strings.Contains(post["text"].(string), w.how) {
			t.Errorf("%s ack: %q", post["replyId"], post["text"])
		}
	}
	rows, _ := p.st.DB.Query(`SELECT reply_note_id, since_ms, until_ms FROM runs`)
	defer rows.Close()
	for rows.Next() {
		var id string
		var s, u int64
		_ = rows.Scan(&id, &s, &u)
		if got := time.Duration(u-s) * time.Millisecond; got != want[id].d {
			t.Errorf("%s period %v want %v", id, got, want[id].d)
		}
	}
	// unregistering as a passive user removes their runs
	p.f.mention("m403", "erin", "erin", "@sum 登録解除")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.lastPost()["text"].(string), "まとめ(実行中のものを含む)を削除") {
		t.Errorf("forget reply: %v", p.lastPost()["text"])
	}
	var n int
	_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE reply_note_id='m400'`).Scan(&n)
	if n != 0 {
		t.Errorf("passive runs not deleted")
	}
}

// A registered requester keeps the active (HTL) flow even with passive on.
func TestPassiveRegisteredStaysActive(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	enc, _ := box.Seal("tok")
	if _, err := p.st.UpsertAccount(ctx, store.Account{ID: "acc-dave", Host: p.b.Host, RemoteUserID: "dave", Username: "dave", TokenEnc: enc}); err != nil {
		t.Fatal(err)
	}
	p.f.mention("m500", "dave", "dave", "@sum まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := p.st.ActiveRun(ctx, "acc-dave")
	if err != nil || run.Mode != store.ModeActive {
		t.Fatalf("want an active run: %v %+v", err, run)
	}
	if strings.Contains(p.lastPost()["text"].(string), "簡易モード") {
		t.Errorf("registered user got the passive ack: %v", p.lastPost()["text"])
	}
}

func TestPassiveRemoteSenderGetsRegistrationLink(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	p.f.mentionFrom("m400", "rem1", "carol", "other.example", "@sum まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	p.drain(t)
	var n int
	_ = p.st.DB.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n)
	if n != 0 {
		t.Errorf("runs started for remote sender: %d", n)
	}
	if len(p.f.posts) != 1 {
		t.Fatalf("posts: %d", len(p.f.posts))
	}
	msg := p.lastPost()["text"].(string)
	reg := pipeline.RegisterURL("https://sum.example", "other.example", "")
	if !strings.Contains(msg, "登録が必要") || !strings.Contains(msg, reg) {
		t.Errorf("reply: %q", msg)
	}
}
