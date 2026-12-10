// Package config loads fedisum.json. Secrets come only from the environment.
package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

type Config struct {
	Listen       string   `json:"listen"`   // ":8080"
	BaseURL      string   `json:"base_url"` // "https://sum.example.org"
	DB           string   `json:"db"`       // "fedisum.db"
	AppName      string   `json:"app_name"` // shown on MiAuth screen
	IconURL      string   `json:"icon_url"`
	AllowedHosts []string `json:"allowed_hosts"` // empty = any Misskey server
	// AllowPrivateHosts lifts the SSRF guard (internal/netguard) so
	// Misskey hosts resolving to non-public addresses can be used.
	// Local development / LAN self-hosting only; default false.
	AllowPrivateHosts bool `json:"allow_private_hosts"`
	MaxNotes          int  `json:"max_notes"`   // default 2000
	ChunkNotes        int  `json:"chunk_notes"` // notes per map chunk; 0 (default) = from max_output_tokens
	// Parallel caps the map requests one step keeps in flight across the
	// providers. 0 (default) = derived from the providers (each paced one
	// adds up to 4, each unpaced / local one 1, at most 6 in all; their
	// rpm / tpm still decide when each request may start); 1 = one request
	// at a time, as before 2026-12.
	Parallel int `json:"parallel,omitempty"`
	// LogLevel is the lowest level written to the log: "debug", "info"
	// (default), "warn" or "error". Debug adds the per-request detail
	// (which provider answered, how long it took, pacing waits) that
	// the default log summarises; it never adds note texts or tokens.
	LogLevel      string `json:"log_level,omitempty"`
	MaxPeriodDays int    `json:"max_period_days"` // default 7
	// GroupMaxMembers caps a group's accounts (one person's
	// accounts linked for a combined summary). 0 (default) = 20,
	// negative = no cap. A group already over the cap keeps
	// working; only new joins stop. Fetch and summary time grow
	// with the member count, so the cap is a brake, not a shape.
	GroupMaxMembers int `json:"group_max_members,omitempty"`
	// GroupEnabled turns the group feature (linking several
	// accounts for a combined summary) on or off for the whole
	// server. Default true: the feature only ever appears as
	// an extra card and target, and the mute permission is
	// asked only on the linking path, so an existing
	// deployment gains nothing silently. false hides the
	// group page, target and instant switching, stops group
	// daily summaries (members' individual ones fire again
	// and the reservation is released), and refuses new group
	// runs; existing groups and their summaries stay readable
	// by their members, so turning it back on restores them.
	GroupEnabled     *bool `json:"group_enabled,omitempty"`
	RunsPerDay       int   `json:"runs_per_day"`      // per account, default 3
	IncludeHome      *bool `json:"include_home"`      // default true (Misskey "home" is public on profiles)
	IncludeFollowers bool  `json:"include_followers"` // honored only with a local provider
	SessionDays      int   `json:"session_days"`      // web login lifetime, default 30
	// Retention: how long results and run records are kept (spec "保持").
	// The 2026-11-27 key keep_raw_days is gone (intermediate data is deleted
	// when a run ends); an old config that still has it is accepted and the
	// value ignored.
	Retention Retention            `json:"retention"`
	Web       Web                  `json:"web"`
	Providers []llm.ProviderConfig `json:"providers"`
	Bot       *BotConfig           `json:"bot,omitempty"`

	// From environment
	MasterKey []byte `json:"-"` // FEDISUM_SECRET, base64, >= 32 bytes
	// PreviousKeys: FEDISUM_SECRET_PREVIOUS (optional, comma-separated
	// base64), keys being rotated out: they still decrypt and verify, but
	// nothing new is sealed or signed with them (spec §22.3).
	PreviousKeys [][]byte `json:"-"`

	// baseURLVars records the ${VAR} placeholders expanded in each
	// provider's base_url (see expandBaseURL), and baseURLRaw the
	// template as written, so check can name the variables and show
	// the unexpanded form instead of a value that might be secret.
	baseURLVars []baseURLVar
	baseURLRaw  map[int]string
}

// baseURLVar is one ${VAR} in a provider's base_url.
type baseURLVar struct {
	provider string
	name     string
}

// IsGroupEnabled is group_enabled with its default (true when
// unset, including hand-built configs).
func (c *Config) IsGroupEnabled() bool {
	return c == nil || c.GroupEnabled == nil || *c.GroupEnabled
}

// SlogLevel is LogLevel as a slog level (info when unset or unknown:
// Load rejects unknown values, this is for hand-built configs).
func (c *Config) SlogLevel() slog.Level {
	switch c.LogLevel {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func Load(path string) (*Config, error) {
	return load(path, os.Getenv, true)
}

// load is Load with the environment lookup and the requirement that the
// secret environment variables are set made explicit. Check (check.go)
// loads with requireEnv=false so it can show the effective config before
// the secrets are in place; a secret that is set but malformed is an
// error either way.
func load(path string, getenv func(string) string, requireEnv bool) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.expandBaseURLs(getenv, requireEnv); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.DB == "" {
		c.DB = "fedisum.db"
	}
	if c.AppName == "" {
		c.AppName = "fedisum"
	}
	if c.MaxNotes == 0 {
		c.MaxNotes = 2000
	}
	if c.MaxPeriodDays == 0 {
		c.MaxPeriodDays = 7
	}
	if c.RunsPerDay == 0 {
		c.RunsPerDay = 3
	}
	if c.GroupMaxMembers == 0 {
		c.GroupMaxMembers = 20
	}
	if c.GroupEnabled == nil {
		t := true
		c.GroupEnabled = &t
	}
	if c.IncludeHome == nil {
		t := true
		c.IncludeHome = &t
	}
	if err := c.Retention.defaults(); err != nil {
		return nil, err
	}
	if err := c.Web.defaults(); err != nil {
		return nil, err
	}
	if c.SessionDays == 0 {
		c.SessionDays = 30
	}
	if c.SessionDays < 0 || c.MaxNotes < 0 || c.MaxPeriodDays < 0 || c.RunsPerDay < 0 || c.ChunkNotes < 0 || c.Parallel < 0 {
		return nil, errors.New("config: numeric settings must not be negative")
	}
	switch c.LogLevel {
	case "":
		c.LogLevel = "info"
	case "debug", "info", "warn", "error":
	default:
		return nil, fmt.Errorf("config: log_level %q must be debug, info, warn or error", c.LogLevel)
	}
	// host names are compared lowercase everywhere
	for i, h := range c.AllowedHosts {
		c.AllowedHosts[i] = strings.ToLower(strings.TrimSpace(h))
	}
	if c.BaseURL == "" {
		return nil, errors.New("config: base_url is required")
	}
	if len(c.Providers) == 0 {
		return nil, errors.New("config: at least one provider is required")
	}
	names := map[string]bool{}
	for _, p := range c.Providers {
		if err := llm.ValidateConfig(p); err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		if names[p.Name] { // the name keys the provider's rate-limit state
			return nil, fmt.Errorf("config: provider name %q used twice", p.Name)
		}
		names[p.Name] = true
	}
	for _, st := range []string{llm.StageMap, llm.StageReduce} {
		ok := false
		for _, p := range c.Providers {
			ok = ok || len(p.Stages) == 0 || slices.Contains(p.Stages, st)
		}
		if !ok {
			return nil, fmt.Errorf("config: no provider serves the %s step (check stages)", st)
		}
	}
	raw := getenv("FEDISUM_SECRET")
	if raw == "" && requireEnv {
		return nil, errors.New("FEDISUM_SECRET is not set (generate with: fedisum genkey)")
	}
	if raw != "" {
		key, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(key) < 32 {
			return nil, errors.New("FEDISUM_SECRET must be base64 of at least 32 bytes")
		}
		c.MasterKey = key
	}
	for _, p := range strings.Split(getenv("FEDISUM_SECRET_PREVIOUS"), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		k, err := base64.StdEncoding.DecodeString(p)
		if err != nil || len(k) < 32 {
			return nil, errors.New("FEDISUM_SECRET_PREVIOUS must be comma-separated base64 keys of at least 32 bytes")
		}
		c.PreviousKeys = append(c.PreviousKeys, k)
	}
	if c.Bot != nil {
		if c.Bot.Host == "" || c.Bot.TokenEnv == "" {
			return nil, errors.New("config: bot.host and bot.token_env are required")
		}
		c.Bot.Token = getenv(c.Bot.TokenEnv)
		if c.Bot.Token == "" && requireEnv {
			return nil, fmt.Errorf("config: env %s is empty", c.Bot.TokenEnv)
		}
		if c.Bot.PollSec == 0 {
			c.Bot.PollSec = 30
		}
		c.Bot.Host = strings.ToLower(strings.TrimSpace(c.Bot.Host))
		if c.Bot.MaxMentionAge == "" {
			c.Bot.MaxMentionAge = "24h"
		}
		d, err := time.ParseDuration(c.Bot.MaxMentionAge)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("config: bot.max_mention_age %q is not a duration like \"24h\"", c.Bot.MaxMentionAge)
		}
		c.Bot.MentionAge = d
	}
	return &c, nil
}

// expandBaseURLs expands ${VAR} placeholders in each provider's
// base_url from the environment, so an account id that belongs in the
// URL path (Cloudflare Workers AI:
// https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/ai/v1)
// can live in the environment file next to the API key instead of in
// the config. Only providers[].base_url is expanded; every other
// string is taken as written, and a base_url without ${ is unchanged.
//
// A placeholder is ${NAME} with NAME a shell-style name
// ([A-Za-z_][A-Za-z0-9_]*); anything else after ${ is an error, so a
// typo cannot silently become part of the URL. A variable that is
// unset or empty is an error when requireEnv (serve / work refuse to
// start rather than call a URL with a hole in it); check loads with
// requireEnv=false and leaves the placeholder in place, reporting the
// variable as unset like the other environment variables.
func (c *Config) expandBaseURLs(getenv func(string) string, requireEnv bool) error {
	for i := range c.Providers {
		p := &c.Providers[i]
		if !strings.Contains(p.BaseURL, "${") {
			continue
		}
		who := p.Name
		if who == "" {
			who = fmt.Sprintf("providers[%d]", i)
		}
		var sb strings.Builder
		rest := p.BaseURL
		for {
			j := strings.Index(rest, "${")
			if j < 0 {
				sb.WriteString(rest)
				break
			}
			sb.WriteString(rest[:j])
			rest = rest[j+2:]
			k := strings.IndexByte(rest, '}')
			if k < 0 || !validEnvName(rest[:k]) {
				return fmt.Errorf("config: provider %s: base_url: malformed ${...} placeholder (want ${NAME})", who)
			}
			name := rest[:k]
			rest = rest[k+1:]
			c.baseURLVars = append(c.baseURLVars, baseURLVar{provider: who, name: name})
			if v := getenv(name); v != "" {
				sb.WriteString(v)
			} else if requireEnv {
				return fmt.Errorf("config: provider %s: base_url: env %s is not set", who, name)
			} else {
				sb.WriteString("${" + name + "}")
			}
		}
		if c.baseURLRaw == nil {
			c.baseURLRaw = map[int]string{}
		}
		c.baseURLRaw[i] = p.BaseURL
		p.BaseURL = sb.String()
	}
	return nil
}

func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '_' || 'A' <= ch && ch <= 'Z' || 'a' <= ch && ch <= 'z' || i > 0 && '0' <= ch && ch <= '9' {
			continue
		}
		return false
	}
	return true
}

// DisplayBaseURL is provider i's base_url as check may print it: the
// template as written when it had ${VAR} placeholders (the expanded
// value is never shown; it could be a secret), the URL itself
// otherwise.
func (c *Config) DisplayBaseURL(i int) string {
	if raw, ok := c.baseURLRaw[i]; ok {
		return raw
	}
	return c.Providers[i].BaseURL
}

// LocalWarnings lists providers marked local whose base_url host is not a
// loopback or private address. "local": true is the operator's claim that
// data stays on this host (followers-only notes may then be summarized);
// fedisum cannot verify it, so it only warns at startup. lookup resolves
// host names (net.LookupIP; nil = no lookup, names other than localhost
// are reported).
func (c *Config) LocalWarnings(lookup func(string) ([]net.IP, error)) []string {
	var out []string
	for _, p := range c.Providers {
		if !p.Local {
			continue
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || u.Hostname() == "" {
			out = append(out, fmt.Sprintf("provider %s: local, but base_url has no host", p.Name))
			continue
		}
		if !privateHost(u.Hostname(), lookup) {
			out = append(out, fmt.Sprintf("provider %s: \"local\": true but %s is not a loopback/private address; followers-only notes may leave this host", p.Name, u.Hostname()))
		}
	}
	return out
}

func privateHost(h string, lookup func(string) ([]net.IP, error)) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ips := []net.IP{net.ParseIP(h)}
	if ips[0] == nil {
		if lookup == nil {
			return false
		}
		var err error
		if ips, err = lookup(h); err != nil || len(ips) == 0 {
			return false
		}
	}
	for _, ip := range ips {
		if !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			return false
		}
	}
	return true
}

// Retention limits how long fedisum keeps what it made (spec "保持").
type Retention struct {
	// ResultDays: a summary (its text, the note URLs and excerpts) is
	// deleted this many days after its run ended; the page then answers 410.
	// Default 7.
	ResultDays int `json:"result_days"`
	// RunMetaDays: the body-less run record (state, period, counts, owner)
	// is deleted this many days after the run ended. Default 30.
	RunMetaDays int `json:"run_meta_days"`
	// ExcerptChars: how many characters of each note's text a result keeps
	// (1-100). Default 40.
	ExcerptChars int `json:"excerpt_chars"`
	// MaxRunHours: a run still unfinished this many hours after it was
	// created (deferred again and again: every LLM stopped, rate limits)
	// is cancelled (no DM; the /run page says so).
	// Default 24.
	MaxRunHours int `json:"max_run_hours"`
}

// MaxExcerptChars caps retention.excerpt_chars.
const MaxExcerptChars = 100

func (r *Retention) defaults() error {
	if r.ResultDays == 0 {
		r.ResultDays = 7
	}
	if r.RunMetaDays == 0 {
		r.RunMetaDays = 30
	}
	if r.ExcerptChars == 0 {
		r.ExcerptChars = 40
	}
	if r.MaxRunHours == 0 {
		r.MaxRunHours = 24
	}
	if r.ResultDays < 0 || r.RunMetaDays < 0 {
		return errors.New("config: retention days must not be negative")
	}
	if r.MaxRunHours < 0 {
		return errors.New("config: retention.max_run_hours must not be negative")
	}
	if r.ExcerptChars < 0 || r.ExcerptChars > MaxExcerptChars {
		return fmt.Errorf("config: retention.excerpt_chars must be 1-%d", MaxExcerptChars)
	}
	if r.RunMetaDays < r.ResultDays {
		return errors.New("config: retention.run_meta_days must not be shorter than retention.result_days")
	}
	return nil
}

// BotConfig enables Bot mode. The bot account's token needs read:account
// and write:notes; it is read from the environment variable named in
// TokenEnv.
type BotConfig struct {
	Host     string `json:"host"`      // the bot account's server
	TokenEnv string `json:"token_env"` // e.g. FEDISUM_BOT_TOKEN
	PollSec  int    `json:"poll_sec"`  // default 30
	// MaxMentionAge: mentions older than this (Go duration, by the
	// mention's createdAt) are skipped, e.g. after a long stop. Default "24h".
	MaxMentionAge string `json:"max_mention_age,omitempty"`

	Token      string        `json:"-"`
	MentionAge time.Duration `json:"-"`
}

// Chain builds the provider chain, reading API keys from the environment.
func (c *Config) Chain() (*llm.Chain, error) {
	ch := &llm.Chain{}
	for _, p := range c.Providers {
		key := ""
		if p.APIKeyEnv != "" {
			key = os.Getenv(p.APIKeyEnv)
			if key == "" {
				return nil, fmt.Errorf("provider %s: env %s is empty", p.Name, p.APIKeyEnv)
			}
		}
		ch.Providers = append(ch.Providers, llm.NewProvider(p, key))
	}
	return ch, nil
}

// Web is what the web pages show besides fedisum itself.
type Web struct {
	// Recommended: the "おすすめのサービス" links in every page's footer.
	// Absent (or null) = DefaultRecommended; [] = no such section.
	Recommended []Link `json:"recommended"`
	// AccessLog: one log line per HTTP request (method, route, status,
	// bytes, time, client IP). Absent = on; false = off. Query strings are
	// never logged (the MiAuth callback carries a session in one) and ids
	// in paths are shortened.
	AccessLog *bool `json:"access_log"`
	// ClientIPHeader names the header holding the client's address when a
	// proxy sits in front (CF-Connecting-IP, X-Real-IP, X-Forwarded-For:
	// its first entry). Empty = the TCP peer's address. Only set it when
	// every request comes through that proxy (the header can be forged).
	ClientIPHeader string `json:"client_ip_header"`
	// SourceURL: the footer's "source" link to this instance's source code
	// (http / https). Empty = no link; set it when the repository is public.
	SourceURL string `json:"source_url"`
	// RelMe: URLs put in every page's <head> as <link rel="me"> (not shown).
	// Misskey / Mastodon mark a profile field linking here as verified when
	// the page links back to the profile, e.g. the bot's
	// "https://misskey.example/@fedisum" (Misskey compares the href with
	// the profile URL exactly). https only, at most MaxRelMe.
	RelMe []string `json:"rel_me"`
	// About: the /about page (linked from every page's footer).
	About About `json:"about"`
}

// About is what the /about page shows besides fedisum's built-in
// explanation.
type About struct {
	// Text: paragraphs replacing the body of the first /about card
	// (the purpose and how to use this instance). Absent (or null) =
	// the built-in one; [] = no explanation. The spec table below it
	// is made from this config (runs_per_day, max_period_days,
	// include_home, retention.result_days, whether every provider is
	// local) and stays either way. Plain text: http(s) URLs become
	// links and a newline inside a paragraph is a line break. At most
	// MaxAboutText characters in all.
	Text []string `json:"text"`
	// Operator: who runs this instance (plain text, at most
	// MaxAboutOperator characters). Empty = no name.
	Operator string `json:"operator"`
	// Links: the operator's pages and contacts (http / https), at most
	// MaxAboutLinks. With neither Operator nor Links there is no
	// "運営者" section.
	Links []Link `json:"links"`
	// Bot: link the bot account (bot mode only). Absent = true.
	Bot *bool `json:"bot"`
}

// Limits of web.about.
const (
	MaxAboutText     = 4000
	MaxAboutOperator = 100
	MaxAboutLinks    = 8
)

// ShowBot reports whether /about links the bot account.
func (a About) ShowBot() bool { return a.Bot == nil || *a.Bot }

func (a About) validate() error {
	n := 0
	for i, t := range a.Text {
		if !utf8.ValidString(t) {
			return fmt.Errorf("config: web.about.text[%d]: not valid UTF-8", i)
		}
		n += utf8.RuneCountInString(t)
	}
	if n > MaxAboutText {
		return fmt.Errorf("config: web.about.text: at most %d characters in all (got %d)", MaxAboutText, n)
	}
	if utf8.RuneCountInString(a.Operator) > MaxAboutOperator || strings.ContainsAny(a.Operator, "\r\n") {
		return fmt.Errorf("config: web.about.operator: one line of at most %d characters", MaxAboutOperator)
	}
	if len(a.Links) > MaxAboutLinks {
		return fmt.Errorf("config: web.about.links: at most %d links", MaxAboutLinks)
	}
	for i, l := range a.Links {
		if err := l.validate(); err != nil {
			return fmt.Errorf("config: web.about.links[%d]: %w", i, err)
		}
	}
	return nil
}

// MaxRelMe caps web.rel_me.
const MaxRelMe = 8

// Link is one recommended service: Name is the link text, URL its target
// (http / https only), Description an optional line after it.
type Link struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

// DefaultRecommended is web.recommended when the config does not set it:
// notestock keeps a Misskey / Mastodon user's posts for reading back
// further than fedisum's summaries go.
func DefaultRecommended() []Link {
	return []Link{{Name: "notestock", URL: "https://notestock.osa-p.net/", Description: "過去の投稿をさかのぼって見られます"}}
}

func (w *Web) defaults() error {
	if w.AccessLog == nil {
		on := true
		w.AccessLog = &on
	}
	if w.Recommended == nil {
		w.Recommended = DefaultRecommended()
	}
	for i, l := range w.Recommended {
		if err := l.validate(); err != nil {
			return fmt.Errorf("config: web.recommended[%d]: %w", i, err)
		}
	}
	if w.SourceURL != "" {
		if err := (Link{Name: "source", URL: w.SourceURL}).validate(); err != nil {
			return fmt.Errorf("config: web.source_url: %w", err)
		}
	}
	if len(w.RelMe) > MaxRelMe {
		return fmt.Errorf("config: web.rel_me: at most %d URLs", MaxRelMe)
	}
	for i, r := range w.RelMe {
		u, err := url.Parse(r)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return fmt.Errorf("config: web.rel_me[%d]: %q must be an https URL with a host", i, r)
		}
	}
	return w.About.validate()
}

func (l Link) validate() error {
	if strings.TrimSpace(l.Name) == "" {
		return errors.New("name is required")
	}
	u, err := url.Parse(l.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("url %q must be an http(s) URL with a host", l.URL)
	}
	return nil
}
