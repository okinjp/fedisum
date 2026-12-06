package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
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

// fakeMisskey serves a timeline of n notes, newest first, 1 minute apart.
type fakeMisskey struct {
	mu       sync.Mutex
	notes    []map[string]any
	notified []string
	calls    map[string]int
	lang     any // i.lang (nil = unset)
}

func newFakeMisskey(n int, base time.Time) *fakeMisskey {
	f := &fakeMisskey{calls: map[string]int{}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("n%04d", n-i) // descending ids, newest first
		vis := "public"
		user := map[string]any{"id": "u1", "username": "alice", "host": nil, "isBot": false}
		text := fmt.Sprintf("Goの話題 その%d **太字** https://example.com", i)
		switch {
		case i%10 == 3:
			vis = "followers"
			text = "secret-followers の話"
		case i%10 == 5:
			user = map[string]any{"id": "u2", "username": "newsbot", "host": "remote.example", "isBot": true}
		case i%10 == 7:
			user = map[string]any{"id": "u3", "username": "quiet", "host": nil, "isBot": false}
		case i%10 == 8:
			text = "ok"
		}
		f.notes = append(f.notes, map[string]any{
			"id": id, "createdAt": base.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
			"userId": user["id"], "user": user, "text": text, "cw": nil, "visibility": vis,
			"renoteCount": 0, "repliesCount": 0, "reactions": map[string]int{":like:": 2},
		})
	}
	return f
}

func (f *fakeMisskey) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.calls[r.URL.Path]++
	if r.URL.Path != "/api/miauth/sess/check" && r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/i":
		json.NewEncoder(w).Encode(map[string]any{"id": "me", "username": "alice", "lang": f.lang})
	case "/api/notes/timeline":
		// lastPage's "short page = last page" assumes allowPartial:false
		if body["allowPartial"] != false {
			w.WriteHeader(400)
			return
		}
		until, _ := body["untilId"].(string)
		limit := int(body["limit"].(float64))
		var page []map[string]any
		for _, n := range f.notes {
			if until != "" && n["id"].(string) >= until {
				continue
			}
			page = append(page, n)
			if len(page) == limit {
				break
			}
		}
		if page == nil {
			page = []map[string]any{}
		}
		json.NewEncoder(w).Encode(page)
	case "/api/notes/mentions":
		if body["untilId"] != nil {
			json.NewEncoder(w).Encode([]any{})
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": "m1", "createdAt": time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "userId": "u9", "user": map[string]any{"id": "u9", "username": "bob", "host": "other.example"}, "text": "@alice 見た?", "visibility": "public", "reactions": map[string]int{}},
			{"id": "m2", "createdAt": time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano), "userId": "u9", "user": map[string]any{"id": "u9", "username": "bob", "host": "other.example"}, "text": "秘密の話", "visibility": "specified", "reactions": map[string]int{}},
		})
	case "/api/users/show":
		var out []map[string]any
		for _, id := range body["userIds"].([]any) {
			desc := "hello"
			if id == "u3" {
				desc = "静かに暮らしたい #nobot"
			}
			out = append(out, map[string]any{"id": id, "username": "x", "description": desc})
		}
		json.NewEncoder(w).Encode(out)
	case "/api/notifications/create":
		f.notified = append(f.notified, fmt.Sprint(body["header"], "|", body["body"]))
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

// map lines start with the per-chunk number: "[12] @author | text"
var idRe = regexp.MustCompile(`(?m)^\[(\d+)\] `)

// fakeLLM groups every map input into one topic (plus one hallucinated id)
// and reduces by passing topics through.
func fakeLLM(t *testing.T, calls *int, mu *sync.Mutex, sawFollowers *bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		*calls++
		mu.Unlock()
		user := req.Messages[1].Content
		var content string
		if strings.Contains(req.Messages[0].Content, "1行1ノート") {
			// numbers as a model writes them, plus an id that is not in the input
			ids := []any{"bogus-id", 999}
			for _, m := range idRe.FindAllStringSubmatch(user, -1) {
				n, _ := strconv.Atoi(m[1])
				ids = append(ids, n)
			}
			if strings.Contains(user, "secret-followers") {
				*sawFollowers = true
			}
			j, _ := json.Marshal(map[string]any{"topics": []any{map[string]any{"title": "Go", "summary": "Goの話", "note_ids": ids, "weight": 4}}})
			content = "```json\n" + string(j) + "\n```"
		} else {
			var in struct {
				Topics []struct {
					NoteIDs []string `json:"note_ids"`
				} `json:"topics"`
			}
			_ = json.Unmarshal([]byte(user), &in)
			first := in.Topics[0].NoteIDs[0]
			j, _ := json.Marshal(map[string]any{
				// Markdown and MFM-active syntax as LLMs produce it (see mfm.ForNote)
				"headline": "## **Go**の話題で持ちきり、`go vet` や @bob #golang も。",
				"topics":   []any{map[string]any{"title": "### Go", "summary": "*まとめ*", "note_ids": append([]string{"nope"}, in.Topics[0].NoteIDs...), "importance": 9}},
				// "" between the objects as gpt-oss on Groq wrote them (dropped, not a JSON retry)
				"notable": []any{map[string]any{"note_id": first, "reason": "反応が多い"}, "", map[string]any{"note_id": "fake", "reason": "x"}, ""},
			})
			content = "<think>…</think>" + string(j)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5}})
	})
}

func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	mk := newFakeMisskey(350, now.Add(-time.Minute))
	ms := httptest.NewServer(mk)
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
	accID, err := st.UpsertAccount(ctx, store.Account{ID: "acc1", Host: host, RemoteUserID: "me", Username: "alice", TokenEnc: enc})
	if err != nil {
		t.Fatal(err)
	}
	// 300 minutes back: notes older than that must not be fetched.
	if err := st.CreateRun(ctx, store.Run{ID: "run1", AccountID: accID, SinceMs: now.Add(-300 * time.Minute).UnixMilli(), UntilMs: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	chain := &llm.Chain{Providers: []*llm.Provider{
		llm.NewProvider(llm.ProviderConfig{Name: "tiny", BaseURL: ls.URL, Model: "m", MaxInputTokens: 2500, RPM: 1000}, ""),
	}}
	eng := &pipeline.Engine{Store: st, Box: box, LLM: chain,
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", Policy: norm.Policy{IncludeFollowers: true}},
		NewClient: func(h, tok string) *misskey.Client {
			c := misskey.New(h, tok)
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
	var res pipeline.Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		t.Fatal(err)
	}
	s := res.Stats
	t.Logf("stats=%+v llmCalls=%d timelineCalls=%d", s, llmCalls, mk.calls["/api/notes/timeline"])
	if s.Fetched < 299 || s.Fetched > 301 {
		t.Errorf("fetched=%d, want ≈300 (since cutoff)", s.Fetched)
	}
	if s.ExcludedPrivate != 30 || s.ExcludedBot < 60 || s.ExcludedLow != 30 {
		t.Errorf("exclusions wrong: %+v", s)
	}
	if s.Summarized != s.Fetched-s.ExcludedPrivate-s.ExcludedBot-s.ExcludedLow {
		t.Errorf("summarized mismatch: %+v", s)
	}
	if sawFollowers {
		t.Error("followers note reached a non-local provider")
	}
	if llmCalls < 3 {
		t.Errorf("expected several map chunks, got %d llm calls", llmCalls)
	}
	if len(res.Topics) != 1 || len(res.Topics[0].Notes) != 5 || res.Topics[0].Importance != 3 {
		t.Errorf("topic validation failed: %+v", res.Topics)
	}
	for _, n := range res.Topics[0].Notes {
		if strings.HasSuffix(n.URL, "/nope") || strings.HasSuffix(n.URL, "/bogus-id") || n.URL == "" {
			t.Errorf("bad note ref %+v", n)
		}
	}
	if len(res.Notable) != 1 {
		t.Errorf("notable should drop hallucinated ids: %+v", res.Notable)
	}
	if s.Mentions != 2 || s.MentionsHidden != 1 || len(res.Mentions) != 1 {
		t.Errorf("mentions: %+v %+v", s, res.Mentions)
	}
	// without a bot nobody is notified (no app notification any more)
	if len(mk.notified) != 0 {
		t.Errorf("must not send app notifications: %v", mk.notified)
	}
	acc, _ := st.GetAccount(ctx, accID)
	if !acc.LastUntilMs.Valid || acc.LastUntilMs.Int64 != r.UntilMs {
		t.Errorf("last_until not advanced")
	}
}

func TestBudgetDefers(t *testing.T) {
	p := llm.NewProvider(llm.ProviderConfig{Name: "p", BaseURL: "http://127.0.0.1:1", Model: "m", RPM: 1, MaxInputTokens: 100, MaxOutputTokens: 10}, "")
	ch := &llm.Chain{Providers: []*llm.Provider{p}}
	ctx := context.Background()
	_, _ = ch.Complete(ctx, llm.Request{EstInputTokens: 10}) // spends the minute's request (connection fails)
	_, err := ch.Complete(ctx, llm.Request{EstInputTokens: 10})
	var b *llm.ErrBudget
	if !errors.As(err, &b) {
		t.Fatalf("want ErrBudget, got %v", err)
	}
}
