package llm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
 {"id":"ministral-14b-2512","aliases":["ministral-14b-latest"],"deprecation":null},
 {"id":"old-7b","aliases":[],"deprecation":"2027-03-30T12:00:00Z","deprecation_replacement_model":"ministral-8b-latest"},
 {"id":"models/gemini-x"}]}`))
	}))
	defer srv.Close()
	mk := func(name, base, model string) *Provider {
		return NewProvider(ProviderConfig{Name: name, BaseURL: base, Model: model}, "")
	}
	ctx := context.Background()
	if mi, err := mk("a", srv.URL+"/v1", "ministral-14b-latest").CheckModel(ctx); err != nil || !mi.Listed || mi.Deprecation != "" {
		t.Errorf("alias: %+v %v", mi, err)
	}
	if mi, _ := mk("g", srv.URL+"/v1", "gemini-x").CheckModel(ctx); !mi.Listed {
		t.Error("models/ prefix")
	}
	if _, err := mk("n", srv.URL+"/nolist", "m").CheckModel(ctx); !errors.Is(err, ErrNoModelList) {
		t.Errorf("no list: %v", err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ch := &Chain{Providers: []*Provider{mk("ok", srv.URL+"/v1", "ministral-14b-2512"), mk("old", srv.URL+"/v1", "old-7b"),
		mk("gone", srv.URL+"/v1", "open-mistral-nemo"), mk("nolist", srv.URL+"/x", "m")}}
	ch.CheckModels(ctx, log)
	out := buf.String()
	for _, want := range []string{"provider=old", "retires=2027-03-30T12:00:00Z", "replacement=ministral-8b-latest", "provider=gone", "may have been renamed or retired"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "provider=ok") || strings.Contains(out, "provider=nolist") {
		t.Errorf("unexpected warning:\n%s", out)
	}
}
