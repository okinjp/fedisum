package web

import (
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A run cancelled for taking too long: /run says it was cancelled and to
// try again, does not reload itself, and leaves notestock to the footer.
func TestRunPageExpired(t *testing.T) {
	e := newWebEnv(t, &config.Config{Retention: config.Retention{MaxRunHours: 48}})
	dave, dc := e.login("dave")
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "r1", AccountID: dave.ID, OwnerKey: "k"})
	_, _ = e.st.DB.Exec(`UPDATE runs SET created_ms=1`)
	if ids, err := e.st.ExpireRuns(e.ctx, 48*time.Hour); err != nil || len(ids) != 1 {
		t.Fatalf("%v %v", ids, err)
	}
	rec := e.do("GET", "/run/r1", nil, nil, dc)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "まとめを取り消しました") || !strings.Contains(body, "2日たっても要約を作れず、取り消しました。もう一度お試しください。") ||
		strings.Contains(body, "notestock") || strings.Contains(body, "refresh") || strings.Contains(body, "expired:") {
		t.Errorf("expired run page:\n%s", body)
	}
	// another failed run does not show it
	_ = e.st.CreateRun(e.ctx, store.Run{ID: "r2", AccountID: dave.ID, OwnerKey: "k2"})
	_, _ = e.st.Fail(e.ctx, "r2", "boom", store.Now(), 1)
	if body := e.do("GET", "/run/r2", nil, nil, dc).Body.String(); strings.Contains(body, "取り消しました") {
		t.Errorf("failed run shows the notice:\n%s", body)
	}
}

func TestExpiredNotice(t *testing.T) {
	for d, want := range map[time.Duration]string{24 * time.Hour: "1日", 0: "1日", 72 * time.Hour: "3日", 6 * time.Hour: "6時間", 30 * time.Hour: "30時間"} {
		if m := expiredNotice(d); !strings.Contains(m, "、"+want+"たっても要約を作れず") {
			t.Errorf("%v: %s", d, m)
		}
	}
}
