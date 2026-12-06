package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
)

// The 雑まとめ side card appears only when the owner turned it on; the
// shape switch (大盛り一杯 / 小鉢三つ) works by query, and share links go
// only to the owner.
func TestZatsuSideCard(t *testing.T) {
	e := newWebEnv(t, nil)
	dave, dc := e.login("dave")
	e.finishedRun("r1", dave.ID, "withz", pipeline.Result{
		Headline:    "H1",
		Zatsu:       "雨が降っている焼きたてのパンがおいしい。",
		ZatsuShorts: []string{"短い一杯目。", "短い二杯目。", "短い三杯目。"},
	})

	// Off by default, even for the owner.
	rec := e.do("GET", "/s/withz", nil, nil, dc)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "雑まとめ") {
		t.Fatalf("off by default: %d, card present = %v", rec.Code, strings.Contains(rec.Body.String(), "雑まとめ"))
	}

	// Turn it on (long shape) through the settings form.
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(dc)
	csrf := e.s.csrfToken(req)
	rec = e.do("POST", "/zatsu-settings", url.Values{"csrf": {csrf}, "zatsu": {"on"}, "mode": {"long"}}, nil, dc)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("settings post: %d", rec.Code)
	}

	rec = e.do("GET", "/s/withz", nil, nil, dc)
	body := rec.Body.String()
	for _, want := range []string{"雑まとめ", "大盛り一杯", "小鉢三つ", "雨が降っている焼きたてのパンがおいしい。", "/share?text=", "visibility=home", "コピー用テキスト"} {
		if !strings.Contains(body, want) {
			t.Errorf("owner long view missing %q", want)
		}
	}
	if strings.Contains(body, "おふざけ") {
		t.Errorf("title still says おふざけ")
	}
	if strings.Contains(body, "短い一杯目") {
		t.Errorf("shorts shown in long mode")
	}

	// Switch to shorts by query.
	rec = e.do("GET", "/s/withz?zatsu=short", nil, nil, dc)
	body = rec.Body.String()
	for _, want := range []string{"短い一杯目。", "短い二杯目。", "短い三杯目。"} {
		if !strings.Contains(body, want) {
			t.Errorf("short view missing %q", want)
		}
	}

	// Summary pages need the owner's login: anonymous viewers get the
	// 401 gate, with neither the card nor the share link.
	rec = e.do("GET", "/s/withz", nil, nil)
	body = rec.Body.String()
	if rec.Code != http.StatusUnauthorized || strings.Contains(body, "雑まとめ") || strings.Contains(body, "/share?text=") {
		t.Errorf("anonymous view: code = %d, card = %v, share = %v", rec.Code, strings.Contains(body, "雑まとめ"), strings.Contains(body, "/share?text="))
	}

	// A summary without 雑まとめ material shows no card even when on.
	e.finishedRun("r2", dave.ID, "noz", pipeline.Result{Headline: "H2"})
	rec = e.do("GET", "/s/noz", nil, nil, dc)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "雑まとめ") {
		t.Errorf("without material: %d, card present = %v", rec.Code, strings.Contains(rec.Body.String(), "雑まとめ"))
	}
}
