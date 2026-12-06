package web

import (
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
)

// The 雑まとめ section appears (folded, labelled as a joke) only on a
// summary whose result carries one.
func TestZatsuSection(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, _ := e.login("dave")
	e.finishedRun("r1", dave.ID, "withz", pipeline.Result{Headline: "H1", Zatsu: "雨が降っている、焼きたてのパン。"})
	rec := e.do("GET", "/s/withz", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("with zatsu: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"雑まとめ(おふざけ)", "おふざけです", "雨が降っている、焼きたてのパン。", "<details"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	e.finishedRun("r2", dave.ID, "noz", pipeline.Result{Headline: "H2"})
	rec = e.do("GET", "/s/noz", nil, nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "雑まとめ") {
		t.Errorf("without zatsu: %d, section present = %v", rec.Code, strings.Contains(rec.Body.String(), "雑まとめ"))
	}
}
