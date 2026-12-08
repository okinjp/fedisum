package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// VerdictKind is what a 429 (or an auth error) means for the provider.
type VerdictKind int

const (
	// VerdictUnknown: nothing says how long to wait; back off exponentially.
	VerdictUnknown VerdictKind = iota
	// VerdictUntil: the response says when the limit clears (Until).
	VerdictUntil
	// VerdictDisabled: retrying will not help (bad key, a limit of 0 for this
	// model): stop for a day and log it.
	VerdictDisabled
)

func (k VerdictKind) String() string {
	switch k {
	case VerdictUntil:
		return "until"
	case VerdictDisabled:
		return "disabled"
	}
	return "unknown"
}

// Verdict is a parsed rate-limit response.
type Verdict struct {
	Kind   VerdictKind
	Until  time.Time // VerdictUntil only
	Reason string    // short, for logs (never contains response bodies or keys)
}

// RateLimitParser reads a provider's 429 response. Each provider family
// words its limits differently; the parser for a provider is chosen by
// ProviderConfig.RateLimit (or from its base_url), and more can be added
// with RegisterRateLimitParser.
type RateLimitParser interface {
	Parse429(now time.Time, h http.Header, body []byte) Verdict
}

var parsers = map[string]RateLimitParser{
	"openai":  OpenAIParser{},
	"gemini":  GeminiParser{},
	"mistral": MistralParser{},
}

// RegisterRateLimitParser adds (or replaces) a parser usable as
// "ratelimit": name in the provider config. Call it before building the chain.
func RegisterRateLimitParser(name string, p RateLimitParser) { parsers[name] = p }

// parserName resolves "auto"/"" from the base URL's host.
func parserName(cfg ProviderConfig) string {
	if cfg.RateLimit != "" && cfg.RateLimit != "auto" {
		return cfg.RateLimit
	}
	host := ""
	if u, err := url.Parse(cfg.BaseURL); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	switch {
	case host == "generativelanguage.googleapis.com":
		return "gemini"
	case host == "api.mistral.ai":
		return "mistral"
	}
	return "openai"
}

func parserFor(cfg ProviderConfig) RateLimitParser {
	if p, ok := parsers[parserName(cfg)]; ok {
		return p
	}
	return OpenAIParser{}
}

// ValidateConfig checks the rate-limit related settings of a provider.
func ValidateConfig(cfg ProviderConfig) error {
	if cfg.Name == "" || cfg.BaseURL == "" || cfg.Model == "" {
		return fmt.Errorf("provider %q: name, base_url and model are required", cfg.Name)
	}
	if _, ok := parsers[parserName(cfg)]; !ok {
		return fmt.Errorf("provider %s: unknown ratelimit %q (auto, openai, gemini, mistral)", cfg.Name, cfg.RateLimit)
	}
	if cfg.ResetTZ != "" {
		if _, err := time.LoadLocation(cfg.ResetTZ); err != nil {
			return fmt.Errorf("provider %s: reset_tz: %w", cfg.Name, err)
		}
	}
	for _, st := range cfg.Stages {
		if st != StageMap && st != StageReduce {
			return fmt.Errorf("provider %s: unknown stage %q (map, reduce)", cfg.Name, st)
		}
	}
	if !validReasoningEffort(cfg.ReasoningEffort) {
		return fmt.Errorf("provider %s: unknown reasoning_effort %q (auto, off, none, minimal, low, medium, high)", cfg.Name, cfg.ReasoningEffort)
	}
	if cfg.UseWhenWaitOverSec < 0 {
		return fmt.Errorf("provider %s: use_when_wait_over_sec must be >= 0", cfg.Name)
	}
	if cfg.BackoffBaseSec < 0 {
		return fmt.Errorf("provider %s: backoff_base_sec must be >= 0", cfg.Name)
	}
	for k := range cfg.ExtraBody {
		switch k {
		case "model", "messages", "temperature", "max_tokens", "response_format", "reasoning_effort", "stream":
			return fmt.Errorf("provider %s: extra_body must not set %q (fedisum sets it itself)", cfg.Name, k)
		}
	}
	return nil
}

// ---- OpenAI-compatible (generic) ----

// OpenAIParser understands the headers OpenAI-compatible servers send:
// Retry-After (seconds or an HTTP-date), retry-after-ms, and
// x-ratelimit-reset-requests / x-ratelimit-reset-tokens ("1s", "6m0s",
// "120ms" or plain seconds), preferring the reset of a limit whose
// x-ratelimit-remaining-* is 0.
type OpenAIParser struct{}

func (OpenAIParser) Parse429(now time.Time, h http.Header, _ []byte) Verdict {
	if v, ok := headerWait(now, h); ok {
		return v
	}
	return Verdict{Kind: VerdictUnknown, Reason: "429 without retry hints"}
}

// headerWait reads the generic retry headers.
func headerWait(now time.Time, h http.Header) (Verdict, bool) {
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if n, err := strconv.ParseFloat(ra, 64); err == nil && n >= 0 {
			return Verdict{Kind: VerdictUntil, Until: now.Add(time.Duration(n * float64(time.Second))), Reason: "Retry-After " + ra + "s"}, true
		}
		if t, err := http.ParseTime(ra); err == nil {
			return Verdict{Kind: VerdictUntil, Until: t, Reason: "Retry-After " + t.UTC().Format(time.RFC3339)}, true
		}
	}
	if ms, err := strconv.ParseFloat(strings.TrimSpace(h.Get("Retry-After-Ms")), 64); err == nil && ms >= 0 {
		return Verdict{Kind: VerdictUntil, Until: now.Add(time.Duration(ms * float64(time.Millisecond))), Reason: "retry-after-ms"}, true
	}
	var best time.Duration
	found := false
	for _, kind := range []string{"requests", "tokens"} {
		d, ok := parseReset(h.Get("X-Ratelimit-Reset-" + kind))
		if !ok {
			continue
		}
		if h.Get("X-Ratelimit-Remaining-"+kind) == "0" {
			// this is the limit that was hit
			if !found || d > best {
				best, found = d, true
			}
		}
	}
	if !found { // no remaining=0: take the longest reset given
		for _, kind := range []string{"requests", "tokens"} {
			if d, ok := parseReset(h.Get("X-Ratelimit-Reset-" + kind)); ok && (!found || d > best) {
				best, found = d, true
			}
		}
	}
	if found {
		return Verdict{Kind: VerdictUntil, Until: now.Add(best), Reason: "x-ratelimit-reset " + best.String()}, true
	}
	return Verdict{}, false
}

// parseReset reads "6m0s", "1.5s", "120ms" or plain seconds.
func parseReset(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil && n >= 0 {
		return time.Duration(n * float64(time.Second)), true
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return d, true
	}
	return 0, false
}

// ---- Gemini ----

// GeminiParser reads the google.rpc error of the Gemini API. The native
// endpoint returns {"error":{...}}; the OpenAI-compatible one
// (/v1beta/openai) returns the same object inside a one-element array.
//   - QuotaFailure quotaId containing "PerDay" or "Daily": the daily quota
//     is spent; it resets at midnight Pacific time (the RetryInfo delay is
//     ignored then: it only names the per-minute retry).
//   - "PerMinute": wait RetryInfo.retryDelay.
//   - quotaValue "0" or "limit: 0" in the message: the model has no quota on
//     this project (VerdictDisabled).
type GeminiParser struct{}

var pacific = mustLoad("America/Los_Angeles")

func mustLoad(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err) // time/tzdata is embedded, so this cannot fail
	}
	return l
}

type googleError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
	Details []struct {
		Type       string `json:"@type"`
		Violations []struct {
			QuotaMetric string `json:"quotaMetric"`
			QuotaID     string `json:"quotaId"`
			QuotaValue  string `json:"quotaValue"`
		} `json:"violations"`
		RetryDelay string `json:"retryDelay"`
	} `json:"details"`
}

func parseGoogleError(body []byte) (*googleError, bool) {
	type wrap struct {
		Error *googleError `json:"error"`
	}
	b := strings.TrimSpace(string(body))
	if strings.HasPrefix(b, "[") {
		var arr []wrap
		if json.Unmarshal([]byte(b), &arr) == nil && len(arr) > 0 && arr[0].Error != nil {
			return arr[0].Error, true
		}
		return nil, false
	}
	var w wrap
	if json.Unmarshal([]byte(b), &w) == nil && w.Error != nil {
		return w.Error, true
	}
	return nil, false
}

func (GeminiParser) Parse429(now time.Time, h http.Header, body []byte) Verdict {
	e, ok := parseGoogleError(body)
	if !ok {
		if v, ok := headerWait(now, h); ok {
			return v
		}
		return Verdict{Kind: VerdictUnknown, Reason: "gemini 429 without error object"}
	}
	var daily, minute, zero bool
	var dailyID string
	var delay time.Duration
	hasDelay := false
	for _, d := range e.Details {
		switch {
		case strings.HasSuffix(d.Type, "google.rpc.QuotaFailure"):
			for _, v := range d.Violations {
				if strings.TrimSpace(v.QuotaValue) == "0" {
					zero = true
				}
				switch {
				case strings.Contains(v.QuotaID, "PerDay") || strings.Contains(v.QuotaID, "Daily"):
					daily = true
					dailyID = v.QuotaID
				case strings.Contains(v.QuotaID, "PerMinute"):
					minute = true
				}
			}
		case strings.HasSuffix(d.Type, "google.rpc.RetryInfo"):
			if dd, err := time.ParseDuration(strings.TrimSpace(d.RetryDelay)); err == nil && dd >= 0 {
				delay, hasDelay = dd, true
			}
		}
	}
	if zero || strings.Contains(e.Message, "limit: 0") {
		return Verdict{Kind: VerdictDisabled, Reason: "gemini: limit 0 (model has no quota on this project)"}
	}
	if daily {
		return Verdict{Kind: VerdictUntil, Until: nextReset(now, pacific), Reason: "gemini daily quota " + dailyID + " (resets 00:00 America/Los_Angeles)"}
	}
	if hasDelay {
		r := "gemini retryDelay " + delay.String()
		if minute {
			r = "gemini per-minute quota, retryDelay " + delay.String()
		}
		return Verdict{Kind: VerdictUntil, Until: now.Add(delay), Reason: r}
	}
	if minute {
		return Verdict{Kind: VerdictUntil, Until: now.Add(time.Minute), Reason: "gemini per-minute quota"}
	}
	if v, ok := headerWait(now, h); ok {
		return v
	}
	return Verdict{Kind: VerdictUnknown, Reason: "gemini 429 without quota details"}
}

// ---- Mistral ----

// MistralParser reads Mistral's 429 (docs.mistral.ai error glossary,
// 2026-11): body {"object":"error","type":"rate_limited","code":"1300",...}
// for rate limits, code 3505/3801 for "out of capacity", plus headers
// x-ratelimit-limit-<what>-<window> / x-ratelimit-remaining-<what>-<window>
// (e.g. req-minute, tokens-minute, tokens-month, req-10-second) and
// sometimes Retry-After.
//   - any x-ratelimit-limit-* of 0 (Free mode models capped at 0):
//     VerdictDisabled.
//   - remaining tokens-month 0: the monthly budget is spent and its reset
//     date is not in the response: VerdictDisabled (a day, then retry).
//   - Retry-After: wait that long.
//   - remaining-* 0 for a window of a second..a day: wait that window.
//   - otherwise (capacity codes 3505/3801 included): exponential backoff.
type MistralParser struct{}

func (MistralParser) Parse429(now time.Time, h http.Header, body []byte) Verdict {
	var longest time.Duration
	for name, vals := range h {
		n := strings.ToLower(name)
		if len(vals) == 0 {
			continue
		}
		v := strings.TrimSpace(vals[0])
		if strings.HasPrefix(n, "x-ratelimit-limit-") && v == "0" {
			return Verdict{Kind: VerdictDisabled, Reason: "mistral: " + n + " is 0 (model not available on this plan)"}
		}
		if rest, ok := strings.CutPrefix(n, "x-ratelimit-remaining-"); ok && v == "0" {
			w, ok := mistralWindow(rest)
			if !ok {
				continue
			}
			if w > maxBlock {
				return Verdict{Kind: VerdictDisabled, Reason: "mistral: " + n + " is 0 (reset time unknown)"}
			}
			if w > longest {
				longest = w
			}
		}
	}
	if v, ok := headerWait(now, h); ok {
		return v
	}
	if longest > 0 {
		return Verdict{Kind: VerdictUntil, Until: now.Add(longest), Reason: "mistral: remaining 0 for a " + longest.String() + " window"}
	}
	var e struct {
		Code json.RawMessage `json:"code"`
		Type string          `json:"type"`
	}
	_ = json.Unmarshal(body, &e)
	code := strings.Trim(string(e.Code), `"`)
	if code != "" || e.Type != "" {
		return Verdict{Kind: VerdictUnknown, Reason: "mistral 429 code " + code + " " + e.Type}
	}
	return Verdict{Kind: VerdictUnknown, Reason: "mistral 429 without retry hints"}
}

// mistralWindow reads the window part of a header name such as
// "req-minute", "tokens-10-second", "tokens-5-minute", "tokens-month".
func mistralWindow(rest string) (time.Duration, bool) {
	parts := strings.Split(rest, "-")
	if len(parts) < 2 {
		return 0, false
	}
	unit := parts[len(parts)-1]
	n := 1
	if len(parts) >= 3 {
		if k, err := strconv.Atoi(parts[len(parts)-2]); err == nil && k > 0 {
			n = k
		}
	}
	var d time.Duration
	switch strings.TrimSuffix(unit, "s") {
	case "second":
		d = time.Second
	case "minute":
		d = time.Minute
	case "hour":
		d = time.Hour
	case "day":
		d = 24 * time.Hour
	case "week":
		d = 7 * 24 * time.Hour
	case "month":
		d = 31 * 24 * time.Hour
	default:
		return 0, false
	}
	return time.Duration(n) * d, true
}
