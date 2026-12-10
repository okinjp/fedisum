package web

import (
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The top page offers ホーム / ローカル / ホーム＋ローカル; both
// starts with a two-slot note (and cannot start with one slot
// left); a local start makes an ltl run over the last 24 hours and
// is remembered as the next initial selection.
func TestTargetSelection(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	body := e.do("GET", "/", nil, nil, c).Body.String()
	for _, want := range []string{`<select name="target">`, `<option value="htl" selected>ホーム（1回分）</option>`, "ホーム＋ローカル", "ホームは前回以降、ローカルとホーム＋ローカルは直近24時間です"} {
		if !strings.Contains(body, want) {
			t.Errorf("top lacks %q", want)
		}
	}
	body = e.do("GET", "/?target=ltl", nil, nil, c).Body.String()
	if !strings.Contains(body, `<option value="ltl" selected>ローカル（1回分）</option>`) {
		t.Errorf("ltl top: %s", body)
	}
	body = e.do("GET", "/?target=both", nil, nil, c).Body.String()
	if !strings.Contains(body, "ホーム＋ローカル（2回分）") ||
		strings.Contains(body, `<option value="both" disabled>`) {
		t.Errorf("both top: %s", body)
	}
	rec := e.do("POST", "/run", url.Values{"target": {"both"}}, nil, c)
	if rec.Code != 303 {
		t.Fatalf("both start: %d %s", rec.Code, rec.Body)
	}
	bothRun, err := e.st.GetRun(e.ctx, strings.TrimPrefix(rec.Header().Get("Location"), "/run/"))
	if err != nil || bothRun.Target != store.TargetBoth {
		t.Fatalf("both run %+v %v", bothRun, err)
	}
	if u, _, _ := e.st.QuotaUsage(e.ctx, store.OwnerKey(a.Host, a.RemoteUserID), 3); u != 2 {
		t.Errorf("used %d, want 2", u)
	}
	if err := e.st.DeleteRun(e.ctx, bothRun.ID); err != nil {
		t.Fatal(err)
	}
	// one slot left: both is disabled in the select with the reason
	// shown, and cannot start
	body = e.do("GET", "/?target=both", nil, nil, c).Body.String()
	if !strings.Contains(body, "直近24時間で2/3回分使いました。ホーム＋ローカルは選べません。") ||
		strings.Contains(body, "あと1回") ||
		!strings.Contains(body, `<option value="both" disabled>ホーム＋ローカル（2回分）</option>`) {
		t.Errorf("both with one slot left: %s", body)
	}
	if rec := e.do("POST", "/run", url.Values{"target": {"both"}}, nil, c); rec.Code != 429 {
		t.Errorf("both start with one slot left: %d", rec.Code)
	}
	// the quota rows stay (deleting a run does not refund); clear
	// them so the local start below has room
	if _, err := e.st.DB.Exec(`DELETE FROM run_quota`); err != nil {
		t.Fatal(err)
	}
	rec = e.do("POST", "/run", url.Values{"target": {"ltl"}}, nil, c)
	if rec.Code != 303 {
		t.Fatalf("ltl start: %d %s", rec.Code, rec.Body)
	}
	run, err := e.st.GetRun(e.ctx, strings.TrimPrefix(rec.Header().Get("Location"), "/run/"))
	if err != nil || run.Target != store.TargetLTL || run.PeriodKind != store.PeriodExplicit {
		t.Fatalf("run %+v %v", run, err)
	}
	if got := run.UntilMs - run.SinceMs; got != (24 * 60 * 60 * 1000) {
		t.Errorf("ltl period %d ms, want 24h", got)
	}
	acc, err := e.st.GetAccount(e.ctx, a.ID)
	if err != nil || settingsOf(acc).LastTarget != store.TargetLTL {
		t.Errorf("last_target %+v %v", acc, err)
	}
	if err := e.st.DeleteRun(e.ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	// the remembered selection is the next visit's initial one
	body = e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(body, `<option value="ltl" selected>ローカル（1回分）</option>`) {
		t.Error("last_target not the initial selection")
	}
}

// A local summary shows its target in the meta list, the mentions as
// outside the target, and a ローカル tag in the recent list; a home
// summary shows no tag. The API carries the target too.
func TestTargetDisplay(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	e.finishedRun("r1", a.ID, "pub1", pipeline.Result{Headline: "local", Target: store.TargetLTL,
		Mentions: []pipeline.NoteRef{{Author: "@carol", Excerpt: "hi"}},
		Sources:  []pipeline.SourceStat{{Key: "ltl", Label: "ローカル", Kind: "ltl", Fetched: 3, Summarized: 2}}})
	e.finishedRun("r2", a.ID, "pub2", pipeline.Result{Headline: "home", Target: store.TargetHTL})
	for _, id := range []string{"r1", "r2"} {
		if err := e.st.Advance(e.ctx, id, store.StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	body := e.do("GET", "/s/pub1", nil, nil, c).Body.String()
	for _, want := range []string{"<dt>対象</dt><dd class=\"left\">ローカルタイムライン</dd>", "あなた宛てのメンション(対象外)"} {
		if !strings.Contains(body, want) {
			t.Errorf("summary lacks %q", want)
		}
	}
	top := e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(top, `<span class="tag">ローカル</span>`) {
		t.Error("recent list lacks the ローカル tag")
	}
	if strings.Count(top, `<span class="tag">`) != 3 { // 手動 x2 + ローカル; the home run adds none
		t.Errorf("unexpected tags on top page")
	}
	about := e.do("GET", "/about", nil, nil, c).Body.String()
	for _, want := range []string{
		"ホームタイムライン、ローカルタイムライン、その両方から選べます",
		"ローカルタイムラインを選ぶと、フォローしていない同じサーバーの人の公開ノートもまとめ対象になります",
		"ホーム＋ローカルは2回分使います",
		"片方の取得に失敗したときは、もう片方だけのまとめとしてお届けします",
		"あなた宛てのメンションは、対象によらずまとめページの別枠に出します",
	} {
		if !strings.Contains(about, want) {
			t.Errorf("about lacks %q", want)
		}
	}
}

// A both summary shows the target label without per-source meta
// notes; a partial one says which side failed in a short body note.
func TestBothDisplay(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	e.finishedRun("r1", a.ID, "pub1", pipeline.Result{Headline: "both", Target: store.TargetBoth,
		Stats: pipeline.Stats{Fetched: 10, Summarized: 8, Deduped: 2},
		Sources: []pipeline.SourceStat{
			{Key: "htl", Label: "ホーム", Kind: "htl", Fetched: 5, Summarized: 5},
			{Key: "ltl", Label: "ローカル", Kind: "ltl", Fetched: 5, Summarized: 5},
		}})
	e.finishedRun("r2", a.ID, "pub2", pipeline.Result{Headline: "partial", Target: store.TargetBoth,
		Stats: pipeline.Stats{Fetched: 3, Summarized: 3, Thinned: 7, AllocatedOut: 7},
		Sources: []pipeline.SourceStat{
			{Key: "htl", Label: "ホーム", Kind: "htl", Fetched: 3, Summarized: 3},
			{Key: "ltl", Label: "ローカル", Kind: "ltl", Failed: true, Error: "403"},
		}})
	for _, id := range []string{"r1", "r2"} {
		if err := e.st.Advance(e.ctx, id, store.StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	body := e.do("GET", "/s/pub1", nil, nil, c).Body.String()
	if !strings.Contains(body, "ホーム＋ローカル") {
		t.Errorf("both summary lacks target label")
	}
	for _, gone := range []string{"重複 2件を除く", "最低保証", "時間で均して"} {
		if strings.Contains(body, gone) {
			t.Errorf("both summary still shows meta note %q", gone)
		}
	}
	body = e.do("GET", "/s/pub2", nil, nil, c).Body.String()
	if !strings.Contains(body, "ローカルの取得に失敗したため、その分は含まれていません。") {
		t.Errorf("partial summary lacks short failure note")
	}
	if strings.Contains(body, "時間で均して") {
		t.Errorf("partial summary still shows thinning note")
	}
	top := e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(top, `<span class="tag">ホーム＋ローカル</span>`) {
		t.Error("recent list lacks the ホーム＋ローカル tag")
	}
}
