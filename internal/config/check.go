package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

// CheckReport is the result of Check: the effective config (when it
// loaded), what is wrong with it, and what is probably not what the
// operator meant. Errors are things serve / work would refuse or that
// cannot work; warnings are settings that load but do not do what they
// look like they do.
type CheckReport struct {
	Path     string
	Config   *Config // nil when the file could not be loaded at all
	Errors   []string
	Warnings []string
	// Env lists the environment variables the config depends on and
	// whether each is set. Values are never recorded.
	Env []EnvStatus
	// Providers is the effective provider chain (defaults applied).
	Providers []ProviderCheck
	// Input / output budgets of the head of each stage (llm.Chain.Head: the
	// first provider serving it that is not a use_when_wait_over_sec
	// fallback): chunks and the reduce input are sized for it. Smaller
	// providers later in the chain take pieces split off the chunks.
	MapInput, MapOutput       int
	ReduceInput, ReduceOutput int
	MapHead, ReduceHead       string
	// LocalMapInput / LocalMapOutput are the same for the first local
	// provider (followers-only chunks); 0 when there is no local provider.
	LocalMapInput, LocalMapOutput int
	// MapParallel is how many map requests one step may keep in flight
	// (llm.Chain.Fanout with the config's parallel).
	MapParallel int
	HasLocal    bool
	// IncludeFollowersEffective: include_followers is set and a local
	// provider exists to honour it.
	IncludeFollowersEffective bool
}

// EnvStatus is one environment variable the config names.
type EnvStatus struct {
	Name string
	Role string // what it is for, e.g. "provider mistral-free api key"
	Set  bool
}

// ProviderCheck is one provider with defaults applied, as the chain
// will run it.
type ProviderCheck struct {
	Config      llm.ProviderConfig // max_input/output_tokens and timeout defaulted
	InputBudget int                // effective per-request input budget
	Stages      string             // "map+reduce", "map" or "reduce"
}

// OK reports whether the config has no errors (warnings may remain).
func (r *CheckReport) OK() bool { return len(r.Errors) == 0 }

// Check validates the config file at path offline: it opens no
// database and makes no network requests (host names are not
// resolved). getenv looks up environment variables (os.Getenv when
// nil); only whether each is set is reported, never its value.
//
// The line between errors and warnings: a missing environment
// variable is a warning, because checking a config before deploying
// it — secrets not yet in place — is the main use; a variable that is
// set but malformed is an error, because that mistake is already
// made. Unknown keys are errors: they are almost always typos, and
// Load silently ignores them, so the setting the operator wrote
// would not take effect. Load itself still tolerates unknown keys so
// that upgrading fedisum never breaks a running config that carries
// a key from a newer (or older) version; check is where they are
// reported.
func Check(path string, getenv func(string) string) *CheckReport {
	if getenv == nil {
		getenv = os.Getenv
	}
	r := &CheckReport{Path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		r.Errors = append(r.Errors, err.Error())
		return r
	}
	r.checkKeys(b)
	cfg, err := load(path, getenv, false)
	if err != nil {
		r.Errors = append(r.Errors, err.Error())
		return r
	}
	r.Config = cfg
	r.checkEnv(getenv)
	r.checkProviders()
	r.checkSettings()
	return r
}

// ---- unknown / legacy / duplicate keys ----

// legacyKeys are keys older configs may still carry that Load accepts
// and ignores. They are warnings, not unknown-key errors. Paths use
// the same shape as the unknown-key report, with [] for array entries.
var legacyKeys = map[string]string{
	"retention.keep_raw_days": "retention.keep_raw_days was removed (intermediate data is deleted when a run ends); the value is ignored",
	"providers[].rpd":         "providers rpd was removed (daily quotas are learned from 429 responses); the value is ignored",
	"providers[].tpd":         "providers tpd was removed (daily quotas are learned from 429 responses); the value is ignored",
	"bot.passive":             "bot.passive was removed (passive mode is gone); the value is ignored",
	"bot.max_following":       "bot.max_following was removed (passive mode is gone); the value is ignored",
	"bot.passive_lang":        "bot.passive_lang was removed (passive mode is gone); the value is ignored",
}

// jsonNode is a parsed JSON value that keeps object key order and
// duplicates, which decoding into a map would lose.
type jsonNode struct {
	kind  byte // '{', '[' or 'v' (scalar)
	pairs []jsonPair
	elems []*jsonNode
}

type jsonPair struct {
	key string
	val *jsonNode
}

func parseJSON(b []byte) (*jsonNode, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	n, err := parseNode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("trailing data after the JSON value")
		}
		return nil, err
	}
	return n, nil
}

func parseNode(dec *json.Decoder) (*jsonNode, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return &jsonNode{kind: 'v'}, nil
	}
	switch d {
	case '{':
		n := &jsonNode{kind: '{'}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := parseNode(dec)
			if err != nil {
				return nil, err
			}
			n.pairs = append(n.pairs, jsonPair{key: kt.(string), val: v})
		}
		_, err := dec.Token() // '}'
		return n, err
	case '[':
		n := &jsonNode{kind: '['}
		for dec.More() {
			v, err := parseNode(dec)
			if err != nil {
				return nil, err
			}
			n.elems = append(n.elems, v)
		}
		_, err := dec.Token() // ']'
		return n, err
	}
	return nil, fmt.Errorf("unexpected %q", string(d))
}

// checkKeys walks the raw JSON against the Config struct's json tags
// (derived by reflection, so the known-key list cannot drift from the
// struct) and reports unknown, legacy and duplicated keys with paths
// like providers[1].rpmm.
func (r *CheckReport) checkKeys(b []byte) {
	root, err := parseJSON(b)
	if err != nil {
		return // Load reports the syntax error
	}
	r.walkKeys(root, reflect.TypeOf(Config{}), "")
}

func (r *CheckReport) walkKeys(n *jsonNode, t reflect.Type, path string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		if n.kind != '[' {
			return // type mismatch: Load reports it
		}
		for i, e := range n.elems {
			r.walkKeys(e, t.Elem(), fmt.Sprintf("%s[%d]", path, i))
		}
	case t.Kind() == reflect.Struct:
		if n.kind != '{' {
			return
		}
		fields := map[string]reflect.Type{} // json name -> field type
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" || name == "" {
				continue
			}
			fields[name] = f.Type
		}
		seen := map[string]bool{}
		for _, p := range n.pairs {
			child := p.key
			if path != "" {
				child = path + "." + p.key
			}
			if seen[p.key] {
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s: key written twice; only the last value takes effect", child))
			}
			seen[p.key] = true
			legacyPath := legacyPathOf(child)
			if msg, ok := legacyKeys[legacyPath]; ok {
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s: %s", child, msg))
				continue
			}
			ft, ok := fields[p.key]
			if !ok {
				// encoding/json also matches keys case-insensitively;
				// such a key works, but is probably not what was meant
				// to be written, so name the canonical spelling.
				matched := ""
				for name, typ := range fields {
					if strings.EqualFold(name, p.key) {
						matched, ft, ok = name, typ, true
						break
					}
				}
				if !ok {
					r.Errors = append(r.Errors, fmt.Sprintf("%s: unknown key (typo? it is ignored when the config loads)", child))
					continue
				}
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s: key differs in case from %q; write it as %q", child, matched, matched))
			}
			r.walkKeys(p.val, ft, child)
		}
	}
}

// legacyPathOf turns providers[1].rpd into providers[].rpd.
func legacyPathOf(path string) string {
	var sb strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '[' {
			sb.WriteString("[]")
			for i < len(path) && path[i] != ']' {
				i++
			}
			continue
		}
		sb.WriteByte(path[i])
	}
	return sb.String()
}

// ---- environment ----

func (r *CheckReport) checkEnv(getenv func(string) string) {
	add := func(name, role string) {
		for i := range r.Env {
			if r.Env[i].Name == name {
				r.Env[i].Role += ", " + role
				return
			}
		}
		set := getenv(name) != ""
		r.Env = append(r.Env, EnvStatus{Name: name, Role: role, Set: set})
		if !set {
			r.Warnings = append(r.Warnings, fmt.Sprintf("env %s (%s) is not set; serve / work will refuse to start until it is", name, role))
		}
	}
	add("FEDISUM_SECRET", "master key")
	if getenv("FEDISUM_SECRET_PREVIOUS") != "" {
		r.Env = append(r.Env, EnvStatus{Name: "FEDISUM_SECRET_PREVIOUS", Role: "retired master keys", Set: true})
	}
	for _, p := range r.Config.Providers {
		if p.APIKeyEnv != "" {
			add(p.APIKeyEnv, "provider "+p.Name+" api key")
		}
	}
	for _, v := range r.Config.baseURLVars {
		add(v.name, "provider "+v.provider+" base_url")
	}
	if b := r.Config.Bot; b != nil {
		add(b.TokenEnv, "bot token")
	}
}

// ---- providers ----

func (r *CheckReport) checkProviders() {
	cfg := r.Config
	for i, p := range cfg.Providers {
		prov := llm.NewProvider(p, "")
		eff := prov.Config()
		stages := "map+reduce"
		if len(p.Stages) > 0 {
			stages = strings.Join(p.Stages, "+")
		}
		pc := ProviderCheck{Config: eff, InputBudget: prov.InputBudget(), Stages: stages}
		r.Providers = append(r.Providers, pc)
		if p.Local {
			r.HasLocal = true
		}
		// Per-provider warnings.
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			// DisplayBaseURL, not BaseURL: the expanded value of a
			// ${VAR} placeholder is never printed.
			r.Errors = append(r.Errors, fmt.Sprintf("provider %s: base_url %q must be an http(s) URL with a host", p.Name, cfg.DisplayBaseURL(i)))
			u = nil
		}
		hosted := !p.Local && (u == nil || !privateHost(u.Hostname(), nil))
		if p.TPM > 0 && p.TPM <= eff.MaxOutputTokens {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: tpm %d is not above max_output_tokens %d, so one request (input + max_tokens) never fits in a minute's allowance; the input budget ignores tpm and the spacing after each request exceeds a minute", p.Name, p.TPM, eff.MaxOutputTokens))
		}
		if pc.InputBudget < 1000 {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: effective input budget is only %d tokens; chunks will be tiny and may fail outright (the map prompt alone needs most of that)", p.Name, pc.InputBudget))
		}
		if hosted && p.RPM == 0 && p.TPM == 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: no rpm / tpm spacing for a hosted provider; requests go as fast as runs arrive and a free quota will answer 429", p.Name))
		}
		if hosted && p.APIKeyEnv == "" {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: no api_key_env; requests are sent without an API key", p.Name))
		}
		if i == 0 && p.UseWhenWaitOverSec > 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: use_when_wait_over_sec on the first provider has no effect (there is no earlier provider to wait for); it is always used first", p.Name))
		}
		if eff.EffectiveReasoningEffort() == "none" && strings.Contains(strings.ToLower(p.Model), "gpt-oss") {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: reasoning_effort \"none\" is not accepted by gpt-oss (http 400); use low, or auto", p.Name))
		}
		if dup := firstDuplicate(p.Stages); dup != "" {
			r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: stages lists %q twice", p.Name, dup))
		}
	}
	r.sizes(cfg)
	for _, w := range cfg.LocalWarnings(nil) {
		r.Warnings = append(r.Warnings, w+" (check does not resolve host names; serve / work resolve and may not warn)")
	}
	r.IncludeFollowersEffective = cfg.IncludeFollowers && r.HasLocal
	if cfg.IncludeFollowers && !r.HasLocal {
		r.Warnings = append(r.Warnings, "include_followers is true but no provider is local, so followers-only notes are never included (the setting has no effect)")
	}
}

// sizes fills the head budgets and the derived parallelism from the chain
// as serve / work will build it.
func (r *CheckReport) sizes(cfg *Config) {
	ch := &llm.Chain{}
	for _, p := range cfg.Providers {
		ch.Providers = append(ch.Providers, llm.NewProvider(p, ""))
	}
	if h := ch.Head(false, llm.StageMap); h != nil {
		r.MapHead, r.MapInput, r.MapOutput = h.Config().Name, h.InputBudget(), h.Config().MaxOutputTokens
		for _, p := range ch.Providers {
			c := p.Config()
			if p == h || (len(c.Stages) > 0 && !slices.Contains(c.Stages, llm.StageMap)) {
				continue
			}
			if p.InputBudget() >= 2*h.InputBudget() {
				r.Warnings = append(r.Warnings, fmt.Sprintf("provider %s: its input budget %d is at least twice that of the map head %s (%d); chunks are sized for the first provider in chain order, so put the larger provider first if it should take most of the work", c.Name, p.InputBudget(), r.MapHead, r.MapInput))
				break
			}
		}
	}
	if h := ch.Head(false, llm.StageReduce); h != nil {
		r.ReduceHead, r.ReduceInput, r.ReduceOutput = h.Config().Name, h.InputBudget(), h.Config().MaxOutputTokens
	}
	if h := ch.Head(true, llm.StageMap); h != nil {
		r.LocalMapInput, r.LocalMapOutput = h.InputBudget(), h.Config().MaxOutputTokens
	}
	r.MapParallel = ch.Fanout(cfg.Parallel)
}

func minPositive(cur, v int) int {
	if cur == 0 || (v > 0 && v < cur) {
		return v
	}
	return cur
}

func firstDuplicate(xs []string) string {
	seen := map[string]bool{}
	for _, x := range xs {
		if seen[x] {
			return x
		}
		seen[x] = true
	}
	return ""
}

// ---- whole-config settings ----

func (r *CheckReport) checkSettings() {
	cfg := r.Config
	if u, err := url.Parse(cfg.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		r.Errors = append(r.Errors, fmt.Sprintf("base_url %q must be an http(s) URL with a host (it is the public URL users and MiAuth return to)", cfg.BaseURL))
	} else if u.Scheme == "http" && !privateHost(u.Hostname(), nil) {
		r.Warnings = append(r.Warnings, fmt.Sprintf("base_url %q is plain http on a public host; logins and summary links will travel unencrypted (put a TLS reverse proxy in front and use its https URL)", cfg.BaseURL))
	}
	if len(cfg.AllowedHosts) == 0 {
		r.Warnings = append(r.Warnings, "allowed_hosts is empty: users of any Misskey server may register (set allowed_hosts to limit it)")
	}
	if dup := firstDuplicate(cfg.AllowedHosts); dup != "" {
		r.Warnings = append(r.Warnings, fmt.Sprintf("allowed_hosts lists %q twice", dup))
	}
	if b := cfg.Bot; b != nil && len(cfg.AllowedHosts) > 0 && !slices.Contains(cfg.AllowedHosts, b.Host) {
		r.Warnings = append(r.Warnings, fmt.Sprintf("bot.host %q is not in allowed_hosts; users of the bot's own server cannot register", b.Host))
	}
	if host, _, err := net.SplitHostPort(cfg.Listen); err == nil && host != "" && !privateHost(host, nil) && host != "0.0.0.0" && host != "::" {
		r.Warnings = append(r.Warnings, fmt.Sprintf("listen %q binds a public address directly; fedisum expects a TLS reverse proxy in front (listen on 127.0.0.1 or 0.0.0.0 in a container)", cfg.Listen))
	}
}
