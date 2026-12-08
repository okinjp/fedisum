package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

var reCSRF = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
var reToken = regexp.MustCompile(`fds_[A-Za-z0-9_-]+`)

// issueViaPage issues a token through /tokens and returns the plaintext.
func issueViaPage(t *testing.T, e *webEnv, c *http.Cookie, name string) string {
	t.Helper()
	rec := e.do("GET", "/tokens", nil, nil, c)
	if rec.Code != 200 {
		t.Fatalf("tokens page: %d", rec.Code)
	}
	m := reCSRF.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("no csrf on tokens page")
	}
	rec = e.do("POST", "/tokens", url.Values{"csrf": {m[1]}, "name": {name}, "days": {"365"}}, nil, c)
	if rec.Code != 200 {
		t.Fatalf("issue: %d\n%s", rec.Code, rec.Body)
	}
	tok := reToken.FindString(rec.Body.String())
	if tok == "" {
		t.Fatalf("no token shown:\n%s", rec.Body)
	}
	// shown once: the plain page does not carry it again
	rec = e.do("GET", "/tokens", nil, nil, c)
	if strings.Contains(rec.Body.String(), tok) {
		t.Error("token shown again on the list page")
	}
	return tok
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestAPIReadFlow(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	eve, _ := e.login("eve")
	tok := issueViaPage(t, e, dc, "diary")

	e.finishedRun("r1", dave.ID, "pub1", pipeline.Result{Headline: "今日の話題", Account: "@dave@x",
		Zatsu: "雑な文", ZatsuShorts: []string{"小鉢"}})
	e.finishedRun("r2", eve.ID, "pub2", pipeline.Result{Headline: "eve"})
	if _, err := e.st.DB.Exec(`UPDATE runs SET state='done', finished_ms=created_ms`); err != nil {
		t.Fatal(err)
	}

	rec := e.do("GET", "/api/v1/me", nil, bearer(tok))
	if rec.Code != 200 {
		t.Fatalf("me: %d %s", rec.Code, rec.Body)
	}
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["username"] != "dave" || me["result_days"] == nil {
		t.Errorf("me: %v", me)
	}
	if q := me["quota"].(map[string]any); q["limit"] != float64(3) || q["left"] == nil {
		t.Errorf("quota: %v", q)
	}
	if tk := me["token"].(map[string]any); tk["name"] != "diary" {
		t.Errorf("token: %v", tk)
	}

	rec = e.do("GET", "/api/v1/summaries", nil, bearer(tok))
	var list struct {
		Summaries []apiSummaryItem `json:"summaries"`
		Next      *string          `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Summaries) != 1 || list.Summaries[0].ID != "pub1" {
		t.Errorf("list: %s %v", rec.Body, err)
	}

	// zatsu off by default: no zatsu fields
	rec = e.do("GET", "/api/v1/summaries/pub1", nil, bearer(tok))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "雑な文") {
		t.Errorf("detail zatsu off: %d %s", rec.Code, rec.Body)
	}
	if err := e.st.SetSettingsJSON(e.ctx, dave.ID, `{"zatsu":true}`); err != nil {
		t.Fatal(err)
	}
	rec = e.do("GET", "/api/v1/summaries/pub1", nil, bearer(tok))
	var doc exportDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || doc.ID != "pub1" || doc.Zatsu != "雑な文" || len(doc.ZatsuShorts) != 1 {
		t.Errorf("detail zatsu on: %s %v", rec.Body, err)
	}

	// other's id and a nonexistent id answer the same 404
	other := e.do("GET", "/api/v1/summaries/pub2", nil, bearer(tok))
	none := e.do("GET", "/api/v1/summaries/nope", nil, bearer(tok))
	if other.Code != 404 || none.Code != 404 || other.Body.String() != none.Body.String() {
		t.Errorf("404s differ: %d %s / %d %s", other.Code, other.Body, none.Code, none.Body)
	}
}

func TestAPIAuthFailures(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	tok := issueViaPage(t, e, dc, "diary")

	bodies := map[string]string{}
	for name, hdr := range map[string]map[string]string{
		"none":    nil,
		"garbage": bearer("fds_nope"),
		"query":   nil,
	} {
		path := "/api/v1/me"
		if name == "query" {
			path += "?token=" + tok
		}
		rec := e.do("GET", path, nil, hdr)
		if rec.Code != 401 {
			t.Errorf("%s: %d", name, rec.Code)
		}
		bodies[name] = rec.Body.String()
	}
	// expired and revoked answer the same as unknown
	sum := sha256.Sum256([]byte(tok))
	row, err := e.st.APITokenByHash(e.ctx, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE api_tokens SET expires_ms=1 WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	rec := e.do("GET", "/api/v1/me", nil, bearer(tok))
	if rec.Code != 401 || rec.Body.String() != bodies["garbage"] {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
	if _, err := e.st.DB.Exec(`UPDATE api_tokens SET expires_ms=NULL WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.st.RevokeAPIToken(e.ctx, dave.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	rec = e.do("GET", "/api/v1/me", nil, bearer(tok))
	if rec.Code != 401 || rec.Body.String() != bodies["garbage"] {
		t.Errorf("revoked: %d %s", rec.Code, rec.Body)
	}
	if bodies["none"] != bodies["garbage"] || bodies["query"] != bodies["garbage"] {
		t.Errorf("401 bodies differ: %v", bodies)
	}
	// unknown path and wrong method are JSON too
	if rec := e.do("GET", "/api/v1/nope", nil, bearer(tok)); rec.Code != 404 ||
		!strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("unknown path: %d", rec.Code)
	}
	if rec := e.do("POST", "/api/v1/me", url.Values{}, bearer(tok)); rec.Code != 405 {
		t.Errorf("wrong method: %d", rec.Code)
	}
	if rec := e.do("OPTIONS", "/api/v1/me", nil, nil); rec.Code != 405 {
		t.Errorf("options: %d", rec.Code)
	}
}

func TestAPISummaryStates(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	tok := issueViaPage(t, e, dc, "diary")
	e.finishedRun("r1", dave.ID, "pub1", pipeline.Result{Headline: "h"})
	// result deleted by retention: 410 to the owner
	if _, err := e.st.DB.Exec(`UPDATE runs SET state='done', finished_ms=created_ms, result_json=NULL WHERE id='r1'`); err != nil {
		t.Fatal(err)
	}
	if rec := e.do("GET", "/api/v1/summaries/pub1", nil, bearer(tok)); rec.Code != 410 {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
	// unfinished: 409 with the state
	if err := e.st.CreateRun(e.ctx, store.Run{ID: "r2", AccountID: dave.ID, OwnerKey: dave.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE runs SET public_id='pub2' WHERE id='r2'`); err != nil {
		t.Fatal(err)
	}
	rec := e.do("GET", "/api/v1/summaries/pub2", nil, bearer(tok))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"state":"queued"`) {
		t.Errorf("not ready: %d %s", rec.Code, rec.Body)
	}
}

func TestAPIRateLimitAndFreeze(t *testing.T) {
	e := newWebEnv(t, nil)
	_, dc := e.login("dave")
	tok := issueViaPage(t, e, dc, "diary")
	e.s.api.read = newRateBucket(2)
	for i := 0; i < 2; i++ {
		if rec := e.do("GET", "/api/v1/me", nil, bearer(tok)); rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	rec := e.do("GET", "/api/v1/me", nil, bearer(tok))
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("rate limited: %d %v", rec.Code, rec.Header())
	}
	// freeze: GET passes, last_used does not move, issuing is refused
	e.s.api.read = newRateBucket(60)
	sum := sha256.Sum256([]byte(tok))
	row, _ := e.st.APITokenByHash(e.ctx, hex.EncodeToString(sum[:]))
	if _, err := e.st.DB.Exec(`UPDATE api_tokens SET last_used_ms=NULL WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetMaintenance(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if rec := e.do("GET", "/api/v1/me", nil, bearer(tok)); rec.Code != 200 {
		t.Errorf("frozen GET: %d", rec.Code)
	}
	row, _ = e.st.APITokenByHash(e.ctx, hex.EncodeToString(sum[:]))
	if row.LastUsedMs.Valid {
		t.Error("last_used updated while frozen")
	}
	page := e.do("GET", "/tokens", nil, nil, dc)
	m := reCSRF.FindStringSubmatch(page.Body.String())
	if rec := e.do("POST", "/tokens", url.Values{"csrf": {m[1]}, "name": {"x"}, "days": {"30"}}, nil, dc); rec.Code != 503 {
		t.Errorf("frozen issue: %d", rec.Code)
	}
}

func TestAPITokenIssueLimit(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	for i := 0; i < store.MaxAPITokens; i++ {
		if _, err := e.st.CreateAPIToken(e.ctx, dave.ID, "t", strings.Repeat("a", 63)+string(rune('a'+i)), "fds_ab12", "read", 0); err != nil {
			t.Fatal(err)
		}
	}
	page := e.do("GET", "/tokens", nil, nil, dc)
	m := reCSRF.FindStringSubmatch(page.Body.String())
	rec := e.do("POST", "/tokens", url.Values{"csrf": {m[1]}, "name": {"over"}, "days": {"30"}}, nil, dc)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "上限") {
		t.Errorf("issue over limit: %d %s", rec.Code, rec.Body)
	}
	// no login, no page; a token cannot issue tokens
	if rec := e.do("GET", "/tokens", nil, nil); rec.Code != 303 {
		t.Errorf("anonymous tokens page: %d", rec.Code)
	}
}
