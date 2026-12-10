package web

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

func TestParsePeriodForm(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.Local)
	if d, u, m := parsePeriodForm("", "", 7, now); d != 0 || u != 0 || m != "" {
		t.Errorf("empty: %v %v %q", d, u, m)
	}
	d, u, m := parsePeriodForm("2026-12-05T12:00", "", 7, now)
	if m != "" || d != 3*time.Hour || u != now.UnixMilli() {
		t.Errorf("since only: %v %v %q", d, u, m)
	}
	d, u, m = parsePeriodForm("2026-12-04T00:00", "2026-12-04T06:30", 7, now)
	if m != "" || d != 6*time.Hour+30*time.Minute || u != time.Date(2026, 12, 4, 6, 30, 0, 0, time.Local).UnixMilli() {
		t.Errorf("range: %v %v %q", d, u, m)
	}
	if _, u, m := parsePeriodForm("2026-12-05T12:00", "2026-12-06T00:00", 7, now); m != "" || u != now.UnixMilli() {
		t.Errorf("future end is clamped to now: %v %q", u, m)
	}
	for _, c := range [][2]string{{"", "2026-12-05T12:00"}, {"x", ""}, {"2026-12-05T12:00", "y"},
		{"2026-12-05T12:00", "2026-12-05T12:00"}, {"2026-11-20T00:00", ""}} {
		if _, _, m := parsePeriodForm(c[0], c[1], 7, now); m == "" {
			t.Errorf("%v: accepted", c)
		}
	}
}

// The period form starts an explicit run that leaves "since the last
// summary" alone.
func TestStartRunWithPeriod(t *testing.T) {
	e := newWebEnv(t, nil)
	_, c := e.login("dave")
	since := time.Now().Add(-5 * time.Hour).Format(periodLayout)
	rec := e.do("POST", "/run", url.Values{"since": {since}}, nil, c)
	if rec.Code != 303 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	run, err := e.st.GetRun(e.ctx, strings.TrimPrefix(rec.Header().Get("Location"), "/run/"))
	if err != nil || run.PeriodKind != store.PeriodExplicit {
		t.Fatalf("run: %+v %v", run, err)
	}
	if got := run.UntilMs - run.SinceMs; got < (5*time.Hour-time.Minute).Milliseconds() || got > (5*time.Hour+time.Minute).Milliseconds() {
		t.Errorf("period %d ms", got)
	}
	if rec := e.do("POST", "/run", url.Values{"since": {time.Now().Add(-10 * 24 * time.Hour).Format(periodLayout)}}, nil, c); rec.Code != 400 {
		t.Errorf("over max_period_days: %d", rec.Code)
	}
}

// The top page shows the daily cap, and at the cap when it frees.
func TestQuotaLine(t *testing.T) {
	e := newWebEnv(t, nil) // runs_per_day 3
	a, c := e.login("dave")
	body := e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(body, "直近24時間で0/3回分使いました") {
		t.Errorf("fresh: %s", body)
	}
	// account operations sit in their own card above the summary
	// card, and the counting notes live on /about, not the top page
	if strings.Index(body, "ログアウト") > strings.Index(body, `<select name="target">`) ||
		!strings.Contains(body, "<h2>アカウント</h2>") ||
		!strings.Contains(body, "<h2>前回の続きからまとめる</h2>") ||
		strings.Contains(body, "失敗した回は数えません") {
		t.Errorf("top card split: %s", body)
	}
	for i := 0; i < 3; i++ {
		run, err := pipeline.StartRun(e.ctx, e.st, a, e.s.Limits(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.DeleteRun(e.ctx, run.ID); err != nil { // frees the slot; the quota record stays
			t.Fatal(err)
		}
	}
	body = e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(body, "3/3回分使いました。上限に達しました。次は") || !strings.Contains(body, "disabled") {
		t.Errorf("at cap: %s", body)
	}
}

// The owner can delete a summary; others cannot, and it is gone after.
func TestDeleteSummary(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	_, other := e.login("erin")
	e.finishedRun("r1", a.ID, "pub1", pipeline.Result{Headline: "h"})
	if !strings.Contains(e.do("GET", "/s/pub1", nil, nil, c).Body.String(), "削除予定") || strings.Contains(e.do("GET", "/s/pub1", nil, nil, c).Body.String(), "/delete") {
		t.Error("delivering: page or button")
	}
	if rec := e.do("POST", "/s/pub1/delete", url.Values{"csrf": {e.box.Sign("unregister:sess-dave")}, "confirm": {"1"}}, nil, c); rec.Code != 409 {
		t.Errorf("delete while delivering: %d", rec.Code)
	}
	if err := e.st.Advance(e.ctx, "r1", store.StateDone, nil, 0); err != nil {
		t.Fatal(err)
	}
	body := e.do("GET", "/s/pub1", nil, nil, c).Body.String()
	if !strings.Contains(body, `action="/s/pub1/delete"`) {
		t.Fatalf("owner sees no delete button: %s", body)
	}
	if strings.Contains(e.do("GET", "/s/pub1", nil, nil, other).Body.String(), "/delete") {
		t.Error("other user sees delete button")
	}
	if strings.Contains(e.do("GET", "/s/pub1", nil, nil).Body.String(), "/delete") {
		t.Error("anonymous sees delete button")
	}
	csrf := e.box.Sign("unregister:sess-dave")
	if rec := e.do("POST", "/s/pub1/delete", url.Values{"csrf": {csrf}}, nil, other); rec.Code != 403 && rec.Code != 404 {
		t.Errorf("other with dave's token: %d", rec.Code)
	}
	if rec := e.do("POST", "/s/pub1/delete", url.Values{"csrf": {e.box.Sign("unregister:sess-erin")}}, nil, other); rec.Code != 404 {
		t.Errorf("other: %d", rec.Code)
	}
	if rec := e.do("POST", "/s/pub1/delete", url.Values{}, nil, c); rec.Code != 403 {
		t.Errorf("no csrf: %d", rec.Code)
	}
	if rec := e.do("POST", "/s/pub1/delete", url.Values{"csrf": {csrf}}, nil, c); rec.Code != 400 {
		t.Errorf("no confirm: %d", rec.Code)
	}
	if !strings.Contains(body, `name="confirm"`) || !strings.Contains(body, "実行回数は戻りません") {
		t.Error("delete form lacks the confirmation")
	}
	rec := e.do("POST", "/s/pub1/delete", url.Values{"csrf": {csrf}, "confirm": {"1"}}, nil, c)
	if rec.Code != 303 || rec.Header().Get("Location") != "/?deleted=1" {
		t.Fatalf("delete: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := e.do("GET", "/s/pub1", nil, nil, c); rec.Code != 404 {
		t.Errorf("after delete: %d", rec.Code)
	}
	if !strings.Contains(e.do("GET", "/?deleted=1", nil, nil, c).Body.String(), "まとめを削除しました") {
		t.Error("no deleted notice")
	}
}

// The list of kept summaries marks daily ones apart from hand-started ones.
func TestRecentKindTags(t *testing.T) {
	e := newWebEnv(t, nil)
	a, c := e.login("dave")
	for _, x := range []struct{ id, kind string }{{"m1", store.PeriodSinceLast}, {"d1", store.PeriodDaily}} {
		if err := e.st.CreateRun(e.ctx, store.Run{ID: x.id, AccountID: a.ID, OwnerKey: "k-" + x.id, PeriodKind: x.kind}); err != nil {
			t.Fatal(err)
		}
		rj, _ := json.Marshal(pipeline.Result{Headline: "h-" + x.id})
		if err := e.st.Finish(e.ctx, x.id, "p-"+x.id, "{}", string(rj)); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Advance(e.ctx, x.id, store.StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	body := e.do("GET", "/", nil, nil, c).Body.String()
	if strings.Count(body, `<span class="tag daily">毎日</span>`) != 1 || strings.Count(body, `<span class="tag">手動</span>`) != 1 {
		t.Errorf("tags: %s", body)
	}
	// Each item puts the period link on its own line, with the tags and
	// headline on the line below, so the narrow column does not crowd them.
	if !strings.Contains(body, `</a><br><span class="tag daily">毎日</span>`) ||
		!strings.Contains(body, `</a><br><span class="tag">手動</span>`) {
		t.Errorf("recent item layout: %s", body)
	}
}
