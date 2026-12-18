package pipeline_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/okinjp/fedisum/internal/llm"
	"github.com/okinjp/fedisum/internal/misskey"
	"github.com/okinjp/fedisum/internal/norm"
	"github.com/okinjp/fedisum/internal/pipeline"
	"github.com/okinjp/fedisum/internal/secret"
	"github.com/okinjp/fedisum/internal/store"
)

// srv is one Misskey server hosting the user (token "tok", id "me") and the
// bot (token "bottok"). Failures can be injected per path.
type srv struct {
	mu       sync.Mutex
	tl       []map[string]any // newest first (ids descending)
	ltl      []map[string]any // local timeline, same shape
	mentions []map[string]any // newest first
	lang     any
	desc     map[string]string // users/show description by id
	users    map[string]bool   // users/show by username: known names (else 400 NO_SUCH_USER)
	failN    map[string]int    // path -> remaining injected failures
	failSt   map[string]int    // path -> status of injected failures
	failCode map[string]string // path -> error code of injected failures
	failMsg  string            // error.message of injected failures ("" = "injected")
	// createFail decides the status of a notes/create (0 = ok).
	createFail func(body map[string]any) (int, string)
	calls      map[string]int
	// mutes is /api/mute/list's answer: mutee users (id/username/host)
	mutes    []map[string]any
	dms      []map[string]any
	notified []string
}

func newSrv() *srv {
	return &srv{desc: map[string]string{}, users: map[string]bool{"alice": true}, failN: map[string]int{}, failSt: map[string]int{},
		failCode: map[string]string{}, calls: map[string]int{}}
}

func (f *srv) fail(path string, n, status int, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failN[path], f.failSt[path], f.failCode[path] = n, status, code
}

func (f *srv) dmCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dms)
}

func (f *srv) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.calls[r.URL.Path]++
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if n := f.failN[r.URL.Path]; n != 0 {
		if n > 0 {
			f.failN[r.URL.Path]--
		}
		w.WriteHeader(f.failSt[r.URL.Path])
		msg := "injected"
		if f.failMsg != "" {
			msg = f.failMsg
		}
		enc.Encode(map[string]any{"error": map[string]any{"code": f.failCode[r.URL.Path], "message": msg}})
		return
	}
	if tok != "tok" && tok != "bottok" {
		w.WriteHeader(401)
		return
	}
	page := func(src []map[string]any) []map[string]any {
		until, _ := body["untilId"].(string)
		limit := int(body["limit"].(float64))
		out := []map[string]any{}
		for _, n := range src {
			if until != "" && n["id"].(string) >= until {
				continue
			}
			out = append(out, n)
			if len(out) == limit {
				break
			}
		}
		return out
	}
	switch r.URL.Path {
	case "/api/i":
		enc.Encode(map[string]any{"id": "me", "username": "alice", "lang": f.lang})
	case "/api/notes/timeline":
		enc.Encode(page(f.tl))
	case "/api/notes/local-timeline":
		if body["allowPartial"] != false {
			w.WriteHeader(400)
			return
		}
		enc.Encode(page(f.ltl))
	case "/api/notes/mentions":
		enc.Encode(page(f.mentions))
	case "/api/mute/list":
		// newest first by id (mu9999 down to mu0000), untilId/limit paged
		all := []map[string]any{}
		for i, u := range f.mutes {
			all = append(all, map[string]any{"id": fmt.Sprintf("mu%04d", 9999-i), "muteeId": u["id"], "mutee": u})
		}
		enc.Encode(page(all))
	case "/api/users/show":
		if name, ok := body["username"].(string); ok {
			if !f.users[name] {
				w.WriteHeader(400)
				enc.Encode(map[string]any{"error": map[string]any{"code": "NO_SUCH_USER"}})
				return
			}
			enc.Encode(map[string]any{"id": "bot-" + name, "username": name})
			return
		}
		out := []map[string]any{}
		for _, id := range body["userIds"].([]any) {
			out = append(out, map[string]any{"id": id, "username": "x", "description": f.desc[id.(string)]})
		}
		enc.Encode(out)
	case "/api/notes/create":
		if f.createFail != nil {
			if st, code := f.createFail(body); st != 0 {
				w.WriteHeader(st)
				enc.Encode(map[string]any{"error": map[string]any{"code": code}})
				return
			}
		}
		f.dms = append(f.dms, body)
		enc.Encode(map[string]any{"createdNote": map[string]any{"id": fmt.Sprintf("dm%d", len(f.dms))}})
	case "/api/notifications/create":
		f.notified = append(f.notified, fmt.Sprint(body["body"]))
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

var base = time.Now().Truncate(time.Second)

// note builds a timeline note at base - ago.
func note(id string, ago time.Duration, user, text, vis string) map[string]any {
	return map[string]any{"id": id, "createdAt": base.Add(-ago).Format(time.RFC3339Nano), "userId": user,
		"user": map[string]any{"id": user, "username": user, "host": nil}, "text": text, "visibility": vis,
		"reactions": map[string]int{"👍": 1}}
}

// notes makes n public notes, one minute apart, newest first, ids descending.
func notes(n int, prefix string) []map[string]any {
	var out []map[string]any
	for i := 0; i < n; i++ {
		out = append(out, note(fmt.Sprintf("%s%05d", prefix, 99999-i), time.Duration(i+1)*time.Minute, "carol", fmt.Sprintf("いろいろな話題について書いたノート その%d", i), "public"))
	}
	return out
}

// llmCall is one request the fake LLM saw.
type llmCall struct {
	provider, system, user string
}

// fakeLM is an OpenAI-compatible server; /p/{name} distinguishes providers.
type fakeLM struct {
	mu    sync.Mutex
	calls []llmCall
	// status per provider (0 = ok)
	status map[string]int
	// bad: how many replies of a kind ("map" / "reduce") are not JSON (-1 = always)
	bad map[string]int
	// headline of the reduce reply
	headline string
	// mapSummary overrides the map topic summary
	mapSummary string
	// emptyMap: map replies have no topics
	emptyMap bool
	// truncateOver: a map input with more notes than this is cut off
	// (finish_reason "length"); 0 = never
	truncateOver int
	// truncateReduce: every reduce reply is cut off (finish_reason
	// "length"), however small the input
	truncateReduce bool
}

func newLM() *fakeLM {
	return &fakeLM{status: map[string]int{}, bad: map[string]int{}, headline: "エディタの話題が中心でした。"}
}

func (f *fakeLM) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if kindOf(c.system) == kind {
			n++
		}
	}
	return n
}

func kindOf(system string) string {
	if strings.Contains(system, "1行1ノート") || strings.Contains(system, "one note per line") {
		return "map"
	}
	return "reduce"
}

func (f *fakeLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []llm.Message `json:"messages"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &req)
	prov := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/p/"), "/chat/completions")
	f.mu.Lock()
	f.calls = append(f.calls, llmCall{prov, req.Messages[0].Content, req.Messages[1].Content})
	st := f.status[prov]
	kind := kindOf(req.Messages[0].Content)
	bad := f.bad[kind] != 0
	if f.bad[kind] > 0 {
		f.bad[kind]--
	}
	headline, mapSummary, emptyMap, truncOver := f.headline, f.mapSummary, f.emptyMap, f.truncateOver
	truncReduce := f.truncateReduce
	f.mu.Unlock()
	if kind == "reduce" && truncReduce {
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"headline":"`}, "finish_reason": "length"}}})
		return
	}
	if kind == "map" && truncOver > 0 && len(idRe.FindAllString(req.Messages[1].Content, -1)) > truncOver {
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"topics":[{"title":"`}, "finish_reason": "length"}}})
		return
	}
	if st != 0 {
		w.WriteHeader(st)
		fmt.Fprint(w, `{"error":"SECRET-ECHO"}`)
		return
	}
	var content string
	switch {
	case bad:
		content = "sorry, I cannot do JSON today"
	case kind == "map":
		ids := []string{}
		for _, m := range idRe.FindAllStringSubmatch(req.Messages[1].Content, -1) {
			ids = append(ids, m[1])
		}
		topics := []any{map[string]any{"title": "エディタ", "summary": "s" + mapSummary, "note_ids": ids, "weight": 3}}
		if emptyMap {
			topics = []any{}
		}
		j, _ := json.Marshal(map[string]any{"topics": topics})
		content = string(j)
	default:
		var in struct {
			Topics []struct {
				I       int      `json:"i"`
				NoteIDs []string `json:"note_ids"`
			} `json:"topics"`
		}
		_ = json.Unmarshal([]byte(req.Messages[1].Content), &in)
		from := []int{}
		for _, t := range in.Topics {
			from = append(from, t.I)
		}
		j, _ := json.Marshal(map[string]any{"headline": headline,
			"topics": []any{map[string]any{"title": "エディタ", "summary": "s", "from": from, "importance": 4}}})
		content = string(j)
	}
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}})
}

type env struct {
	t     *testing.T
	ctx   context.Context
	f     *srv
	lm    *fakeLM
	st    *store.Store
	path  string
	box   *secret.Box
	eng   *pipeline.Engine
	host  string
	accID string
	lmURL string
}

type envOpt struct {
	noBot     bool
	providers []llm.ProviderConfig // BaseURL is filled with the fake's /p/{name}
	policy    norm.Policy
	maxNotes  int
}

func newEnv(t *testing.T, o envOpt) *env {
	t.Helper()
	e := &env{t: t, ctx: context.Background(), f: newSrv(), lm: newLM()}
	ms := httptest.NewServer(e.f)
	t.Cleanup(ms.Close)
	ls := httptest.NewServer(e.lm)
	t.Cleanup(ls.Close)
	e.lmURL = ls.URL
	e.host = strings.TrimPrefix(ms.URL, "http://")
	e.path = filepath.Join(t.TempDir(), "p.db")
	st, err := store.Open(e.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.st = st
	e.box, _ = secret.New([]byte(strings.Repeat("k", 32)))
	tok, _ := e.box.Seal("tok")
	e.accID, err = st.UpsertAccount(e.ctx, store.Account{ID: "acc1", Host: e.host, RemoteUserID: "me", Username: "alice", TokenEnc: tok})
	if err != nil {
		t.Fatal(err)
	}
	if o.providers == nil {
		o.providers = []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 6000}}
	}
	if o.policy == (norm.Policy{}) {
		o.policy = norm.Policy{IncludeHome: true}
	}
	e.eng = e.engine(st, o)
	return e
}

func (e *env) engine(st *store.Store, o envOpt) *pipeline.Engine {
	if o.providers == nil {
		o.providers = []llm.ProviderConfig{{Name: "x", Model: "m", MaxInputTokens: 6000}}
	}
	if o.policy == (norm.Policy{}) {
		o.policy = norm.Policy{IncludeHome: true}
	}
	ch := &llm.Chain{}
	for _, p := range o.providers {
		p.BaseURL = e.lmURL + "/p/" + p.Name
		ch.Providers = append(ch.Providers, llm.NewProvider(p, ""))
	}
	ch.UseState(st)
	newClient := func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c }
	eng := &pipeline.Engine{Store: st, Box: e.box, LLM: ch, NewClient: newClient, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Opt: pipeline.Options{PageDelay: time.Millisecond, BaseURL: "https://sum.example", Policy: o.policy, MaxNotes: o.maxNotes}}
	if !o.noBot {
		eng.Bot = newClient(e.host, "bottok")
	}
	return eng
}

// botRun creates a bot-triggered active run over [since, until).
func (e *env) botRun(id string, since, until time.Time, kind string) {
	e.t.Helper()
	err := e.st.CreateRun(e.ctx, store.Run{ID: id, AccountID: e.accID, SinceMs: since.UnixMilli(), UntilMs: until.UnixMilli(), TriggerKind: "bot",
		ReplyNoteID: sql.NullString{String: "m-" + id, Valid: true}, ReplyUserID: sql.NullString{String: "bot-alice", Valid: true},
		ReplyAcct: sql.NullString{String: "@alice", Valid: true}, OwnerKey: store.OwnerKey(e.host, "me"), PeriodKind: kind})
	if err != nil {
		e.t.Fatal(err)
	}
}

// drive ticks until the run is done or failed (failing the test otherwise).
// With hurry, a deferred/backed-off run is made due again at once.
func (e *env) drive(id string, hurry bool) *store.Run {
	e.t.Helper()
	for i := 0; i < 400; i++ {
		did, err := e.eng.Tick(e.ctx)
		if err != nil {
			e.t.Fatal(err)
		}
		r, err := e.st.GetRun(e.ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil // deleted (owner unregistered / token revoked)
		}
		if r.State == store.StateDone || r.State == store.StateFailed {
			return r
		}
		if !did {
			if hurry {
				_, _ = e.st.DB.Exec(`UPDATE runs SET next_ms=0 WHERE id=?`, id)
			} else {
				time.Sleep(2 * time.Millisecond)
			}
		}
	}
	r, _ := e.st.GetRun(e.ctx, id)
	e.t.Fatalf("run stuck in %s: %v", r.State, r.Error.String)
	return nil
}

func result(t *testing.T, r *store.Run) pipeline.Result {
	t.Helper()
	var res pipeline.Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		t.Fatalf("result: %v (%q)", err, r.ResultJSON.String)
	}
	return res
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
