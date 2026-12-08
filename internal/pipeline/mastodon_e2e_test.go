package pipeline_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// fakeMastodon serves a home feed of n statuses, 1 minute apart, that ends
// (no rel="next") after the oldest one, like a trimmed Mastodon home feed.
type fakeMastodon struct {
	statuses []map[string]any
	paths    map[string]int
	mu       sync.Mutex
}

func newFakeMastodon(n int, base time.Time) *fakeMastodon {
	f := &fakeMastodon{paths: map[string]int{}}
	for i := 0; i < n; i++ {
		id := strconv.Itoa(100000 - i)
		acct := map[string]any{"id": "a" + strconv.Itoa(i%7), "username": "u" + strconv.Itoa(i%7), "acct": "u" + strconv.Itoa(i%7) + "@remote.example", "bot": false, "note": "<p>hi</p>"}
		s := map[string]any{"id": id, "created_at": base.Add(-time.Duration(i) * time.Minute).UTC().Format(time.RFC3339Nano),
			"visibility": "public", "spoiler_text": "", "content": fmt.Sprintf("<p>Goの話題その%d、ジェネリクスについて</p>", i),
			"uri": "https://remote.example/s/" + id, "url": "https://remote.example/@x/" + id, "account": acct,
			"media_attachments": []any{}, "favourites_count": 1, "reblogs_count": 0, "replies_count": 0}
		switch {
		case i == 3:
			s["visibility"] = "login" // kmyblue: the page then needs the owner's login
		case i == 4:
			s["filtered"] = []any{map[string]any{"filter": map[string]any{"title": "f", "filter_action": "hide"}}}
		case i == 5:
			s["visibility"] = "limited"
		case i == 6:
			inner := map[string]any{}
			for k, v := range s {
				inner[k] = v
			}
			inner["id"] = "99"
			s["reblog"] = inner
			s["account"] = map[string]any{"id": "me", "username": "alice", "acct": "alice"}
		}
		f.statuses = append(f.statuses, s)
	}
	return f
}

func (f *fakeMastodon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths[r.URL.Path]++
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":"The access token is invalid"}`)
		return
	}
	switch r.URL.Path {
	case "/api/v1/accounts/verify_credentials":
		fmt.Fprint(w, `{"id":"me","username":"alice","acct":"alice","source":{"language":"ja"}}`)
	case "/api/v1/timelines/home", "/api/v1/timelines/public":
		if r.URL.Path == "/api/v1/timelines/public" && r.URL.Query().Get("local") != "true" {
			w.WriteHeader(400)
			return
		}
		start := 0
		if m := r.URL.Query().Get("max_id"); m != "" {
			for i, s := range f.statuses {
				if s["id"] == m {
					start = i + 1
				}
			}
		}
		end := min(start+40, len(f.statuses))
		if end < len(f.statuses) {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?max_id=%s>; rel="next"`, r.Host, r.URL.Path, f.statuses[end-1]["id"]))
		}
		json.NewEncoder(w).Encode(f.statuses[start:end])
	case "/api/v1/notifications":
		now := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339Nano)
		mk := func(id, vis string) map[string]any {
			return map[string]any{"id": "n" + id, "type": "mention", "created_at": now, "status": map[string]any{
				"id": "m" + id, "created_at": now, "visibility": vis, "content": "<p>@alice ねえ聞いて、長めの用件</p>",
				"uri": "https://remote.example/s/m" + id, "account": map[string]any{"id": "b", "username": "bob", "acct": "bob@remote.example"}}}
		}
		json.NewEncoder(w).Encode([]any{mk("1", "public"), mk("2", "direct")})
	case "/api/v1/accounts":
		var out []any
		for _, id := range r.URL.Query()["id[]"] {
			out = append(out, map[string]any{"id": id, "username": id, "acct": id, "note": ""})
		}
		json.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":"Record not found"}`)
	}
}

func TestEndToEndMastodon(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	md := newFakeMastodon(120, now.Add(-time.Minute))
	ms := httptest.NewServer(md)
	defer ms.Close()
	var llmCalls int
	var mu sync.Mutex
	var sawFollowers bool
	ls := httptest.NewServer(fakeLLM(t, &llmCalls, &mu, &sawFollowers))
	defer ls.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("k", 32)))
	enc, _ := box.Seal("tok")
	host := strings.TrimPrefix(ms.URL, "http://")
	accID, err := st.UpsertAccount(ctx, store.Account{ID: "acc1", Host: host, RemoteUserID: "me", Username: "alice", TokenEnc: enc, API: store.APIMastodon})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(ctx, accID); a.API != store.APIMastodon {
		t.Fatalf("api=%q", a.API)
	}
	// 300 minutes back, but the feed only holds 120 minutes
	if err := st.CreateRun(ctx, store.Run{ID: "run1", AccountID: accID, SinceMs: now.Add(-300 * time.Minute).UnixMilli(), UntilMs: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	chain := &llm.Chain{Providers: []*llm.Provider{
		llm.NewProvider(llm.ProviderConfig{Name: "tiny", BaseURL: ls.URL, Model: "m", MaxInputTokens: 2500, RPM: 1000}, ""),
	}}
	eng := &pipeline.Engine{Store: st, Box: box, LLM: chain,
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", Policy: norm.Policy{IncludeHome: true}},
		NewClient: func(h, tok string) *misskey.Client {
			t.Error("a Mastodon account must not use the Misskey client")
			return misskey.New(h, tok)
		},
		NewMastodon: func(h, tok string) *mastodon.Client {
			c := mastodon.New(h, tok)
			c.Scheme = "http"
			return c
		}}
	for i := 0; i < 200; i++ {
		did, err := eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			r, _ := st.GetRun(ctx, "run1")
			if r.State == store.StateDone || r.State == store.StateFailed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r, _ := st.GetRun(ctx, "run1")
	if r.State != store.StateDone {
		t.Fatalf("state=%s err=%v", r.State, r.Error.String)
	}
	if !r.FeedShort {
		t.Error("feed_short not recorded")
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		t.Fatal(err)
	}
	s := res.Stats
	t.Logf("stats=%+v paths=%v", s, md.paths)
	if s.Fetched != 119 { // 120 minus the status hidden by a filter
		t.Errorf("fetched=%d, want 119", s.Fetched)
	}
	if s.ExcludedPrivate != 1 { // limited
		t.Errorf("excluded_private=%d, want 1", s.ExcludedPrivate)
	}
	oldest, _ := time.Parse(time.RFC3339Nano, md.statuses[119]["created_at"].(string))
	if s.FeedFromMs != oldest.UnixMilli() {
		t.Errorf("feed_from_ms=%d, want %d", s.FeedFromMs, oldest.UnixMilli())
	}
	if res.Private == nil || !*res.Private {
		t.Error("a summarized login-only status must make the page private")
	}
	if res.Lang != "ja" {
		t.Errorf("lang=%q", res.Lang)
	}
	if s.Mentions != 2 || s.MentionsHidden != 1 || len(res.Mentions) != 1 {
		t.Errorf("mentions: %+v %+v", s, res.Mentions)
	}
	if md.paths["/api/v1/timelines/home"] != 3 {
		t.Errorf("home pages=%d, want 3", md.paths["/api/v1/timelines/home"])
	}
	acc, _ := st.GetAccount(ctx, accID)
	if !acc.LastUntilMs.Valid || acc.LastUntilMs.Int64 != r.UntilMs {
		t.Errorf("last_until not advanced")
	}
}

// A local-timeline run on a Mastodon account reads
// timelines/public?local=true and never the home timeline.
func TestLocalTimelineMastodon(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	md := newFakeMastodon(10, now.Add(-time.Minute))
	ms := httptest.NewServer(md)
	defer ms.Close()
	var llmCalls int
	var mu sync.Mutex
	var sawFollowers bool
	ls := httptest.NewServer(fakeLLM(t, &llmCalls, &mu, &sawFollowers))
	defer ls.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("k", 32)))
	enc, _ := box.Seal("tok")
	host := strings.TrimPrefix(ms.URL, "http://")
	accID, err := st.UpsertAccount(ctx, store.Account{ID: "acc1", Host: host, RemoteUserID: "me", Username: "alice", TokenEnc: enc, API: store.APIMastodon})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(ctx, store.Run{ID: "run1", AccountID: accID, Target: store.TargetLTL,
		SinceMs: now.Add(-time.Hour).UnixMilli(), UntilMs: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	chain := &llm.Chain{Providers: []*llm.Provider{
		llm.NewProvider(llm.ProviderConfig{Name: "tiny", BaseURL: ls.URL, Model: "m", MaxInputTokens: 2500, RPM: 1000}, ""),
	}}
	eng := &pipeline.Engine{Store: st, Box: box, LLM: chain,
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", Policy: norm.Policy{IncludeHome: true}},
		NewClient: func(h, tok string) *misskey.Client {
			t.Error("a Mastodon account must not use the Misskey client")
			return misskey.New(h, tok)
		},
		NewMastodon: func(h, tok string) *mastodon.Client {
			c := mastodon.New(h, tok)
			c.Scheme = "http"
			return c
		}}
	for i := 0; i < 200; i++ {
		did, err := eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			r, _ := st.GetRun(ctx, "run1")
			if r.State == store.StateDone || r.State == store.StateFailed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r, _ := st.GetRun(ctx, "run1")
	if r.State != store.StateDone {
		t.Fatalf("state=%s err=%v", r.State, r.Error.String)
	}
	if md.paths["/api/v1/timelines/public"] == 0 || md.paths["/api/v1/timelines/home"] != 0 {
		t.Errorf("paths %v", md.paths)
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		t.Fatal(err)
	}
	if res.Target != store.TargetLTL || len(res.Sources) != 1 || res.Sources[0].Key != "ltl" {
		t.Errorf("target %q sources %+v", res.Target, res.Sources)
	}
	acc, _ := st.GetAccount(ctx, accID)
	if acc.LastUntilMs.Valid {
		t.Error("a local run must not set last_until")
	}
}

// A both run on a Mastodon account reads home and
// timelines/public?local=true; the same statuses through both
// merge by URI into one summary.
func TestBothMastodon(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	md := newFakeMastodon(10, now.Add(-time.Minute))
	ms := httptest.NewServer(md)
	defer ms.Close()
	var llmCalls int
	var mu sync.Mutex
	var sawFollowers bool
	ls := httptest.NewServer(fakeLLM(t, &llmCalls, &mu, &sawFollowers))
	defer ls.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("k", 32)))
	enc, _ := box.Seal("tok")
	host := strings.TrimPrefix(ms.URL, "http://")
	accID, err := st.UpsertAccount(ctx, store.Account{ID: "acc1", Host: host, RemoteUserID: "me", Username: "alice", TokenEnc: enc, API: store.APIMastodon})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(ctx, store.Run{ID: "run1", AccountID: accID, Target: store.TargetBoth,
		SinceMs: now.Add(-time.Hour).UnixMilli(), UntilMs: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	chain := &llm.Chain{Providers: []*llm.Provider{
		llm.NewProvider(llm.ProviderConfig{Name: "tiny", BaseURL: ls.URL, Model: "m", MaxInputTokens: 2500, RPM: 1000}, ""),
	}}
	eng := &pipeline.Engine{Store: st, Box: box, LLM: chain,
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", Policy: norm.Policy{IncludeHome: true}},
		NewClient: func(h, tok string) *misskey.Client {
			t.Error("a Mastodon account must not use the Misskey client")
			return misskey.New(h, tok)
		},
		NewMastodon: func(h, tok string) *mastodon.Client {
			c := mastodon.New(h, tok)
			c.Scheme = "http"
			return c
		}}
	for i := 0; i < 200; i++ {
		did, err := eng.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			r, _ := st.GetRun(ctx, "run1")
			if r.State == store.StateDone || r.State == store.StateFailed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r, _ := st.GetRun(ctx, "run1")
	if r.State != store.StateDone {
		t.Fatalf("state=%s err=%v", r.State, r.Error.String)
	}
	if md.paths["/api/v1/timelines/home"] == 0 || md.paths["/api/v1/timelines/public"] == 0 {
		t.Errorf("paths %v, want both timelines read", md.paths)
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		t.Fatal(err)
	}
	if res.Target != store.TargetBoth || len(res.Sources) != 2 {
		t.Errorf("target %q sources %+v", res.Target, res.Sources)
	}
	if res.Stats.Deduped == 0 {
		t.Errorf("stats %+v, want the overlap deduped by URI", res.Stats)
	}
	acc, _ := st.GetAccount(ctx, accID)
	if acc.LastUntilMs.Valid {
		t.Error("a both run must not set last_until")
	}
}
