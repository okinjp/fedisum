// Package llm talks to OpenAI-compatible chat completion endpoints (local
// servers such as Ollama / llama.cpp, or hosted free tiers) and enforces
// per-provider budgets so free quotas are never exceeded.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ProviderConfig is one entry of the provider chain.
type ProviderConfig struct {
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"` // e.g. http://127.0.0.1:11434/v1
	Model     string `json:"model"`
	APIKeyEnv string `json:"api_key_env,omitempty"` // env var holding the key; never put keys in config
	Local     bool   `json:"local"`                 // data stays on this host
	// NoTraining is the operator's declaration that this provider does
	// not train on what it is sent. When every provider declares it,
	// /about drops the preventAiLearning caveat (there is no training
	// to refuse). Default false keeps the caveat.
	NoTraining bool `json:"no_training,omitempty"`
	JSONMode   bool `json:"json_mode"` // send response_format json_object

	// RPM / TPM space requests within one process (in memory): after a
	// request of t tokens the next waits 60/RPM s and 60*t/TPM s. 0 = no
	// spacing. Overruns across processes and daily quotas are learned from
	// the provider's 429s (see RateLimitParser); there are no daily
	// counters (rpd / tpd of older configs are ignored).
	RPM int `json:"rpm,omitempty"`
	TPM int `json:"tpm,omitempty"`

	// ResetTZ is the IANA zone whose midnight is the provider's daily
	// quota reset. An unexplained 429's backoff never runs past it.
	// Default UTC; America/Los_Angeles for Gemini.
	ResetTZ string `json:"reset_tz,omitempty"`
	// RateLimit picks how 429 responses are read: auto (default: by
	// base_url host), openai, gemini, mistral.
	RateLimit string `json:"ratelimit,omitempty"`
	// BackoffBaseSec is the first wait after a 429 that says nothing about
	// when to retry; it doubles per consecutive such 429, up to a day and
	// never past the next reset (ResetTZ midnight). Default 60.
	BackoffBaseSec int `json:"backoff_base_sec,omitempty"`

	// Stages limits the provider to some steps: ["map"] serves the per-chunk
	// summaries only and leaves the topic merge (reduce) to the others.
	// Empty = every step.
	Stages []string `json:"stages,omitempty"`
	// UseWhenWaitOverSec makes the provider a fallback that is used only
	// when the requests queued for the LLM would wait longer than this on
	// the earlier unconditional providers (see Chain.Complete). 0 = always
	// usable in chain order.
	UseWhenWaitOverSec int `json:"use_when_wait_over_sec,omitempty"`

	// ReasoningEffort is the reasoning_effort sent with each request:
	// "auto" (or empty, the default) sends the preset for a known host and
	// model (ReasoningPreset: "low" for gpt-oss on Groq) and nothing
	// otherwise; "off" never sends it; any other value (none, minimal, low,
	// medium, high) is sent as written. A server that does not know the
	// parameter may answer 400, so auto sends it only where it is known to
	// be accepted.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// ExtraBody is merged into the request body as written, for the
	// provider-specific switches fedisum has no setting for: pinning a
	// routing provider with zero data retention (OpenRouter / NanoGPT
	// "provider"), turning reasoning off where reasoning_effort does
	// not reach (OpenRouter "reasoning", chat_template_kwargs
	// enable_thinking). The keys fedisum sets itself (model, messages,
	// temperature, max_tokens, response_format, reasoning_effort,
	// stream) are refused by ValidateConfig and always win, so
	// extra_body cannot change what is asked or how the reply is read.
	ExtraBody map[string]any `json:"extra_body,omitempty"`

	MaxInputTokens  int `json:"max_input_tokens,omitempty"` // per request input budget
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	TimeoutSec      int `json:"timeout_sec,omitempty"`
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Request struct {
	Messages        []Message
	EstInputTokens  int
	MaxOutputTokens int
	// NeedOutputTokens skips providers whose max_output_tokens is smaller
	// (a map chunk sized for the head's output limit would be cut off on
	// them). 0 = any.
	NeedOutputTokens int
	// RequireLocal restricts the chain to Local providers (for non-public notes).
	RequireLocal bool
	// Stage is the pipeline step (StageMap, StageReduce); providers whose
	// stages do not include it are skipped. Empty = any provider.
	Stage string
	// Backlog is how many LLM requests are waiting system-wide, this one
	// included (the conditional fallbacks' wait estimate). Only read when
	// the chain has a provider with use_when_wait_over_sec.
	Backlog int
}

// Pipeline steps a provider may be limited to (ProviderConfig.Stages).
const (
	StageMap    = "map"
	StageReduce = "reduce"
)

// serves reports whether the provider takes requests of this stage.
func (p *Provider) serves(stage string) bool {
	if len(p.cfg.Stages) == 0 || stage == "" {
		return true
	}
	for _, s := range p.cfg.Stages {
		if s == stage {
			return true
		}
	}
	return false
}

type Response struct {
	Content  string
	Provider string
	InTok    int
	OutTok   int
	// Took is how long the request took (set by Slot.Send).
	Took time.Duration
}

// ErrBudget means every provider is out of budget right now. Disabled is
// set when every provider that could serve the request is stopped by a
// reply waiting does not fix (401/403, a limit of 0): the operator has to
// act, so the requester is told once that the summary is delayed.
type ErrBudget struct {
	RetryAt  time.Time
	Disabled bool
	// Busy names the providers that could serve the request but are
	// pacing or stopped right now (for the deferral log line).
	Busy []string
}

func (e *ErrBudget) Error() string {
	return "llm: all providers over budget until " + e.RetryAt.Format(time.RFC3339)
}

type Provider struct {
	cfg    ProviderConfig
	apiKey string
	http   *http.Client
	lim    *limiter
	rl     RateLimitParser
	fl     flight // requests in flight (this process)
}

func NewProvider(cfg ProviderConfig, apiKey string) *Provider {
	if cfg.TimeoutSec == 0 {
		cfg.TimeoutSec = 180
	}
	to := time.Duration(cfg.TimeoutSec) * time.Second
	if cfg.MaxInputTokens == 0 {
		cfg.MaxInputTokens = 6000
	}
	if cfg.MaxOutputTokens == 0 {
		cfg.MaxOutputTokens = 1500
	}
	return &Provider{cfg: cfg, apiKey: apiKey, http: &http.Client{Timeout: to}, lim: newLimiter(cfg), rl: parserFor(cfg)}
}

func (p *Provider) Config() ProviderConfig { return p.cfg }

// SetRateLimitParser replaces the parser chosen from the config.
func (p *Provider) SetRateLimitParser(r RateLimitParser) { p.rl = r }

// ErrTruncated: the reply was cut off at max_tokens (finish_reason
// "length"). The map step splits the chunk and tries again.
var ErrTruncated = errors.New("reply truncated")

// Chain tries providers in order.
type Chain struct {
	Providers []*Provider
	Log       *slog.Logger // optional: rate-limit stops are logged here
}

// MaxOutputTokens is the max_output_tokens of the chain's head (only the
// Local providers when requireLocal): see MaxOutputTokensFor.
func (c *Chain) MaxOutputTokens(requireLocal bool) int {
	return c.MaxOutputTokensFor(requireLocal, "")
}

// MaxOutputTokensFor is the max_output_tokens of the head of the providers
// serving stage (Head): map chunks are sized for it. A later provider with a
// smaller output limit is not given chunks it cannot answer
// (Request.NeedOutputTokens) and serves smaller pieces split off them
// instead (ReserveSmaller).
func (c *Chain) MaxOutputTokensFor(requireLocal bool, stage string) int {
	if p := c.Head(requireLocal, stage); p != nil {
		return p.cfg.MaxOutputTokens
	}
	return 0
}

// MaxInputTokens is the input budget of the chain's head: see
// MaxInputTokensFor.
func (c *Chain) MaxInputTokens(requireLocal bool) int {
	return c.MaxInputTokensFor(requireLocal, "")
}

// MaxInputTokensFor is the input budget (InputBudget) of the head of the
// providers serving stage: chunks and the reduce input are sized for it.
// Until 2026-12 this was the smallest budget of all of them, so one small
// provider anywhere in the chain shrank every chunk; now the order of the
// chain says which provider is the main one. A later provider with a
// smaller budget is skipped for requests that do not fit it (Complete) and
// takes pieces split off them instead (ReserveSmaller); one with a larger
// budget simply has room to spare.
func (c *Chain) MaxInputTokensFor(requireLocal bool, stage string) int {
	if p := c.Head(requireLocal, stage); p != nil {
		return p.InputBudget()
	}
	return 0
}

// Head is the provider whose limits size the requests of stage: the first
// one in chain order that serves stage (and is Local, when requireLocal)
// and is not a use_when_wait_over_sec fallback; a fallback only when there
// is nothing else. Fallbacks and later, smaller providers never decide the
// size. nil when no provider serves stage.
func (c *Chain) Head(requireLocal bool, stage string) *Provider {
	var first *Provider
	for _, p := range c.Providers {
		if requireLocal && !p.cfg.Local || !p.serves(stage) {
			continue
		}
		if first == nil {
			first = p
		}
		if p.cfg.UseWhenWaitOverSec == 0 {
			return p
		}
	}
	return first
}

// InputBudget is the most input tokens one request to this provider may
// carry: max_input_tokens, and with a TPM limit also tpm − max_output_tokens,
// so that one request (input + max_tokens, as the TPM spacing counts it)
// fits in one minute's token allowance. For example tpm 8000 with
// max_output_tokens 1500 gives 6500. A TPM smaller than max_output_tokens
// is ignored here (the spacing still applies).
func (p *Provider) InputBudget() int {
	b := p.cfg.MaxInputTokens
	if p.cfg.TPM > 0 {
		if t := p.cfg.TPM - p.cfg.MaxOutputTokens; t > 0 && t < b {
			b = t
		}
	}
	return b
}

// MaxTimeout is the longest request timeout in the chain (timeout_sec,
// default 180 s): how long one LLM call may take.
func (c *Chain) MaxTimeout() time.Duration {
	var m time.Duration
	for _, p := range c.Providers {
		if p.http.Timeout > m {
			m = p.http.Timeout
		}
	}
	return m
}

func (c *Chain) HasLocal() bool {
	for _, p := range c.Providers {
		if p.cfg.Local {
			return true
		}
	}
	return false
}

// HasConditional reports whether some provider has use_when_wait_over_sec
// (the caller then fills Request.Backlog).
func (c *Chain) HasConditional() bool {
	for _, p := range c.Providers {
		if p.cfg.UseWhenWaitOverSec > 0 {
			return true
		}
	}
	return false
}

// Complete sends the request to the first provider in chain order that can
// take it now. Providers that do not serve the stage, need more input than
// their budget, have a smaller max_output_tokens than NeedOutputTokens, or
// are not Local when RequireLocal are skipped. A provider that fails with
// an error other than a stop (429, 401/403, model gone) is skipped for the
// rest of this call and the next one is tried; a stopped one is recorded
// (llm_state) and counts toward the ErrBudget wait.
//
// A provider with use_when_wait_over_sec is a fallback for long queues:
// on reaching it (every earlier provider was busy, stopped or failed) the
// chain estimates how long the queued requests would wait on the earlier
// unconditional providers alone,
//
//	wait = (earliest time one of them is free − now) + Backlog × 60 / (sum of their rpm)
//
// (no rpm on one of them = no queueing term), and uses the fallback only
// when wait exceeds the threshold. Otherwise the request waits for the
// earlier providers (ErrBudget with their time). A fallback with no
// unconditional provider before it is always used.
//
// Complete sends one request at a time; the map step sends several at once
// through Reserve / ReserveSmaller and Slot.Send, which apply the same
// rules.
func (c *Chain) Complete(ctx context.Context, r Request) (*Response, error) {
	failed := map[*Provider]bool{}
	stops := map[*Provider]int{}
	var lastErr error
	for {
		s, err := c.pick(ctx, r, func(p *Provider) bool { return failed[p] }, 0)
		if errors.Is(err, ErrNoProvider) && lastErr != nil {
			return nil, lastErr
		}
		if err != nil {
			return nil, err
		}
		res, err := s.Send(ctx, r.Messages)
		if err == nil {
			return res, nil
		}
		var se *SendError
		if !errors.As(err, &se) {
			return nil, err // the stop could not be recorded
		}
		lastErr = se
		stops[s.p]++
		// a stopped provider is left in: its recorded stop makes pick report
		// it as waiting (the ErrBudget time); twice in one call means the
		// stop did not hold, so it is skipped like a failure
		if !se.Stopped || stops[s.p] > 1 {
			failed[s.p] = true
		}
	}
}

// httpError is a non-2xx reply. verdict is set for the replies that stop
// the provider for a while: 429 (read by the provider's RateLimitParser),
// 401/403 (the key is wrong or lacks access: a day) and 402 (balance or
// quota exhausted: a day). The reply body is
// never kept: provider error texts can echo request content, so logs,
// runs.error and pages get only the status and the classification.
type httpError struct {
	status  int
	verdict *Verdict
}

func (e *httpError) Error() string {
	if e.verdict != nil {
		return fmt.Sprintf("http %d (%s)", e.status, e.verdict.Reason)
	}
	return fmt.Sprintf("http %d", e.status)
}

func (c *Chain) logStop(p *Provider, he *httpError, until, now time.Time) {
	if c.Log == nil {
		return
	}
	args := []any{"provider", p.cfg.Name, "status", he.status, "kind", he.verdict.Kind.String(), "reason", he.verdict.Reason,
		"until", until.UTC().Format(time.RFC3339), "wait", until.Sub(now).Round(time.Second).String()}
	if he.verdict.Kind == VerdictDisabled {
		c.Log.Warn("llm provider stopped for a day (check key, model name, access and balance)", args...)
		return
	}
	c.Log.Info("llm provider rate limited", args...)
}

func (p *Provider) complete(ctx context.Context, msgs []Message, maxOut int) (*Response, error) {
	body := make(map[string]any, len(p.cfg.ExtraBody)+6)
	for k, v := range p.cfg.ExtraBody {
		body[k] = v
	}
	// fedisum's own keys win over extra_body (ValidateConfig refuses
	// them there; this keeps a config that skipped validation honest,
	// including reasoning_effort "off" and json_mode off).
	delete(body, "reasoning_effort")
	delete(body, "response_format")
	delete(body, "stream")
	body["model"] = p.cfg.Model
	body["messages"] = msgs
	body["temperature"] = 0.2
	body["max_tokens"] = maxOut
	if re := p.cfg.EffectiveReasoningEffort(); re != "" {
		body["reasoning_effort"] = re
	}
	if p.cfg.JSONMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(p.cfg.BaseURL, "/")+"/chat/completions", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	res, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
		v := p.rl.Parse429(time.Now(), res.Header, data)
		return nil, &httpError{status: res.StatusCode, verdict: &v}
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		v := Verdict{Kind: VerdictDisabled, Reason: "authentication / permission denied"}
		return nil, &httpError{status: res.StatusCode, verdict: &v}
	case res.StatusCode == http.StatusPaymentRequired:
		// Balance or quota exhausted (a prepaid provider used up, a
		// key's monthly cap, Mistral's free tier ending 2027-01-01):
		// retrying within the day will not refill it, so stop for a
		// day like a bad key and let the next provider take over.
		// Topping up is picked up when the stop passes.
		v := Verdict{Kind: VerdictDisabled, Reason: "payment required (balance / quota exhausted?)"}
		return nil, &httpError{status: res.StatusCode, verdict: &v}
	case modelGone(res.StatusCode, data):
		v := Verdict{Kind: VerdictDisabled, Reason: "model not found (renamed or retired?)"}
		return nil, &httpError{status: res.StatusCode, verdict: &v}
	case res.StatusCode/100 != 2:
		return nil, &httpError{status: res.StatusCode}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, errors.New("reply is not a chat completion")
	}
	if len(out.Choices) == 0 {
		return nil, errors.New("no choices")
	}
	if out.Choices[0].FinishReason == "length" {
		// A cut-off JSON reply only fails later with a confusing parse error.
		return nil, fmt.Errorf("%w at max_tokens=%d (lower chunk_notes or raise max_output_tokens)", ErrTruncated, maxOut)
	}
	return &Response{Content: out.Choices[0].Message.Content, Provider: p.cfg.Name, InTok: out.Usage.Prompt, OutTok: out.Usage.Completion}, nil
}

// modelGone reports a reply saying the model does not exist: a 404 (the
// model, or the whole endpoint, is not there: OpenAI model_not_found,
// Gemini "models/x is not found", Ollama "model 'x' not found"), or a 400
// whose error names an invalid / unknown model (Mistral "Invalid model",
// type invalid_model). Waiting does not fix either, so the provider is
// stopped for a day like a bad key; the next provider takes over and the
// operator sees a warning. Only the classification is kept, never the body.
func modelGone(status int, body []byte) bool {
	switch status {
	case http.StatusNotFound:
		return true
	case http.StatusBadRequest:
		b := strings.ToLower(string(body))
		for _, k := range []string{"invalid_model", "model_not_found", "invalid model", "unknown model", "model not found", "no such model", "does not exist"} {
			if strings.Contains(b, k) {
				return true
			}
		}
	}
	return false
}

// ExtractJSON pulls the first JSON object out of a model reply, tolerating
// code fences and <think> blocks.
func ExtractJSON(s string) (string, error) {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return "", errors.New("no JSON object in reply")
	}
	return s[start : end+1], nil
}
