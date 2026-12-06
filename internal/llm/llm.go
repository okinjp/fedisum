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
	JSONMode  bool   `json:"json_mode"`             // send response_format json_object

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
}

// ErrBudget means every provider is out of budget right now. Disabled is
// set when every provider that could serve the request is stopped by a
// reply waiting does not fix (401/403, a limit of 0): the operator has to
// act, so the requester is told once that the summary is delayed.
type ErrBudget struct {
	RetryAt  time.Time
	Disabled bool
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

// MaxOutputTokens is the smallest max_output_tokens in the chain (only the
// Local providers when requireLocal), so that a chunk sized for it fits
// whichever provider ends up serving it.
func (c *Chain) MaxOutputTokens(requireLocal bool) int {
	return c.MaxOutputTokensFor(requireLocal, "")
}

// MaxOutputTokensFor is MaxOutputTokens over the providers serving stage.
func (c *Chain) MaxOutputTokensFor(requireLocal bool, stage string) int {
	m := 0
	for _, p := range c.Providers {
		if requireLocal && !p.cfg.Local || !p.serves(stage) {
			continue
		}
		if o := p.cfg.MaxOutputTokens; m == 0 || o < m {
			m = o
		}
	}
	return m
}

// MaxInputTokens is the smallest input budget in the chain, so that a chunk
// built once fits whichever provider ends up serving it. A provider's budget
// is InputBudget.
func (c *Chain) MaxInputTokens(requireLocal bool) int {
	return c.MaxInputTokensFor(requireLocal, "")
}

// MaxInputTokensFor is MaxInputTokens over the providers serving stage.
func (c *Chain) MaxInputTokensFor(requireLocal bool, stage string) int {
	m := 0
	for _, p := range c.Providers {
		if requireLocal && !p.cfg.Local || !p.serves(stage) {
			continue
		}
		if b := p.InputBudget(); m == 0 || b < m {
			m = b
		}
	}
	return m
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
// their budget, or are not Local when RequireLocal are skipped.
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
func (c *Chain) Complete(ctx context.Context, r Request) (*Response, error) {
	var earliest time.Time
	var lastErr error
	allDisabled, stopped := true, 0
	// what the earlier unconditional providers offer (for the estimate)
	var primFree time.Time
	primRPM, primN, primUnpaced := 0, 0, false
	for _, p := range c.Providers {
		if r.RequireLocal && !p.cfg.Local || !p.serves(r.Stage) {
			continue
		}
		if r.EstInputTokens > p.InputBudget() {
			continue
		}
		if t := p.cfg.UseWhenWaitOverSec; t > 0 && primN > 0 {
			now := time.Now()
			wait := time.Duration(0)
			if primFree.After(now) {
				wait = primFree.Sub(now)
			}
			if !primUnpaced && primRPM > 0 {
				wait += time.Duration(float64(r.Backlog) * float64(time.Minute) / float64(primRPM))
			}
			if wait <= time.Duration(t)*time.Second {
				continue // short queue: wait for the earlier providers
			}
			if c.Log != nil {
				c.Log.Debug("llm fallback", "provider", p.cfg.Name, "est_wait", wait.Round(time.Second).String(), "backlog", r.Backlog)
			}
		}
		// note this provider's availability for later fallbacks' estimate
		markPrim := func(free time.Time) {
			if p.cfg.UseWhenWaitOverSec > 0 {
				return
			}
			primN++
			if p.cfg.RPM > 0 {
				primRPM += p.cfg.RPM
			} else {
				primUnpaced = true
			}
			if primFree.IsZero() || free.Before(primFree) {
				primFree = free
			}
		}
		maxOut := r.MaxOutputTokens
		if maxOut == 0 || maxOut > p.cfg.MaxOutputTokens {
			maxOut = p.cfg.MaxOutputTokens
		}
		cost := r.EstInputTokens + maxOut
		ok, at, disabled, err := p.lim.reserve(ctx, time.Now(), cost, c.Log)
		if err != nil {
			return nil, err
		}
		if !ok {
			markPrim(at)
			stopped++
			allDisabled = allDisabled && disabled
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at
			}
			continue
		}
		res, err := p.complete(ctx, r.Messages, maxOut)
		if err != nil {
			var he *httpError
			if errors.As(err, &he) && he.verdict != nil {
				now := time.Now()
				until, perr := p.lim.penalize(ctx, now, *he.verdict)
				if perr != nil {
					return nil, perr
				}
				c.logStop(p, he, until, now)
				markPrim(until)
				stopped++
				allDisabled = allDisabled && he.verdict.Kind == VerdictDisabled
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
			} else {
				markPrim(time.Now())
				allDisabled = false
			}
			lastErr = fmt.Errorf("%s: %w", p.cfg.Name, err)
			continue
		}
		if err := p.lim.succeeded(ctx); err != nil {
			return nil, err
		}
		return res, nil
	}
	if !earliest.IsZero() {
		return nil, &ErrBudget{RetryAt: earliest, Disabled: stopped > 0 && allDisabled}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("llm: no provider can serve this request")
}

// httpError is a non-2xx reply. verdict is set for the replies that stop
// the provider for a while: 429 (read by the provider's RateLimitParser)
// and 401/403 (the key is wrong or lacks access: a day). The reply body is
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
		c.Log.Warn("llm provider stopped for a day (check key, model name and access)", args...)
		return
	}
	c.Log.Info("llm provider rate limited", args...)
}

func (p *Provider) complete(ctx context.Context, msgs []Message, maxOut int) (*Response, error) {
	body := map[string]any{
		"model":       p.cfg.Model,
		"messages":    msgs,
		"temperature": 0.2,
		"max_tokens":  maxOut,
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
