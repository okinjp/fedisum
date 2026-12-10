package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t *testing.T, body string) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf in page")
	}
	return m[1]
}

// The daily card offers home / local / both with the slot cost
// explained; choosing both reserves one slot at setting time, a
// full cap refuses the setting and keeps the old mode, and leaving
// both releases the reservation.
func TestDailyTargetSetting(t *testing.T) {
	e := newWebEnv(t, nil) // RunsPerDay 3
	a, c := e.login("dave")
	owner := store.OwnerKey(a.Host, a.RemoteUserID)
	body := e.do("GET", "/", nil, nil, c).Body.String()
	for _, want := range []string{`<select name="daily_target">`, `<option value="htl" selected>ホーム</option>`, `<option value="ltl">ローカル</option>`,
		`<option value="both">ホーム＋ローカル</option>`, "ホーム＋ローカルは設定時から手動1回分を確保します"} {
		if !strings.Contains(body, want) {
			t.Errorf("daily card lacks %q", want)
		}
	}
	// The card keeps only what setting it needs; the rest lives on /about.
	for _, gone := range []string{"読んだかどうかに関わらず", "時間帯の終わりより遅れる", "毎日のまとめは1日の実行回数に数えません"} {
		if strings.Contains(body, gone) {
			t.Errorf("daily card still carries %q", gone)
		}
	}
	csrf := csrfOf(t, body)
	set := func(hour, target string) *http.Response {
		rec := e.do("POST", "/daily", url.Values{"csrf": {csrf}, "hour": {hour}, "daily_target": {target}}, nil, c)
		return rec.Result()
	}
	used := func() int {
		u, _, err := e.st.QuotaUsage(e.ctx, owner, 3)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	// both: reserved at setting time, manual left drops by one
	if rec := set("7", "both"); rec.StatusCode != 303 || rec.Header.Get("Location") != "/" {
		t.Fatalf("set both: %d %s", rec.StatusCode, rec.Header.Get("Location"))
	}
	acc, _ := e.st.GetAccount(e.ctx, a.ID)
	if settingsOf(acc).DailyTarget != store.TargetBoth || !acc.DailyHour.Valid || acc.DailyHour.Int64 != 7 {
		t.Errorf("settings %+v hour %v", settingsOf(acc), acc.DailyHour)
	}
	if used() != 1 {
		t.Errorf("used %d, want 1 (reserve)", used())
	}
	body = e.do("GET", "/", nil, nil, c).Body.String()
	if !strings.Contains(body, `<option value="both" selected>ホーム＋ローカル</option>`) ||
		!strings.Contains(body, "直近24時間で1/3回分使いました") {
		t.Errorf("top after both:\n%s", body)
	}

	// leaving both releases the reservation
	if rec := set("7", "ltl"); rec.StatusCode != 303 {
		t.Fatalf("set ltl: %d", rec.StatusCode)
	}
	if used() != 0 {
		t.Errorf("used after leaving both %d, want 0", used())
	}
	acc, _ = e.st.GetAccount(e.ctx, a.ID)
	if settingsOf(acc).DailyTarget != store.TargetLTL {
		t.Errorf("daily_target %q", settingsOf(acc).DailyTarget)
	}

	// full cap: both is refused with a reason, old mode and hour stay
	for _, id := range []string{"m1", "m2", "m3"} {
		if _, _, err := e.st.CreateRunOnce(e.ctx, store.Run{ID: id, AccountID: a.ID, OwnerKey: owner}, 3); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Advance(e.ctx, id, store.StateDone, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	rec := set("9", "both")
	if rec.StatusCode != 303 || rec.Header.Get("Location") != "/?daily_error=quota" {
		t.Fatalf("set both at cap: %d %s", rec.StatusCode, rec.Header.Get("Location"))
	}
	acc, _ = e.st.GetAccount(e.ctx, a.ID)
	if settingsOf(acc).DailyTarget != store.TargetLTL || acc.DailyHour.Int64 != 7 {
		t.Errorf("refused setting changed mode/hour: %q %v", settingsOf(acc).DailyTarget, acc.DailyHour)
	}
	body = e.do("GET", "/?daily_error=quota", nil, nil, c).Body.String()
	if !strings.Contains(body, "残り回数が無いため、ホーム＋ローカルは選べません") {
		t.Error("no refusal reason on top page")
	}

	// turning daily off releases a held reservation
	if _, err := e.st.DB.Exec(`DELETE FROM run_quota WHERE kind='run'`); err != nil {
		t.Fatal(err)
	}
	if rec := set("7", "both"); rec.StatusCode != 303 || used() != 1 {
		t.Fatalf("set both again: %d used %d", rec.StatusCode, used())
	}
	if rec := set("off", "both"); rec.StatusCode != 303 {
		t.Fatalf("set off: %d", rec.StatusCode)
	}
	if used() != 0 {
		t.Errorf("used after daily off %d, want 0", used())
	}
}
