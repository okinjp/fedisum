package admin

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

// LLMProvider is one provider: its settings (no key) and its stop.
type LLMProvider struct {
	ProviderState
	Host            string `json:"host"` // of base_url (the path and any query are left out)
	Local           bool   `json:"local"`
	RPM             int    `json:"rpm,omitempty"`
	TPM             int    `json:"tpm,omitempty"`
	UseWhenWaitOver int    `json:"use_when_wait_over_sec,omitempty"`
	Reasoning       string `json:"reasoning_effort,omitempty"`
	ReasoningPreset bool   `json:"reasoning_effort_preset,omitempty"`
	MaxInputTokens  int    `json:"max_input_tokens"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	TimeoutSec      int    `json:"timeout_sec"`
	KeyEnv          string `json:"api_key_env,omitempty"`
	KeySet          *bool  `json:"api_key_set,omitempty"`
	ResetTZ         string `json:"reset_tz,omitempty"`
}

// LLM is fedisum llm.
type LLM struct {
	Providers []LLMProvider       `json:"providers"`
	Order     map[string][]string `json:"order"` // stage -> provider names, in chain order
	// Waiting: unfinished runs deferred for an LLM budget; Backlog: the
	// LLM requests queued (pending map chunks + one reduce per run).
	Waiting int `json:"runs_waiting"`
	Backlog int `json:"requests_queued"`

	e *Env
}

// BuildLLM reads the providers' settings and stops.
func BuildLLM(ctx context.Context, e *Env) (*LLM, error) {
	states, err := e.providerStates(ctx)
	if err != nil {
		return nil, err
	}
	out := &LLM{e: e, Order: map[string][]string{}}
	for i, c := range e.Cfg.Providers {
		p := LLMProvider{ProviderState: states[i], Local: c.Local, RPM: c.RPM, TPM: c.TPM, UseWhenWaitOver: c.UseWhenWaitOverSec,
			MaxInputTokens: c.MaxInputTokens, MaxOutputTokens: c.MaxOutputTokens, TimeoutSec: c.TimeoutSec, KeyEnv: c.APIKeyEnv, ResetTZ: c.ResetTZ}
		if u, err := url.Parse(c.BaseURL); err == nil {
			p.Host = u.Host
		}
		p.Reasoning = c.EffectiveReasoningEffort()
		p.ReasoningPreset = p.Reasoning != "" && (c.ReasoningEffort == "" || c.ReasoningEffort == llm.ReasoningAuto)
		if p.MaxInputTokens == 0 {
			p.MaxInputTokens = 6000
		}
		if p.MaxOutputTokens == 0 {
			p.MaxOutputTokens = 1500
		}
		if p.TimeoutSec == 0 {
			p.TimeoutSec = 180
		}
		if e.Check != nil {
			for _, ev := range e.Check.Env {
				if ev.Name == c.APIKeyEnv {
					set := ev.Set
					p.KeySet = &set
				}
			}
		}
		for _, st := range p.Stages {
			out.Order[st] = append(out.Order[st], c.Name)
		}
		out.Providers = append(out.Providers, p)
	}
	open, err := e.Store.UnfinishedRuns(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range open {
		if apierr.Kind(r.Error) == apierr.KindLLMBudget && r.NextMs > e.nowMs() {
			out.Waiting++
		}
	}
	if out.Backlog, err = e.Store.LLMBacklog(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Text renders the providers.
func (l *LLM) Text(w io.Writer) error {
	fmt.Fprintf(w, "llm providers (chain order; times in %s)\n", l.e.Zone())
	tw := table(w)
	fmt.Fprintln(tw, "name\tmodel\thost\tstages\tlocal\trpm\ttpm\treasoning\tkey\tstate\tuntil\t429s")
	for _, p := range l.Providers {
		key := "-"
		if p.KeyEnv != "" {
			key = p.KeyEnv
			if p.KeySet != nil && !*p.KeySet {
				key += " (unset)"
			}
		}
		re := dash(p.Reasoning)
		if p.ReasoningPreset {
			re += " (auto)"
		}
		state := "ready"
		switch {
		case p.Blocked && p.Disabled:
			state = "disabled"
		case p.Blocked:
			state = "stopped"
		}
		if p.Corrupt {
			state += " (state unreadable)"
		}
		stages := strings.Join(p.Stages, ",")
		if p.UseWhenWaitOver > 0 {
			stages += fmt.Sprintf(" (fallback >%ds)", p.UseWhenWaitOver)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n", p.Name, p.Model, p.Host, stages, p.Local,
			orDash(p.RPM), orDash(p.TPM), re, key, state, fmtT(p.Until), p.Fails)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, st := range []string{llm.StageMap, llm.StageReduce} {
		fmt.Fprintf(w, "%s: %s\n", st, strings.Join(l.Order[st], " → "))
	}
	fmt.Fprintf(w, "runs waiting for an LLM: %d; requests queued: ~%d\n", l.Waiting, l.Backlog)
	fmt.Fprintln(w, "(request counts and 429 / timeout tallies are not stored: the log's \"run llm usage\" lines have them)")
	return nil
}

func orDash(n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprint(n)
}
