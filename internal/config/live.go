package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
)

// Limits are the settings a running "fedisum serve" picks up again on
// SIGHUP (spec §9 "設定の再読み込み"): the per-run period cap and the
// per-user daily run cap. Everything else in the config needs a restart.
//
// A run's period is fixed when the run is started, so a reload changes only
// runs started after it; runs already queued or in progress keep theirs.
type Limits struct {
	MaxPeriodDays int // max_period_days
	RunsPerDay    int // runs_per_day
}

// ReloadableKeys are the JSON keys Live.Reload applies without a restart.
var ReloadableKeys = []string{"max_period_days", "runs_per_day"}

// Limits returns the reloadable part of c.
func (c *Config) Limits() Limits {
	return Limits{MaxPeriodDays: c.MaxPeriodDays, RunsPerDay: c.RunsPerDay}
}

// Live holds the current Limits for a running process. Readers call Limits
// (one atomic load, safe from any goroutine); Reload swaps in a new value.
// The *Config the process started with is never modified.
type Live struct {
	base *Config // the config the process started with (restart-only keys)
	cur  atomic.Pointer[Limits]
}

// NewLive starts from the config the process loaded.
func NewLive(c *Config) *Live {
	l := &Live{base: c}
	lim := c.Limits()
	l.cur.Store(&lim)
	return l
}

// Limits returns the current limits. Take one snapshot per decision (e.g.
// per run start) rather than reading twice.
func (l *Live) Limits() Limits {
	return *l.cur.Load()
}

// ReloadResult says what a reload did. Keys are names only, never values.
type ReloadResult struct {
	Applied       []string // reloadable keys whose value changed (now in effect)
	RestartNeeded []string // changed keys that are ignored until a restart
	Old, New      Limits
}

// Reload reads path again with Load (defaults + validation). On any error
// the current limits are kept and the error is returned. Otherwise the
// reloadable keys take effect at once; changed keys that need a restart
// (db, listen, base_url, providers, bot, secrets, …) are not applied and
// are listed in RestartNeeded.
func (l *Live) Reload(path string) (ReloadResult, error) {
	nc, err := Load(path)
	if err != nil {
		return ReloadResult{}, err
	}
	old := l.Limits()
	nl := nc.Limits()
	res := ReloadResult{Old: old, New: nl}
	if old.MaxPeriodDays != nl.MaxPeriodDays {
		res.Applied = append(res.Applied, "max_period_days")
	}
	if old.RunsPerDay != nl.RunsPerDay {
		res.Applied = append(res.Applied, "runs_per_day")
	}
	res.RestartNeeded, err = restartKeys(l.base, nc)
	if err != nil {
		return ReloadResult{}, err
	}
	l.cur.Store(&nl)
	return res, nil
}

// ReloadLogged is what the SIGHUP handler runs: Reload, then log the outcome.
// The log carries key names and the new limits only, never other values.
func (l *Live) ReloadLogged(path string, log *slog.Logger) {
	res, err := l.Reload(path)
	if err != nil {
		log.Error("config reload failed; keeping the current settings", "err", err)
		return
	}
	if len(res.RestartNeeded) > 0 {
		log.Warn("config reload: these keys changed but need a restart (not applied)", "keys", res.RestartNeeded)
	}
	log.Info("config reloaded", "applied", res.Applied,
		"max_period_days", res.New.MaxPeriodDays, "runs_per_day", res.New.RunsPerDay)
}

// restartKeys lists the keys that differ between a and b, other than the
// reloadable ones. Top-level objects (retention, web, bot) are compared one
// level down ("bot.poll_sec"); arrays and scalars by the whole value. Both
// configs went through Load, so defaults are filled in on both sides.
// Secrets come from the environment, which a running process does not see
// change; their variable names (bot.token_env, providers[].api_key_env) are
// JSON fields and compared like the rest. The master key is compared too.
func restartKeys(a, b *Config) ([]string, error) {
	ma, err := fields(a)
	if err != nil {
		return nil, err
	}
	mb, err := fields(b)
	if err != nil {
		return nil, err
	}
	var out []string
	for k := range union(ma, mb) {
		if slices.Contains(ReloadableKeys, k) || bytes.Equal(ma[k], mb[k]) {
			continue
		}
		sa, errA := objFields(ma[k])
		sb, errB := objFields(mb[k])
		if errA != nil || errB != nil || sa == nil || sb == nil {
			out = append(out, k)
			continue
		}
		for sk := range union(sa, sb) {
			if !bytes.Equal(sa[sk], sb[sk]) {
				out = append(out, k+"."+sk)
			}
		}
	}
	if !bytes.Equal(a.MasterKey, b.MasterKey) {
		out = append(out, "FEDISUM_SECRET")
	}
	if !slices.EqualFunc(a.PreviousKeys, b.PreviousKeys, bytes.Equal) {
		out = append(out, "FEDISUM_SECRET_PREVIOUS")
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func fields(c *Config) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return m, nil
}

// objFields splits a JSON object; nil (no error) when raw is not an object.
func objFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, nil
	}
	var m map[string]json.RawMessage
	err := json.Unmarshal(raw, &m)
	return m, err
}

func union(a, b map[string]json.RawMessage) map[string]bool {
	u := make(map[string]bool, len(a)+len(b))
	for k := range a {
		u[k] = true
	}
	for k := range b {
		u[k] = true
	}
	return u
}
