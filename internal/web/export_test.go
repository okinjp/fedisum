package web

import (
	"encoding/json"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func seedSummary(t *testing.T, e *webEnv, accountID string, id string, r pipeline.Result) {
	t.Helper()
	if err := e.st.CreateRun(e.ctx, store.Run{ID: id, AccountID: accountID, OwnerKey: "k-" + id, SinceMs: r.Period.SinceMs, UntilMs: r.Period.UntilMs}); err != nil {
		t.Fatal(err)
	}
	rj, _ := json.Marshal(r)
	if err := e.st.Finish(e.ctx, id, "p-"+id, "{}", string(rj)); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Advance(e.ctx, id, store.StateDone, nil, 0); err != nil {
		t.Fatal(err)
	}
}

func exportResult() pipeline.Result {
	var r pipeline.Result
	r.Period.SinceMs, r.Period.UntilMs = 1764900000000, 1764986400000
	r.Account, r.Headline = "@dave@mi.example", "**新機能**の話題が中心"
	r.Stats.Fetched, r.Stats.Summarized = 10, 8
	r.Topics = []pipeline.Topic{
		{Title: "新機能", Summary: "更新の報告。[罠](https://evil.example)", Importance: 3, Notes: []pipeline.NoteRef{{URL: "https://mi.example/notes/a1", Author: "@u1", Excerpt: "＠all <b>x</b> *y*", Acct: "u1@mi.example", Thread: 2}}},
		{Title: "天気", Summary: "雨", Importance: 1, Notes: []pipeline.NoteRef{{URL: "https://mi.example/notes/a2", Author: "@u2", Excerpt: "注意", CW: true}}},
	}
	r.Notable = []pipeline.Notable{{Note: pipeline.NoteRef{URL: "https://mi.example/notes/a3", Author: "@u3", Excerpt: "必見"}, Reason: "珍しい"}}
	r.Mentions = []pipeline.NoteRef{{URL: "https://mi.example/notes/a4", Author: "@u4", Excerpt: "やあ"}}
	return r
}

// The page links both downloads; ?dl=md and ?dl=json are attachments
// built from what the page shows, escaped, without the mute-matching acct.
func TestSummaryDownload(t *testing.T) {
	e := newWebEnv(t, nil)
	a, _ := e.login("dave")
	seedSummary(t, e, a.ID, "r1", exportResult())

	page := e.do("GET", "/s/p-r1", nil, nil).Body.String()
	for _, want := range []string{`href="/s/p-r1?dl=md"`, `href="/s/p-r1?dl=json"`, `id="t0"`, `href="#t1"`, `href="#notable"`, `href="#mentions"`, `class="card tocsp"`, `class="card tocpc"`, `会話 3件`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}

	w := e.do("GET", "/s/p-r1?dl=md", nil, nil)
	md := w.Body.String()
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") || !strings.Contains(w.Header().Get("Content-Disposition"), `attachment; filename="fedisum-`) {
		t.Fatalf("md: %d %v", w.Code, w.Header())
	}
	for _, want := range []string{"# 不在中のまとめ", "## 目次", "1. 新機能 ●●●○○", "**新機能**の話題", `\[罠\](https://evil.example)`, "[@u1](<https://mi.example/notes/a1>) @all \\<b\\>x\\</b\\> \\*y\\*", "〔CW〕注意", "\\*y\\*(会話 3件)", "## 見逃すと惜しいノート", "## あなた宛てのメンション(1件)"} {
		if !strings.Contains(md, want) {
			t.Errorf("md lacks %q:\n%s", want, md)
		}
	}

	w = e.do("GET", "/s/p-r1?dl=json", nil, nil)
	var d map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil || w.Code != 200 {
		t.Fatalf("json: %d %v", w.Code, err)
	}
	if d["version"] != float64(ExportVersion) || len(d["topics"].([]any)) != 2 || len(d["mentions"].([]any)) != 1 {
		t.Errorf("json: %v", d)
	}
	if !strings.Contains(w.Body.String(), `"conversation": 3`) {
		t.Error("json lacks conversation")
	}
	if strings.Contains(w.Body.String(), "u1@mi.example") || strings.Contains(w.Body.String(), "acct") {
		t.Error("json leaks acct")
	}

	if w := e.do("GET", "/s/p-r1?dl=pdf", nil, nil); w.Code != 400 {
		t.Errorf("unknown format: %d", w.Code)
	}
}

// A private (followers-only) summary needs the owner's login for the
// downloads as for the page.
func TestSummaryDownloadPrivate(t *testing.T) {
	e := newWebEnv(t, nil)
	a, ck := e.login("dave")
	r := exportResult()
	yes := true
	r.Private = &yes
	seedSummary(t, e, a.ID, "r1", r)
	for _, f := range []string{"md", "json"} {
		if w := e.do("GET", "/s/p-r1?dl="+f, nil, nil); w.Code != 401 || strings.Contains(w.Body.String(), "新機能") {
			t.Errorf("%s anonymous: %d", f, w.Code)
		}
		if w := e.do("GET", "/s/p-r1?dl="+f, nil, nil, ck); w.Code != 200 {
			t.Errorf("%s owner: %d", f, w.Code)
		}
	}
}
