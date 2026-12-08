package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func checkEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func fullEnv() map[string]string {
	return map[string]string{
		"FEDISUM_SECRET": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))),
		"KEY":            "x",
		"BOTTOK":         "x",
	}
}

func hasLine(lines []string, substr string) bool {
	for _, l := range lines {
		if strings.Contains(l, substr) {
			return true
		}
	}
	return false
}

const checkBase = `{"base_url":"https://sum.example","allowed_hosts":["misskey.example"],` +
	`"providers":[{"name":"l","base_url":"http://127.0.0.1:11434/v1","model":"m","local":true}]}`

func TestCheckOK(t *testing.T) {
	r := Check(write(t, checkBase), checkEnv(fullEnv()))
	if !r.OK() || len(r.Warnings) != 0 {
		t.Fatalf("errors %v warnings %v", r.Errors, r.Warnings)
	}
	if r.Config == nil || len(r.Providers) != 1 || r.Providers[0].InputBudget != 6000 ||
		r.Providers[0].Config.MaxOutputTokens != 1500 || r.Providers[0].Config.TimeoutSec != 180 {
		t.Errorf("effective provider: %+v", r.Providers)
	}
	if r.MapInput != 6000 || r.MapOutput != 1500 || r.ReduceInput != 6000 || !r.HasLocal {
		t.Errorf("budgets: %+v", r)
	}
	for _, e := range r.Env {
		if !e.Set {
			t.Errorf("env %s reported unset", e.Name)
		}
	}
}

func TestCheckUnknownAndLegacyKeys(t *testing.T) {
	body := `{"base_url":"https://sum.example","runs_per_dayy":3,` +
		`"retention":{"keep_raw_days":3},` +
		`"providers":[{"name":"a","base_url":"https://api.example/v1","model":"m","rpmm":2,"rpd":100,"tpd":200,"api_key_env":"KEY","rpm":2}]}`
	r := Check(write(t, body), checkEnv(fullEnv()))
	if !hasLine(r.Errors, "runs_per_dayy: unknown key") {
		t.Errorf("top-level typo not reported: %v", r.Errors)
	}
	if !hasLine(r.Errors, "providers[0].rpmm: unknown key") {
		t.Errorf("provider typo not reported with path: %v", r.Errors)
	}
	for _, want := range []string{"retention.keep_raw_days", "providers[0].rpd", "providers[0].tpd"} {
		if !hasLine(r.Warnings, want) || hasLine(r.Errors, want) {
			t.Errorf("legacy key %s: errors %v warnings %v", want, r.Errors, r.Warnings)
		}
	}
	// The config still loads (Load tolerates the keys); check is the
	// place that reports them.
	if r.Config == nil {
		t.Error("config should still load for the effective display")
	}
}

func TestCheckDuplicateAndCaseKeys(t *testing.T) {
	body := `{"Base_URL":"https://sum.example","base_url":"https://sum.example","base_url":"https://other.example",` +
		`"providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true}]}`
	r := Check(write(t, body), checkEnv(fullEnv()))
	if !hasLine(r.Warnings, "base_url: key written twice") {
		t.Errorf("duplicate not reported: %v", r.Warnings)
	}
	if !hasLine(r.Warnings, `Base_URL: key differs in case from "base_url"`) {
		t.Errorf("case difference not reported: %v", r.Warnings)
	}
}

func TestCheckEnvMissingIsWarning(t *testing.T) {
	body := `{"base_url":"https://sum.example","providers":[{"name":"a","base_url":"https://api.example/v1","model":"m","api_key_env":"KEY","rpm":2}],` +
		`"bot":{"host":"misskey.example","token_env":"BOTTOK"}}`
	r := Check(write(t, body), checkEnv(nil))
	if !r.OK() {
		t.Fatalf("missing env must not be an error: %v", r.Errors)
	}
	for _, want := range []string{"env FEDISUM_SECRET", "env KEY", "env BOTTOK"} {
		if !hasLine(r.Warnings, want) {
			t.Errorf("%s not warned: %v", want, r.Warnings)
		}
	}
	if r.Config == nil {
		t.Error("effective config must be shown even with no secrets set")
	}
	// A set but malformed secret is an error.
	r = Check(write(t, body), checkEnv(map[string]string{"FEDISUM_SECRET": "not-base64!!"}))
	if r.OK() || !hasLine(r.Errors, "FEDISUM_SECRET must be base64") {
		t.Errorf("malformed secret: errors %v", r.Errors)
	}
}

func TestCheckIneffectiveSettings(t *testing.T) {
	body := `{"base_url":"http://sum.example","include_followers":true,` +
		`"providers":[{"name":"a","base_url":"https://api.example/v1","model":"m","tpm":1000,"max_output_tokens":1500,"max_input_tokens":800,"use_when_wait_over_sec":60}]}`
	r := Check(write(t, body), checkEnv(fullEnv()))
	for _, want := range []string{
		"include_followers is true but no provider is local",
		"tpm 1000 is not above max_output_tokens 1500",
		"effective input budget is only 800 tokens",
		"no api_key_env",
		"use_when_wait_over_sec on the first provider has no effect",
		"base_url \"http://sum.example\" is plain http",
		"allowed_hosts is empty",
	} {
		if !hasLine(r.Warnings, want) {
			t.Errorf("missing warning %q in %v", want, r.Warnings)
		}
	}
	if r.IncludeFollowersEffective {
		t.Error("include_followers must not be effective without a local provider")
	}
}

func TestCheckBadURLsAreErrors(t *testing.T) {
	body := `{"base_url":"sum.example","providers":[{"name":"a","base_url":"api.example/v1","model":"m"}]}`
	r := Check(write(t, body), checkEnv(fullEnv()))
	if !hasLine(r.Errors, "base_url \"sum.example\" must be an http(s) URL") {
		t.Errorf("base_url: %v", r.Errors)
	}
	if !hasLine(r.Errors, "provider a: base_url \"api.example/v1\" must be an http(s) URL") {
		t.Errorf("provider base_url: %v", r.Errors)
	}
}

func TestCheckExampleConfig(t *testing.T) {
	env := fullEnv()
	env["MISTRAL_API_KEY"] = "x"
	env["CF_API_TOKEN"] = "x"
	env["CLOUDFLARE_ACCOUNT_ID"] = "acct123"
	env["GROQ_API_KEY"] = "x"
	env["FEDISUM_BOT_TOKEN"] = "x"
	r := Check(filepath.Join("..", "..", "fedisum.example.json"), checkEnv(env))
	if !r.OK() {
		t.Fatalf("example config errors: %v", r.Errors)
	}
	if len(r.Providers) != 6 { // Mistral 14b / 8b + Groq 3 + cf-gemma (the ${CLOUDFLARE_ACCOUNT_ID} expansion example, gated fallback)
		t.Fatalf("providers: %d", len(r.Providers))
	}
	// The example is the free-tier set (MODEL_ASSIGNMENT_DESIGN.md 2.3,
	// Mistral + Groq) plus the gated cf-gemma: warnings are the empty
	// allowed_hosts and cf-gemma's missing rpm / tpm spacing.
	if len(r.Warnings) != 2 || !hasLine(r.Warnings, "allowed_hosts is empty") || !hasLine(r.Warnings, "provider cf-gemma: no rpm / tpm") {
		t.Errorf("example warnings: %v", r.Warnings)
	}
	// sizes come from the first provider (Mistral), not Groq's 5500
	if r.MapInput != 12000 || r.MapOutput != 3000 || r.MapHead != "mistral-14b" || r.ReduceHead != "mistral-14b" || r.MapParallel != 6 {
		t.Errorf("map head %s %d / %d, reduce head %s, parallel %d", r.MapHead, r.MapInput, r.MapOutput, r.ReduceHead, r.MapParallel)
	}
	// Groq: 120b has max_output_tokens 2500 (reduce replies used 77-92% of
	// 1500 with reasoning_effort low, 2026-12-06), which keeps its input
	// budget at min(5500, 8000-2500) = 5500; 20b / qwen stay at 1500.
	// order and stages: map 14b → 8b → qwen → 20b, reduce 14b → 120b → 8b
	// → qwen (120b reduce only; 20b last as a map helper when others are busy)
	var order []string
	for _, p := range r.Providers {
		order = append(order, p.Config.Name+":"+p.Stages)
	}
	if got := strings.Join(order, " "); got != "mistral-14b:map+reduce groq-120b:reduce mistral-8b:map+reduce groq-qwen:map+reduce groq-20b:map cf-gemma:map+reduce" {
		t.Errorf("example order: %s", got)
	}
	byName := map[string]ProviderCheck{}
	for _, p := range r.Providers {
		byName[p.Config.Name] = p
	}
	for name, want := range map[string][2]int{"groq-120b": {2500, 5500}, "groq-20b": {1500, 5500}, "groq-qwen": {1500, 5500}} {
		p := byName[name]
		if p.Config.MaxOutputTokens != want[0] || p.InputBudget != want[1] {
			t.Errorf("%s: max_output_tokens %d input budget %d, want %d / %d", name, p.Config.MaxOutputTokens, p.InputBudget, want[0], want[1])
		}
	}
	if re := byName["groq-120b"].Config.EffectiveReasoningEffort(); re != "low" {
		t.Errorf("groq-120b reasoning_effort %q, want low (auto)", re)
	}
	if re := byName["groq-qwen"].Config.EffectiveReasoningEffort(); re != "" {
		t.Errorf("groq-qwen reasoning_effort %q, want none sent", re)
	}
	if _, err := os.Stat(filepath.Join("..", "..", "fedisum.example.json")); err != nil {
		t.Fatal(err)
	}
}

// reasoning_effort: an unknown value is a config error; "none" on gpt-oss
// (http 400 from Groq) is warned about.
func TestCheckReasoningEffort(t *testing.T) {
	bad := `{"base_url":"https://sum.example","providers":[{"name":"g","base_url":"https://api.groq.com/openai/v1","model":"openai/gpt-oss-120b","api_key_env":"KEY","tpm":8000,"reasoning_effort":"lo"}]}`
	if r := Check(write(t, bad), checkEnv(fullEnv())); r.OK() || !hasLine(r.Errors, "unknown reasoning_effort") {
		t.Errorf("unknown value: errors %v", r.Errors)
	}
	none := `{"base_url":"https://sum.example","providers":[{"name":"g","base_url":"https://api.groq.com/openai/v1","model":"openai/gpt-oss-120b","api_key_env":"KEY","tpm":8000,"reasoning_effort":"none"}]}`
	if r := Check(write(t, none), checkEnv(fullEnv())); !hasLine(r.Warnings, "reasoning_effort \"none\" is not accepted by gpt-oss") {
		t.Errorf("none on gpt-oss: warnings %v", r.Warnings)
	}
	auto := `{"base_url":"https://sum.example","providers":[{"name":"g","base_url":"https://api.groq.com/openai/v1","model":"openai/gpt-oss-120b","api_key_env":"KEY","tpm":8000}]}`
	r := Check(write(t, auto), checkEnv(fullEnv()))
	if hasLine(r.Warnings, "reasoning_effort") || len(r.Providers) != 1 || r.Providers[0].Config.EffectiveReasoningEffort() != "low" {
		t.Errorf("auto: warnings %v providers %+v", r.Warnings, r.Providers)
	}
}

// check expands base_url ${VAR} like Load, lists the variable among
// the environment variables (value never shown), and treats an unset
// one as a warning, not an error.
func TestCheckBaseURLEnvExpand(t *testing.T) {
	body := `{"base_url":"https://sum.example","allowed_hosts":["misskey.example"],` +
		`"providers":[{"name":"cf-gemma","base_url":"https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/ai/v1","model":"m","api_key_env":"KEY","rpm":2}]}`
	env := fullEnv()
	env["CLOUDFLARE_ACCOUNT_ID"] = "acct123"
	r := Check(write(t, body), checkEnv(env))
	if !r.OK() {
		t.Fatalf("errors %v", r.Errors)
	}
	if got := r.Config.Providers[0].BaseURL; !strings.Contains(got, "/accounts/acct123/") {
		t.Errorf("expanded base_url = %q", got)
	}
	found := false
	for _, e := range r.Env {
		if e.Name == "CLOUDFLARE_ACCOUNT_ID" {
			found = e.Set && strings.Contains(e.Role, "cf-gemma")
		}
	}
	if !found {
		t.Errorf("env list: %+v", r.Env)
	}
	for _, l := range append(r.Errors, r.Warnings...) {
		if strings.Contains(l, "acct123") {
			t.Errorf("expanded value leaked into check output: %q", l)
		}
	}
	// Unset: warning, effective config still shown, placeholder kept.
	r = Check(write(t, body), checkEnv(fullEnv()))
	if !r.OK() || !hasLine(r.Warnings, "env CLOUDFLARE_ACCOUNT_ID") {
		t.Errorf("unset: errors %v warnings %v", r.Errors, r.Warnings)
	}
	if got := r.Config.Providers[0].BaseURL; !strings.Contains(got, "${CLOUDFLARE_ACCOUNT_ID}") {
		t.Errorf("unset placeholder must stay: %q", got)
	}
	// Malformed placeholder is an error even in check.
	bad := strings.Replace(body, "${CLOUDFLARE_ACCOUNT_ID}", "${}", 1)
	r = Check(write(t, bad), checkEnv(env))
	if r.OK() || !hasLine(r.Errors, "malformed") {
		t.Errorf("malformed: errors %v", r.Errors)
	}
}
