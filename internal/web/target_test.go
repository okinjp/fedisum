package web

import (
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The top page offers ホーム / ローカル / ホーム＋ローカル; both is
// shown but cannot be started yet; a local start makes an ltl run over
// the last 24 hours and is remembered as the next initial selection.
func TestTargetSelection(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	body := e.do("GET", "/", nil, nil, c).Body.String()
	for _, want := range []string{"対象:", `href="/?target=htl" class="on"`, "ホーム＋ローカル", "前回以降をまとめる"} {
		if !strings.Contains(body, want) {
			t.Errorf("top lacks %q", want)
		}
	}
	body = e.do("GET", "/?target=ltl", nil, nil, c).Body.String()
	if !strings.Contains(body, `href="/?target=ltl" class="on"`) || !strings.Contains(body, "直近24時間をまとめる") ||
		!strings.Contains(body, `name="target" value="ltl"`) {
		t.Errorf("ltl top: %s", body)
	}
	body = e.do("GET", "/?target=both", nil, nil, c).Body.String()
	if !strings.Contains(body, "2回分使います(まだ準備中です)") || !strings.Contains(body, "disabled>直近24時間をまとめる") {
		t.Errorf("both top: %s", body)
	}
	if rec := e.do("POST", "/run", url.Values{"target": {"both"}}, nil, c); rec.Code != 400 {
		t.Errorf("both start: %d", rec.Code)
	}
	rec := e.do("POST", "/run", url.Values{"target": {"ltl"}}, nil, c)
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
	if !strings.Contains(body, `href="/?target=ltl" class="on"`) {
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
	if !strings.Contains(about, "ローカルタイムラインを選ぶと、フォローしていない同じサーバーの人の公開ノートもまとめ対象になります") {
		t.Error("about lacks the local-timeline line")
	}
}
