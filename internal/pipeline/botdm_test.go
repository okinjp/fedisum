package pipeline_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// fakeBotServer is the bot's home server. The user lives on another server.
type fakeBotServer struct {
	mu      sync.Mutex
	lookups []map[string]any
	notes   []map[string]any
}

func (f *fakeBotServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer bottok" {
		w.WriteHeader(401)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/users/show":
		f.lookups = append(f.lookups, body)
		host, _ := body["host"].(string)
		json.NewEncoder(w).Encode(map[string]any{"id": "remote-alice", "username": body["username"], "host": host})
	case "/api/notes/create":
		f.notes = append(f.notes, body)
		json.NewEncoder(w).Encode(map[string]any{"createdNote": map[string]any{"id": "dm1"}})
	default:
		w.WriteHeader(404)
	}
}

// A web-started run is delivered as a specified note from the bot, not as a
// notification through the user's token.
func TestWebRunDeliveredByBotDM(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	mk := newFakeMisskey(120, now.Add(-time.Minute))
	ms := httptest.NewServer(mk)
	defer ms.Close()
	bs := &fakeBotServer{}
	bsrv := httptest.NewServer(bs)
	defer bsrv.Close()
	var calls int
	var mu sync.Mutex
	var sawFollowers bool
	ls := httptest.NewServer(fakeLLM(t, &calls, &mu, &sawFollowers))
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
	userHost := strings.TrimPrefix(ms.URL, "http://")
	accID, err := st.UpsertAccount(ctx, store.Account{ID: "acc1", Host: userHost, RemoteUserID: "me", Username: "alice", TokenEnc: enc})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(ctx, store.Run{ID: "run1", AccountID: accID, SinceMs: now.Add(-200 * time.Minute).UnixMilli(), UntilMs: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	mkClient := func(h, tok string) *misskey.Client {
		c := misskey.New(h, tok)
		c.Scheme = "http"
		return c
	}
	eng := &pipeline.Engine{Store: st, Box: box,
		LLM:       &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(llm.ProviderConfig{Name: "p", BaseURL: ls.URL, Model: "m", MaxInputTokens: 4000, RPM: 1000}, "")}},
		Bot:       mkClient(strings.TrimPrefix(bsrv.URL, "http://"), "bottok"),
		Opt:       pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example"},
		NewClient: mkClient,
	}
	for i := 0; i < 200; i++ {
		if did, err := eng.Tick(ctx); err != nil {
			t.Fatal(err)
		} else if !did {
			if r, _ := st.GetRun(ctx, "run1"); r.State == store.StateDone || r.State == store.StateFailed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r, _ := st.GetRun(ctx, "run1")
	if r.State != store.StateDone {
		t.Fatalf("state=%s err=%v", r.State, r.Error.String)
	}
	if len(mk.notified) != 0 {
		t.Errorf("must not use notifications/create when a bot is set: %v", mk.notified)
	}
	if len(bs.lookups) != 1 || bs.lookups[0]["username"] != "alice" || bs.lookups[0]["host"] != userHost {
		t.Errorf("lookup: %v", bs.lookups)
	}
	if len(bs.notes) != 1 {
		t.Fatalf("bot notes: %v", bs.notes)
	}
	n := bs.notes[0]
	ids, _ := n["visibleUserIds"].([]any)
	text, _ := n["text"].(string)
	if n["visibility"] != "specified" || len(ids) != 1 || ids[0] != "remote-alice" || n["replyId"] != nil {
		t.Errorf("dm shape: %v", n)
	}
	if !strings.HasPrefix(text, "@alice@"+userHost+" ") || !strings.Contains(text, "https://sum.example/s/") {
		t.Errorf("dm text: %q", text)
	}
	// LLM Markdown: bold kept (MFM has it), the rest made plain; mentions and
	// hashtags from the model are defused so nobody else is added to the DM.
	if !strings.Contains(text, "**Go**の話題で持ちきり、go vet や ＠bob ＃golang も。") || strings.ContainsAny(text, "`#") || strings.Count(text, "@") != 2 {
		t.Errorf("dm body not MFM-safe: %q", text)
	}
	var res pipeline.Result
	_ = json.Unmarshal([]byte(r.ResultJSON.String), &res)
	if res.Headline != "**Go**の話題で持ちきり、go vet や @bob #golang も。" || res.Topics[0].Title != "Go" || res.Topics[0].Summary != "まとめ" {
		t.Errorf("stored text not cleaned: %q %+v", res.Headline, res.Topics[0])
	}
}
