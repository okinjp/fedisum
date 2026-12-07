package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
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

func TestParse(t *testing.T) {
	cases := map[string]command{
		"@sum まとめて":                cmdSummary,
		"@sum@bot.example summary": cmdSummary,
		"@sum help":                cmdHelp,
		"@sum 登録解除":                cmdForget,
		"@sum ありがとう!":              cmdNone,
		"@summary_bot こんにちは":       cmdNone, // the bot's name alone must not trigger
		"@sum 削除された投稿のまとめ":         cmdNone, // the command must be the whole message
		"@sum まとめありがとう":            cmdNone,
		"@sum checksum":            cmdNone,
		"@sum sum":                 cmdSummary,
		"@sum 3時間分まとめて！":           cmdSummary,
		"@sum 直近2日をまとめてください":       cmdSummary,
		"@sum summary please":      cmdSummary,
		"@sum サマリー":                cmdSummary,
		"@sum 使い方を教えて":             cmdHelp,
		"@sum ヘルプの話":               cmdNone,
		"@sum forget me":           cmdForget,
		"@sum 登録解除したい理由":           cmdNone,
		"@sum 3dプリンタのまとめ":          cmdNone,
	}
	for in, want := range cases {
		if got := parse(in); got != want {
			t.Errorf("parse(%q)=%v want %v", in, got, want)
		}
	}
}

// fake is one Misskey server hosting both the bot (token "bottok", id "bot")
// and a local user alice (token "tok", id "alice").
type fake struct {
	mu       sync.Mutex
	mentions []map[string]any // mentions of the bot
	posts    []map[string]any // notes/create bodies
	notified int
	// createStatus: statuses the next notes/create calls answer with (then ok)
	createStatus []int
	creates      int // notes/create calls, failed ones included
}

func (f *fake) mention(id, userID, username string, host any, text string, isBot bool) {
	f.mentionAt(id, userID, username, host, text, isBot, time.Now())
}

func (f *fake) mentionAt(id, userID, username string, host any, text string, isBot bool, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mentions = append(f.mentions, map[string]any{
		"id": id, "createdAt": at.Format(time.RFC3339Nano), "userId": userID,
		"user": map[string]any{"id": userID, "username": username, "host": host, "isBot": isBot},
		"text": text, "visibility": "public", "reactions": map[string]int{},
	})
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	switch {
	case r.URL.Path == "/api/i" && tok == "bottok":
		enc.Encode(map[string]any{"id": "bot", "username": "sum"})
	case r.URL.Path == "/api/notes/mentions" && tok == "bottok":
		since, _ := body["sinceId"].(string)
		limit := int(body["limit"].(float64))
		out := []map[string]any{}
		for i := len(f.mentions) - 1; i >= 0; i-- { // newest first unless sinceId
			m := f.mentions[i]
			if since != "" && m["id"].(string) <= since {
				continue
			}
			out = append(out, m)
		}
		if len(out) > limit {
			out = out[:limit]
		}
		enc.Encode(out)
	case r.URL.Path == "/api/notes/create" && tok == "bottok":
		f.creates++
		if len(f.createStatus) > 0 {
			st := f.createStatus[0]
			f.createStatus = f.createStatus[1:]
			if st == 429 {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(st)
			enc.Encode(map[string]any{"error": map[string]any{"code": "INJECTED"}})
			return
		}
		f.posts = append(f.posts, body)
		enc.Encode(map[string]any{"createdNote": map[string]any{"id": fmt.Sprintf("p%d", len(f.posts))}})
	case r.URL.Path == "/api/notes/timeline" && tok == "tok":
		if body["untilId"] != nil {
			enc.Encode([]any{})
			return
		}
		var out []map[string]any
		for i := 0; i < 5; i++ {
			out = append(out, map[string]any{"id": fmt.Sprintf("t%d", 9-i), "createdAt": time.Now().Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339Nano),
				"userId": "carol", "user": map[string]any{"id": "carol", "username": "carol"}, "text": "新しいエディタを試している話 その" + fmt.Sprint(i),
				"visibility": "public", "reactions": map[string]int{"👍": 3}})
		}
		enc.Encode(out)
	case r.URL.Path == "/api/i" && tok == "tok":
		enc.Encode(map[string]any{"id": "alice", "username": "alice", "lang": "ja-JP"})
	case r.URL.Path == "/api/notes/mentions" && tok == "tok":
		enc.Encode([]any{})
	case r.URL.Path == "/api/users/show" && tok == "tok":
		enc.Encode([]any{map[string]any{"id": "carol", "username": "carol", "description": ""}})
	case r.URL.Path == "/api/notifications/create" && tok == "tok":
		f.notified++
		w.WriteHeader(204)
	default:
		w.WriteHeader(401)
	}
}

var idRe = regexp.MustCompile(`(?m)^\[(\d+)\] `)

func fakeLLM() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		var content string
		if m := idRe.FindAllStringSubmatch(req.Messages[1].Content, -1); m != nil {
			ids := []string{}
			for _, x := range m {
				ids = append(ids, x[1])
			}
			j, _ := json.Marshal(map[string]any{"topics": []any{map[string]any{"title": "エディタ", "summary": "s", "note_ids": ids, "weight": 3}}})
			content = string(j)
		} else {
			var in struct {
				Topics []struct {
					NoteIDs []string `json:"note_ids"`
				} `json:"topics"`
			}
			_ = json.Unmarshal([]byte(req.Messages[1].Content), &in)
			j, _ := json.Marshal(map[string]any{"headline": "エディタの話題が中心でした。", "topics": []any{map[string]any{"title": "エディタ", "summary": "s", "note_ids": in.Topics[0].NoteIDs, "importance": 4}}})
			content = string(j)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}})
	})
}

func TestBotFlow(t *testing.T) {
	ctx := context.Background()
	f := &fake{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ls := httptest.NewServer(fakeLLM())
	defer ls.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	newClient := func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c }

	st, _ := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	botClient := newClient(host, "bottok")
	b := &Bot{Client: botClient, Host: host, Store: st, BaseURL: "https://sum.example", Log: slog.Default(),
		Limits: pipeline.Limits{MaxPeriodDays: 7, RunsPerDay: 2}}

	// backlog before first start is ignored
	f.mention("m001", "alice", "alice", nil, "@sum まとめ", false)
	if err := b.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := b.Poll(ctx); n != 0 {
		t.Fatalf("backlog handled: %d", n)
	}
	// the poll reached the server: fedisum status sees it
	if hb, err := st.Heartbeats(ctx); err != nil || hb[store.HeartbeatBotOKKey].Ms == 0 {
		t.Fatalf("poll heartbeat: %+v %v", hb, err)
	}

	// unregistered → registration link, specified reply to the mention
	f.mention("m002", "alice", "alice", nil, "@sum まとめて", false)
	f.mention("m003", "bob", "bob", "remote.example", "@sum@"+host+" まとめ", false)
	f.mention("m004", "news", "news", nil, "@sum まとめ", true) // bot author: ignored
	f.mention("m005", "alice", "alice", nil, "@sum ありがとう", false)
	if _, err := b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.posts) != 2 {
		t.Fatalf("want 2 replies, got %d: %v", len(f.posts), f.posts)
	}
	p := f.posts[0]
	if p["visibility"] != "specified" || p["replyId"] != "m002" || !strings.Contains(p["text"].(string), "https://sum.example/?host="+url.QueryEscape(host)) {
		t.Errorf("alice reply: %v", p)
	}
	if ids := p["visibleUserIds"].([]any); len(ids) != 1 || ids[0] != "alice" {
		t.Errorf("visibleUserIds: %v", ids)
	}
	if !strings.Contains(f.posts[1]["text"].(string), "host=remote.example") {
		t.Errorf("remote user must be sent to their own server: %v", f.posts[1]["text"])
	}

	// re-polling handles nothing new
	if n, _ := b.Poll(ctx); n != 0 {
		t.Fatalf("re-handled %d", n)
	}

	// register alice (as the Web MiAuth flow would), then ask again
	enc, _ := box.Seal("tok")
	if _, err := st.UpsertAccount(ctx, store.Account{ID: "acc-alice", Host: host, RemoteUserID: "alice", Username: "Alice", TokenEnc: enc}); err != nil {
		t.Fatal(err)
	}
	f.mention("m006", "alice", "alice", nil, "@sum まとめ", false)
	f.mention("m007", "alice", "alice", nil, "@sum まとめ", false) // duplicate while running
	if _, err := b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.posts[2]["text"].(string), "直近7日(初回)のまとめを始めました") || !strings.Contains(f.posts[3]["text"].(string), "まだ作っています") {
		t.Fatalf("start replies: %v / %v", f.posts[2]["text"], f.posts[3]["text"])
	}

	// run the pipeline to completion; delivery must be a bot reply, not a notification
	eng := &pipeline.Engine{Store: st, Box: box, Bot: botClient, NewClient: newClient,
		LLM: &llm.Chain{Providers: []*llm.Provider{llm.NewProvider(llm.ProviderConfig{Name: "x", BaseURL: ls.URL, Model: "m"}, "")}},
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example"}}
	for i := 0; i < 100; i++ {
		if did, err := eng.Tick(ctx); err != nil {
			t.Fatal(err)
		} else if !did {
			time.Sleep(3 * time.Millisecond)
		}
		if r, err := st.ActiveRun(ctx, "acc-alice"); err == store.ErrNotFound {
			break
		} else if i == 99 {
			t.Fatalf("stuck in %s: %v", r.State, r.Error)
		}
	}
	last := f.posts[len(f.posts)-1]
	if last["replyId"] != "m006" || !strings.Contains(last["text"].(string), "https://sum.example/s/") || !strings.Contains(last["text"].(string), "エディタの話題") {
		t.Fatalf("delivery reply: %v", last)
	}
	if f.notified != 0 {
		t.Errorf("bot runs must not also send notifications")
	}

	// daily limit (RunsPerDay=2): one more run is allowed, then refused
	f.mention("m008", "alice", "alice", nil, "@sum まとめ", false)
	_, _ = b.Poll(ctx)
	if r, err := st.ActiveRun(ctx, "acc-alice"); err != nil {
		t.Fatal(err)
	} else {
		_ = st.Advance(ctx, r.ID, store.StateDone, nil, 0)
	}
	f.mention("m009", "alice", "alice", nil, "@sum まとめ", false)
	_, _ = b.Poll(ctx)
	if !strings.Contains(f.posts[len(f.posts)-1]["text"].(string), "上限") {
		t.Errorf("limit reply: %v", f.posts[len(f.posts)-1]["text"])
	}

	// forget removes the account and token
	f.mention("m010", "alice", "alice", nil, "@sum 登録解除", false)
	_, _ = b.Poll(ctx)
	if _, err := st.FindAccountByAcct(ctx, host, "alice"); err != store.ErrNotFound {
		t.Errorf("account not deleted: %v", err)
	}
}

// A poll that fails records when and what kind (never the error text).
func TestPollHeartbeatError(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("<html>down for SECRET-BODY</html>"))
	}))
	defer srv.Close()
	c := misskey.New(strings.TrimPrefix(srv.URL, "http://"), "bottok")
	c.Scheme = "http"
	st, _ := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := &Bot{Client: c, Store: st, Log: slog.Default()}
	if _, err := b.Poll(ctx); err == nil {
		t.Fatal("poll of a failing server succeeded")
	}
	hb, err := st.Heartbeats(ctx)
	if err != nil || hb[store.HeartbeatBotErrKey].Ms == 0 || hb[store.HeartbeatBotErrKey].Kind != "server_5xx" || hb[store.HeartbeatBotOKKey].Ms != 0 {
		t.Fatalf("heartbeats: %+v %v", hb, err)
	}
	v, _ := st.GetKV(ctx, store.HeartbeatBotErrKey)
	if strings.Contains(v, "SECRET") {
		t.Errorf("error text stored: %s", v)
	}
}
