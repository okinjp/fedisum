package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

// botFake is the bot's own server: mentions in, DM posts out. Every call
// must carry the bot token.
type botFake struct {
	mu       sync.Mutex
	now      time.Time
	mentions []map[string]any
	posts    []map[string]any
	otherTok int
}

func (f *botFake) mention(id, userID, username string, text string) {
	f.mentionFrom(id, userID, username, nil, text)
}

func (f *botFake) mentionFrom(id, userID, username string, host any, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mentions = append(f.mentions, map[string]any{
		"id": id, "createdAt": f.now.Format(time.RFC3339Nano), "userId": userID,
		"user": map[string]any{"id": userID, "username": username, "host": host},
		"text": text, "visibility": "public", "reactions": map[string]int{},
	})
}

func (f *botFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if r.Header.Get("Authorization") != "Bearer "+"bot"+"tok" {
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
			out = append(out, map[string]any{"id": id, "username": id, "host": nil, "description": ""})
		}
		enc.Encode(out)
	default:
		w.WriteHeader(404)
	}
}

type botTestEnv struct {
	f   *botFake
	st  *store.Store
	b   *Bot
	eng *pipeline.Engine
}

func newBotTestEnv(t *testing.T) *botTestEnv {
	t.Helper()
	ctx := context.Background()
	f := &botFake{now: time.Now()}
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
	b := &Bot{Client: bc, Host: host, Store: st, BaseURL: "https://sum.example", Log: slog.Default(),
		Limits: pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 5}, Now: func() time.Time { return f.now }}
	eng := &pipeline.Engine{Store: st, Box: box, Bot: bc, NewClient: newClient,
		LLM: &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(llm.ProviderConfig{Name: "x", BaseURL: ls.URL, Model: "m", MaxInputTokens: 6000, RPM: 10000}, "")}},
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example",
			Policy: norm.Policy{IncludeHome: true, IncludeFollowers: true}}}
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return &botTestEnv{f: f, st: st, b: b, eng: eng}
}

// drain runs worker ticks until no run is left.
func (p *botTestEnv) drain(t *testing.T) {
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

func (p *botTestEnv) lastPost() map[string]any {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.f.posts[len(p.f.posts)-1]
}
