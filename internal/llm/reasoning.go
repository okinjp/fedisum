package llm

import (
	"net/url"
	"strings"
)

// Values of ProviderConfig.ReasoningEffort besides the levels.
const (
	ReasoningAuto = "auto" // the preset (ReasoningPreset); the default
	ReasoningOff  = "off"  // never send reasoning_effort
)

// reasoningLevels are the reasoning_effort values that may be written in
// the config and are sent as they are. Not every model takes every level:
// gpt-oss answers 400 to "none".
var reasoningLevels = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true}

// reasoningPresets maps a host known to accept reasoning_effort to the
// rules for its models: the first rule whose pattern the model name
// contains (lowercased) gives the value. Only hosts and models measured
// are listed; a model not matched gets nothing (the host's default).
//
//   - gpt-oss on Groq: the default (medium) spends most of max_tokens on
//     reasoning, and Groq then answers 400 json_validate_failed instead of
//     finish_reason "length"; "low" fixed it (2026-12-06 evaluation). "none"
//     is not accepted by gpt-oss (400), so it is never a preset for it.
//   - qwen on Groq is not listed: Groq's default for it is already none.
var reasoningPresets = map[string][]reasoningRule{
	"api.groq.com": {{model: "gpt-oss", effort: "low"}},
}

type reasoningRule struct {
	model  string // substring of the lowercased model name
	effort string
}

// ReasoningPreset is the reasoning_effort auto sends for this base URL and
// model: a rule of a known host (by base_url host) whose pattern the model
// contains. "" = send nothing. The model name alone is not enough: an
// OpenAI-compatible server that does not know the parameter (a local one
// serving gpt-oss, say) could answer 400.
func ReasoningPreset(baseURL, model string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	m := strings.ToLower(model)
	for _, r := range reasoningPresets[strings.ToLower(u.Hostname())] {
		if strings.Contains(m, r.model) {
			return r.effort
		}
	}
	return ""
}

// EffectiveReasoningEffort is the reasoning_effort sent with each request,
// "" when none is sent (see ReasoningEffort).
func (c ProviderConfig) EffectiveReasoningEffort() string {
	switch c.ReasoningEffort {
	case "", ReasoningAuto:
		return ReasoningPreset(c.BaseURL, c.Model)
	case ReasoningOff:
		return ""
	}
	return c.ReasoningEffort
}

// validReasoningEffort reports whether v may be written as reasoning_effort.
func validReasoningEffort(v string) bool {
	return v == "" || v == ReasoningAuto || v == ReasoningOff || reasoningLevels[v]
}
