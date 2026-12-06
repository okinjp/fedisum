package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestReasoningPreset(t *testing.T) {
	const groq = "https://api.groq.com/openai/v1"
	for _, c := range []struct {
		base, model, want string
	}{
		{groq, "openai/gpt-oss-120b", "low"},
		{groq, "openai/gpt-oss-20b", "low"},
		{"https://API.GROQ.COM/openai/v1/", "OpenAI/GPT-OSS-120B", "low"},
		{groq, "qwen/qwen3.8-27b", ""},                              // Groq's default for qwen is already none
		{groq, "llama-3.3-70b-versatile", ""},                       // not a reasoning model
		{"http://127.0.0.1:11434/v1", "gpt-oss:20b", ""},            // a local server may not know the parameter
		{"https://openrouter.ai/api/v1", "openai/gpt-oss-120b", ""}, // host not measured
		{"https://api.mistral.ai/v1", "ministral-14b-latest", ""},
		{"https://api.groq.com.evil.example/v1", "openai/gpt-oss-120b", ""}, // host compared exactly
		{"::bad", "openai/gpt-oss-120b", ""},
	} {
		if got := ReasoningPreset(c.base, c.model); got != c.want {
			t.Errorf("ReasoningPreset(%q, %q) = %q, want %q", c.base, c.model, got, c.want)
		}
	}
	// no preset is "none": gpt-oss answers 400 to it
	for host, rules := range reasoningPresets {
		for _, r := range rules {
			if r.effort == "none" && strings.Contains("gpt-oss", r.model) {
				t.Errorf("%s: preset none for %s", host, r.model)
			}
			if !reasoningLevels[r.effort] {
				t.Errorf("%s: preset %q is not a level", host, r.effort)
			}
		}
	}
}

func TestEffectiveReasoningEffort(t *testing.T) {
	g := ProviderConfig{Name: "g", BaseURL: "https://api.groq.com/openai/v1", Model: "openai/gpt-oss-120b"}
	q := ProviderConfig{Name: "q", BaseURL: "https://api.groq.com/openai/v1", Model: "qwen/qwen3.8-27b"}
	for _, c := range []struct {
		cfg  ProviderConfig
		set  string
		want string
	}{
		{g, "", "low"},
		{g, "auto", "low"},
		{g, "off", ""},
		{g, "medium", "medium"},
		{q, "", ""},
		{q, "none", "none"},
		{q, "off", ""},
	} {
		c.cfg.ReasoningEffort = c.set
		if got := c.cfg.EffectiveReasoningEffort(); got != c.want {
			t.Errorf("%s reasoning_effort %q: got %q, want %q", c.cfg.Model, c.set, got, c.want)
		}
	}
}

func TestValidateReasoningEffort(t *testing.T) {
	base := ProviderConfig{Name: "p", BaseURL: "http://127.0.0.1:1/v1", Model: "m"}
	for _, v := range []string{"", "auto", "off", "none", "minimal", "low", "medium", "high"} {
		c := base
		c.ReasoningEffort = v
		if err := ValidateConfig(c); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"Low", "lo", "false", "0"} {
		c := base
		c.ReasoningEffort = v
		if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "reasoning_effort") {
			t.Errorf("%q: want an error, got %v", v, err)
		}
	}
}

// redirect sends every request to the test server, whatever its host, so
// a provider configured with a real base_url (api.groq.com) is exercised
// without leaving the machine.
type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

// The request body carries reasoning_effort as the config resolves it.
func TestReasoningEffortSent(t *testing.T) {
	var bodies []map[string]any
	var hosts []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("body: %v", err)
		}
		bodies = append(bodies, m)
		hosts = append(hosts, r.Host)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`))
	}))
	defer s.Close()
	su, _ := url.Parse(s.URL)
	const groq = "https://api.groq.com/openai/v1"
	for _, c := range []struct {
		base, model, set string
		want             any // nil = key absent
	}{
		{groq, "openai/gpt-oss-120b", "", "low"},
		{groq, "openai/gpt-oss-20b", "auto", "low"},
		{groq, "openai/gpt-oss-120b", "off", nil},
		{groq, "openai/gpt-oss-120b", "high", "high"},
		{groq, "qwen/qwen3.8-27b", "", nil},
		{s.URL + "/v1", "gpt-oss:20b", "", nil}, // unknown host: nothing by default
		{s.URL + "/v1", "gpt-oss:20b", "low", "low"},
	} {
		bodies, hosts = nil, nil
		p := NewProvider(ProviderConfig{Name: "p", BaseURL: c.base, Model: c.model, ReasoningEffort: c.set, JSONMode: true}, "")
		p.http.Transport = redirect{su}
		if _, err := p.complete(context.Background(), []Message{{Role: "user", Content: "x"}}, 100); err != nil {
			t.Fatalf("%s %q: %v", c.model, c.set, err)
		}
		if len(bodies) != 1 {
			t.Fatalf("%s %q: %d requests", c.model, c.set, len(bodies))
		}
		got, ok := bodies[0]["reasoning_effort"]
		switch {
		case c.want == nil && ok:
			t.Errorf("%s %s %q: sent reasoning_effort %v", c.base, c.model, c.set, got)
		case c.want != nil && got != c.want:
			t.Errorf("%s %s %q: reasoning_effort %v, want %v", c.base, c.model, c.set, got, c.want)
		}
		if hosts[0] != hostOf(c.base) {
			t.Errorf("Host header %s, want %s", hosts[0], hostOf(c.base))
		}
	}
}

func hostOf(base string) string {
	u, _ := url.Parse(base)
	return u.Host
}
