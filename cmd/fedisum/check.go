package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// runCheck implements `fedisum check`: validate the config offline
// (no database, no network), print the effective settings after
// defaults, and report errors and warnings. Exit code 1 when there
// are errors, or warnings under -strict.
func runCheck(path string, strict bool, out io.Writer) int {
	r := config.Check(path, os.Getenv)
	fmt.Fprintf(out, "config: %s\n", path)
	if cfg := r.Config; cfg != nil {
		fmt.Fprintf(out, "listen: %s\nbase_url: %s\ndb: %s\napp_name: %s\n",
			cfg.Listen, cfg.BaseURL, cfg.DB, cfg.AppName)
		// check opens no database by design; the database's own version
		// is what `fedisum migrate -dry-run` shows.
		fmt.Fprintf(out, "schema version of this build: %d (the database's: fedisum migrate -dry-run)\n", store.SchemaVersion())
		if len(cfg.AllowedHosts) == 0 {
			fmt.Fprintln(out, "allowed_hosts: (any Misskey server)")
		} else {
			fmt.Fprintf(out, "allowed_hosts: %s\n", strings.Join(cfg.AllowedHosts, ", "))
		}
		fmt.Fprintf(out, "max_notes: %d  max_period_days: %d  runs_per_day: %d  session_days: %d\n",
			cfg.MaxNotes, cfg.MaxPeriodDays, cfg.RunsPerDay, cfg.SessionDays)
		fmt.Fprintf(out, "log_level: %s\n", cfg.LogLevel)
		fmt.Fprintf(out, "group_enabled: %v\n", cfg.IsGroupEnabled())
		if cfg.GroupMaxMembers < 0 {
			fmt.Fprintln(out, "group_max_members: (no cap)")
		} else {
			fmt.Fprintf(out, "group_max_members: %d\n", cfg.GroupMaxMembers)
		}
		fmt.Fprintf(out, "include_home: %v  include_followers: %v (effective: %v)\n",
			*cfg.IncludeHome, cfg.IncludeFollowers, r.IncludeFollowersEffective)
		fmt.Fprintf(out, "retention: result %dd, run meta %dd, excerpt %d chars, max run %dh\n",
			cfg.Retention.ResultDays, cfg.Retention.RunMetaDays, cfg.Retention.ExcerptChars, cfg.Retention.MaxRunHours)
		if cfg.Bot == nil {
			fmt.Fprintln(out, "bot: off")
		} else {
			fmt.Fprintf(out, "bot: %s (poll: %ds, max_mention_age: %s)\n",
				cfg.Bot.Host, cfg.Bot.PollSec, cfg.Bot.MaxMentionAge)
		}

		fmt.Fprintln(out, "\nproviders (in order; the first that can take a request serves it):")
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  name\tmodel\tstages\tlocal\tno_training\trpm\ttpm\tinput budget\tmax output\treasoning\textra_body\tuse_when\ttimeout")
		for _, p := range r.Providers {
			c := p.Config
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%v\t%v\t%s\t%s\t%d\t%d\t%s\t%s\t%s\t%ds\n",
				c.Name, c.Model, p.Stages, c.Local, c.NoTraining, orDash(c.RPM), orDash(c.TPM),
				p.InputBudget, c.MaxOutputTokens, reasoningLabel(c), extraBodyLabel(c), useWhenLabel(c), c.TimeoutSec)
		}
		_ = tw.Flush()
		fmt.Fprintf(out, "sizes (from the first provider of each step): map %s input %d / output %d, reduce %s input %d / output %d\n",
			r.MapHead, r.MapInput, r.MapOutput, r.ReduceHead, r.ReduceInput, r.ReduceOutput)
		fmt.Fprintf(out, "map requests in flight per step: up to %d (parallel: %s; smaller providers take pieces split off the chunks)\n",
			r.MapParallel, autoOr(cfg.Parallel))
		if cfg.ChunkNotes > 0 {
			fmt.Fprintf(out, "chunk_notes: %d notes per map chunk (the token budget above also caps a chunk)\n", cfg.ChunkNotes)
		} else {
			fmt.Fprintf(out, "chunk_notes: auto, %d notes per map chunk (from the map head's max_output_tokens %d; the token budget above also caps a chunk)\n",
				pipeline.AutoChunkNotes(r.MapOutput), r.MapOutput)
		}
		if r.IncludeFollowersEffective {
			fmt.Fprintf(out, "followers-only chunks go to local providers only: first local provider's map input %d / output %d, auto chunk %d notes\n",
				r.LocalMapInput, r.LocalMapOutput, pipeline.AutoChunkNotes(r.LocalMapOutput))
		}

		fmt.Fprintln(out, "\nenvironment (values are never shown):")
		for _, e := range r.Env {
			state := "set"
			if !e.Set {
				state = "NOT SET"
			}
			fmt.Fprintf(out, "  %s: %s (%s)\n", e.Name, state, e.Role)
		}
	}
	for _, e := range r.Errors {
		fmt.Fprintf(out, "error: %s\n", e)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
	switch {
	case len(r.Errors) > 0:
		fmt.Fprintf(out, "check: %d error(s), %d warning(s)\n", len(r.Errors), len(r.Warnings))
		return 1
	case len(r.Warnings) > 0 && strict:
		fmt.Fprintf(out, "check: ok, but %d warning(s) (-strict)\n", len(r.Warnings))
		return 1
	case len(r.Warnings) > 0:
		fmt.Fprintf(out, "check: ok (%d warning(s))\n", len(r.Warnings))
		return 0
	default:
		fmt.Fprintln(out, "check: ok")
		return 0
	}
}

func autoOr(n int) string {
	if n == 0 {
		return "auto"
	}
	return fmt.Sprint(n)
}

func orDash(n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprint(n)
}

// reasoningLabel is the reasoning_effort a provider sends, "-" for none,
// marked when it comes from the preset.
func reasoningLabel(c llm.ProviderConfig) string {
	re := c.EffectiveReasoningEffort()
	switch {
	case re == "":
		return "-"
	case c.ReasoningEffort == "" || c.ReasoningEffort == llm.ReasoningAuto:
		return re + " (auto)"
	}
	return re
}

// extraBodyLabel lists the extra_body keys a provider sends (values are
// not shown), "-" for none, so a provider pinning that was meant to be
// there is visible in the effective configuration.
func extraBodyLabel(c llm.ProviderConfig) string {
	if len(c.ExtraBody) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(c.ExtraBody))
	for k := range c.ExtraBody {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// useWhenLabel is the conditional-fallback gate, "-" for an unconditional
// provider, so a reserve that was meant to be gated is visible.
func useWhenLabel(c llm.ProviderConfig) string {
	if c.UseWhenWaitOverSec <= 0 {
		return "-"
	}
	return fmt.Sprintf(">%ds", c.UseWhenWaitOverSec)
}
