package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func TestPermissions(t *testing.T) {
	p := Permissions(true, true)
	for _, want := range []string{"read:account", "read:mutes", "read:blocks", "read:channels"} {
		if !slices.Contains(p, want) {
			t.Errorf("missing %s in %v", want, p)
		}
	}
	if slices.Contains(p, "write:notifications") {
		t.Errorf("bot mode must not ask for write:notifications: %v", p)
	}
	if p := Permissions(true, false); len(p) != 1 || p[0] != "read:account" {
		t.Errorf("bot without passive: %v", p)
	}
	// without a bot nobody is notified, so the token never needs to write
	for _, p := range [][]string{Permissions(false, false), Permissions(false, true)} {
		if len(p) != 1 || p[0] != "read:account" {
			t.Errorf("no bot: %v", p)
		}
	}
}

// userServer is dave's home server: MiAuth plus the lists read for filtering.
// Token "tok" may read mutes; token "oldtok" (registered before passive mode)
// may not (403 PERMISSION_DENIED).
type userServer struct {
	mu       sync.Mutex
	token    string
	username string
	calls    map[string]int
}

func (u *userServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls[r.URL.Path]++
	enc := json.NewEncoder(w)
	if strings.HasSuffix(r.URL.Path, "/check") {
		enc.Encode(map[string]any{"ok": true, "token": u.token, "user": map[string]any{"id": "id-" + u.username, "username": u.username}})
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case tok == "revoked":
		w.WriteHeader(401)
		enc.Encode(map[string]any{"error": map[string]any{"code": "AUTHENTICATION_FAILED"}})
	case r.URL.Path == "/api/i":
		enc.Encode(map[string]any{"id": "id-dave", "mutedWords": []any{[]any{"ネタバレ"}}, "hardMutedWords": []any{"/^速報/"}, "mutedInstances": []any{"spam.example"}})
	case tok == "oldtok":
		w.WriteHeader(403)
		enc.Encode(map[string]any{"error": map[string]any{"code": "PERMISSION_DENIED"}})
	case r.URL.Path == "/api/mute/list":
		enc.Encode([]any{map[string]any{"id": "m1", "mutee": map[string]any{"id": "x1", "username": "loud", "host": "bot.example"}}})
	case r.URL.Path == "/api/blocking/list":
		enc.Encode([]any{map[string]any{"id": "b1", "blockee": map[string]any{"id": "x2", "username": "troll", "host": nil}}})
	case r.URL.Path == "/api/renote-mute/list":
		enc.Encode([]any{map[string]any{"id": "rm1", "mutee": map[string]any{"id": "x3", "username": "rnloud", "host": "bot.example"}}})
	case r.URL.Path == "/api/channels/mute/list":
		enc.Encode([]any{map[string]any{"id": "ch1", "name": "うるさいチャンネル"}})
	default:
		w.WriteHeader(404)
	}
}

func TestPassivePageGating(t *testing.T) {
	ctx := context.Background()
	us := &userServer{token: "tok", username: "dave", calls: map[string]int{}}
	mk := httptest.NewServer(us)
	defer mk.Close()
	host := strings.TrimPrefix(mk.URL, "http://")

	st, _ := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New([]byte(strings.Repeat("x", 32)))
	on := true
	cfg := &config.Config{BaseURL: "https://sum.example", AppName: "fedisum", RunsPerDay: 3, MaxPeriodDays: 7,
		Bot: &config.BotConfig{Host: "bot.example", Passive: &on}}
	var gotSession string
	s := &Server{Cfg: cfg, Store: st, Box: box, Log: slog.Default(),
		Detect:    detectAs(signin.MethodMiAuth),
		NewClient: func(h, tok string) *misskey.Client { c := misskey.New(h, tok); c.Scheme = "http"; return c },
		MiAuthURL: func(h, session string) string { gotSession = session; return "https://" + h + "/miauth/" + session },
	}
	h := s.Handler()

	// a finished passive run for dave@host, as the pipeline stores it
	pu, err := st.UpsertPassiveUser(ctx, store.PassiveUser{ID: "p1", Host: host, Username: "dave", BotUserID: "bot-dave"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(ctx, store.Run{ID: "r1", AccountID: pu.ID, SinceMs: 0, UntilMs: 1, Mode: store.ModePassive, TriggerKind: "bot"}); err != nil {
		t.Fatal(err)
	}
	ref := func(id, acct, match string) pipeline.NoteRef {
		return pipeline.NoteRef{URL: "https://bot.example/notes/" + id, Author: "@" + id, Acct: acct, Excerpt: match}
	}
	rnref := func(id string, by []string, channel string) pipeline.NoteRef {
		r := ref(id, "someone@bot.example", "エディタ")
		r.RenotedBy, r.Channel = by, channel
		return r
	}
	var res pipeline.Result
	res.Mode = "passive"
	res.Account = "@dave@" + host
	res.Headline = "いろいろありました"
	res.Coverage = &pipeline.Coverage{Followees: 3, Local: 2, Remote: 1, Fetched: 3, FollowingCount: -1}
	res.Topics = []pipeline.Topic{
		{Title: "エディタ", Summary: "s1", Importance: 3, Notes: []pipeline.NoteRef{
			ref("keep1", "alice@bot.example", "新しいエディタ"),
			ref("muted1", "loud@bot.example", "エディタ"),                             // muted user
			ref("blocked1", "troll@"+host, "エディタ"),                                // blocked (local to dave's server)
			ref("inst1", "x@spam.example", "エディタ"),                                // muted instance
			ref("word1", "bob@bot.example", "映画のネタバレ\nエディタ"),                      // muted word in the CW
			rnref("rn1", []string{"rnloud@bot.example"}, ""),                      // only renoted by a renote-muted user
			rnref("rn2", []string{"rnloud@bot.example", "alice@bot.example"}, ""), // also renoted by someone else: kept
			rnref("ch1note", nil, "ch1"),                                          // muted channel
		}},
		{Title: "速報", Summary: "s2", Importance: 2, Notes: []pipeline.NoteRef{
			ref("hard1", "carol@bot.example", "速報: 何か"), // hard-muted regex: the whole topic goes
		}},
	}
	res.Notable = []pipeline.Notable{{Note: ref("muted2", "loud@bot.example", "x"), Reason: "r"}, {Note: ref("keep2", "alice@bot.example", "y"), Reason: "r"}}
	rj, _ := json.Marshal(res)
	if err := st.Finish(ctx, "r1", "pubP", "{}", string(rj)); err != nil {
		t.Fatal(err)
	}

	get := func(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. not logged in: login form, nothing of the list
	rec := get("/s/pubP")
	body := rec.Body.String()
	if rec.Code != 401 || !strings.Contains(body, `name="next" value="/s/pubP"`) || !strings.Contains(body, `value="@dave@`+host+`"`) || strings.Contains(body, "keep1") {
		t.Fatalf("gate: %d\n%s", rec.Code, body)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("gated page must not be cached")
	}

	// 2. the DM's registration link: index keeps next; login → MiAuth → back to the page
	rec = get("/?host=" + url.QueryEscape(host) + "&next=" + url.QueryEscape("/s/pubP"))
	if !strings.Contains(rec.Body.String(), `name="next" value="/s/pubP"`) {
		t.Fatalf("index next: %s", rec.Body)
	}
	if rec = get("/?next=" + url.QueryEscape("//evil.example")); strings.Contains(rec.Body.String(), "evil") {
		t.Errorf("open redirect value leaked into the form")
	}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"host": {host}, "next": {"/s/pubP"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	next, state := cookie(rec, nextCookie), cookie(rec, stateCookie)
	if rec.Code != 303 || next == nil || state == nil {
		t.Fatalf("login: %d %v", rec.Code, rec.Result().Cookies())
	}
	rec = get("/callback?session="+gotSession, next, state)
	if rec.Code != 303 || rec.Header().Get("Location") != "/s/pubP" {
		t.Fatalf("callback should return to the page: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	var sess *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			sess = c
		}
	}
	acc, err := st.FindAccountByAcct(ctx, host, "dave")
	if err != nil || !acc.FiltersJSON.Valid {
		t.Fatalf("filters must be read at registration: %v %+v", err, acc)
	}
	listCalls := us.calls["/api/mute/list"]

	// 3. logged in as dave: filtered lists
	rec = get("/s/pubP", sess)
	b, _ := io.ReadAll(rec.Body)
	body = string(b)
	if rec.Code != 200 {
		t.Fatalf("page: %d\n%s", rec.Code, body)
	}
	for _, want := range []string{"keep1", "keep2", "rn2", "エディタ", "簡易モードについて", "擬似タイムラインです", "チャンネル・リスト・自分の投稿・メンションは含みません", "ミュート対象の話題に触れている"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, gone := range []string{"muted1", "blocked1", "inst1", "word1", "hard1", "muted2", "速報", "rn1", "ch1note", "を非表示にしました", "簡易モードでは、あなた宛てのメンションは取得しません"} {
		if strings.Contains(body, gone) {
			t.Errorf("page shows filtered %q", gone)
		}
	}
	if us.calls["/api/mute/list"] != listCalls {
		t.Errorf("fresh filters should come from the stored copy")
	}

	// 4. someone else logged in: refused
	us.username, us.token = "eve", "tok"
	req = httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"host": {host}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	rec = get("/callback?session="+gotSession, cookie(rec, stateCookie))
	eve := cookie(rec, cookieName)
	rec = get("/s/pubP", eve)
	if rec.Code != 403 || strings.Contains(rec.Body.String(), "keep1") || !strings.Contains(rec.Body.String(), "@eve@") {
		t.Errorf("other user: %d\n%s", rec.Code, rec.Body)
	}

	// 5. a token without read:mutes (registered earlier): asked to log in again
	us.username, us.token = "dave", "oldtok"
	enc, _ := box.Seal("oldtok")
	if _, err := st.UpsertAccount(ctx, store.Account{Host: host, RemoteUserID: "id-dave", Username: "dave", TokenEnc: enc}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.DB.Exec(`UPDATE accounts SET filters_json=NULL, filters_ms=NULL WHERE id=?`, acc.ID)
	rec = get("/s/pubP", sess)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "権限がありません") || strings.Contains(rec.Body.String(), "keep1") {
		t.Errorf("reauth: %d\n%s", rec.Code, rec.Body)
	}
}

// cookie returns the cookie of that name set by the response, or nil.
func cookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}
