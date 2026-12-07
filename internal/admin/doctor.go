package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// Doctor is fedisum doctor: the config, the environment and the database
// offline, and with Online each provider's model list and the bot token.
type Doctor struct {
	Level    string  `json:"level"`
	ExitCode int     `json:"exit_code"`
	Online   bool    `json:"online"`
	Checks   []Check `json:"checks"`
}

// doctorTimeout bounds each online check.
const doctorTimeout = 20 * time.Second

func (e *Env) getenv(k string) string {
	if e.Getenv != nil {
		return e.Getenv(k)
	}
	return os.Getenv(k)
}

func (e *Env) httpClient(allowPrivate bool) *http.Client {
	if e.HTTPClient != nil {
		return e.HTTPClient(allowPrivate)
	}
	return netguard.HTTPClient(doctorTimeout, allowPrivate)
}

// BuildDoctor runs the checks. Nothing is sent anywhere unless online;
// online asks each provider for its model list (GET base_url/models, no
// generation) and the bot's server who the bot token is (/api/i), both
// through netguard (private addresses only for allow_private_hosts or a
// "local" provider).
func BuildDoctor(ctx context.Context, e *Env, online bool) *Doctor {
	d := &Doctor{Level: OK, Online: online}
	add := func(name, level, format string, args ...any) {
		d.Checks = append(d.Checks, Check{Name: name, Level: level, Detail: fmt.Sprintf(format, args...)})
		d.Level = worse(d.Level, level)
	}

	// config and environment (names only, never values)
	if e.Check != nil {
		if len(e.Check.Warnings) == 0 {
			add("config", OK, "%s: no warnings", e.Check.Path)
		}
		for _, w := range e.Check.Warnings {
			add("config", Warn, "%s", w)
		}
		for _, ev := range e.Check.Env {
			if ev.Set {
				add("env", OK, "%s (%s) is set", ev.Name, ev.Role)
			}
			// an unset one is already a config warning
		}
	}

	// database
	if err := e.Store.DB.PingContext(ctx); err != nil {
		add("database", Crit, "%s: %v", e.DBPath, err)
	} else if plan, err := e.Store.PlanMigration(ctx); err != nil {
		add("database", Crit, "%v", err)
	} else if len(plan.Steps) > 0 {
		add("database", Warn, "schema %d, %d step(s) pending (fedisum migrate)", plan.Current, len(plan.Steps))
	} else {
		add("database", OK, "%s %s readable, schema %d", e.Store.Dialect, e.DBPath, plan.Current)
	}

	if !online {
		add("online", OK, "providers and bot token not checked (add -online)")
		d.ExitCode = ExitCode(d.Level)
		return d
	}
	for _, c := range e.Cfg.Providers {
		name := "provider " + c.Name
		key := ""
		if c.APIKeyEnv != "" {
			if key = e.getenv(c.APIKeyEnv); key == "" {
				add(name, Crit, "env %s is not set", c.APIKeyEnv)
				continue
			}
		}
		host := c.BaseURL
		if u, err := url.Parse(c.BaseURL); err == nil {
			host = u.Host
		}
		p := llm.NewProvider(c, key)
		cctx, cancel := context.WithTimeout(ctx, doctorTimeout)
		mi, err := p.CheckModelWith(cctx, e.httpClient(e.Cfg.AllowPrivateHosts || c.Local))
		cancel()
		switch {
		case errors.Is(err, llm.ErrNoModelList) && apierr.Kind(err.Error()) == apierr.KindAuth:
			add(name, Crit, "%s refused the key in %s (%s)", host, c.APIKeyEnv, err)
		case errors.Is(err, llm.ErrNoModelList):
			add(name, Warn, "%s reachable, but no model list to check %s against (%s)", host, c.Model, err)
		case err != nil:
			add(name, Crit, "%s unreachable (%s): %s", host, apierr.Kind(err.Error()), apierr.Redact(err.Error()))
		case !mi.Listed:
			add(name, Warn, "%s: model %s is not in the model list (renamed or retired?)", host, c.Model)
		case mi.Deprecation != "":
			add(name, Warn, "%s: model %s retires %s%s", host, c.Model, mi.Deprecation, orEmpty(" (replacement "+mi.Replacement+")", mi.Replacement))
		default:
			add(name, OK, "%s: model %s listed", host, c.Model)
		}
	}
	if e.Cfg.Bot != nil {
		r := e.checkBotToken(ctx)
		if r.OK {
			add("bot", OK, "%s", r.Detail)
		} else {
			add("bot", Crit, "%s", r.Detail)
		}
	}
	d.ExitCode = ExitCode(d.Level)
	return d
}

func orEmpty(s, cond string) string {
	if cond == "" {
		return ""
	}
	return s
}

// Text renders the checks.
func (d *Doctor) Text(w io.Writer) error {
	mode := "offline"
	if d.Online {
		mode = "online"
	}
	fmt.Fprintf(w, "fedisum doctor (%s): %s\n", mode, strings.ToUpper(d.Level))
	tw := table(w)
	for _, c := range d.Checks {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", strings.ToUpper(c.Level), c.Name, c.Detail)
	}
	return tw.Flush()
}
