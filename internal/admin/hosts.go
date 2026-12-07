package admin

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// HostRow is one server fedisum's requesters come from.
type HostRow struct {
	Host      string     `json:"host"`
	Allowed   *bool      `json:"allowed,omitempty"` // nil: allowed_hosts is empty (any server)
	Misskey   int        `json:"misskey_accounts"`
	Mastodon  int        `json:"mastodon_accounts"`
	Passive   int        `json:"passive_requesters"`
	OAuthApp  *time.Time `json:"oauth_app_registered,omitempty"`
	Done      int        `json:"runs_done"`
	Failed    int        `json:"runs_failed"`
	ErrorRate *float64   `json:"error_rate,omitempty"` // failed / ended, nil when none ended
	TopError  string     `json:"top_error_kind,omitempty"`
}

// Hosts is fedisum hosts.
type Hosts struct {
	WindowSec int64     `json:"window_sec"`
	AnyHost   bool      `json:"allowed_hosts_empty"`
	Hosts     []HostRow `json:"hosts"`

	e *Env
}

// BuildHosts counts requesters and run outcomes per server.
func BuildHosts(ctx context.Context, e *Env, since time.Duration) (*Hosts, error) {
	out := &Hosts{e: e, WindowSec: int64(since / time.Second), AnyHost: len(e.Cfg.AllowedHosts) == 0, Hosts: []HostRow{}}
	by := map[string]*HostRow{}
	get := func(h string) *HostRow {
		h = strings.ToLower(h)
		if by[h] == nil {
			by[h] = &HostRow{Host: h}
		}
		return by[h]
	}
	acc, err := e.Store.AccountsPerHost(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range acc {
		if c.API == store.APIMastodon {
			get(c.Host).Mastodon += c.N
		} else {
			get(c.Host).Misskey += c.N
		}
	}
	pas, err := e.Store.PassivePerHost(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range pas {
		get(c.Host).Passive += c.N
	}
	apps, err := e.Store.OAuthAppHosts(ctx)
	if err != nil {
		return nil, err
	}
	for h, ms := range apps {
		get(h).OAuthApp = e.T(ms)
	}
	for _, h := range e.Cfg.AllowedHosts {
		get(h)
	}
	outs, err := e.Store.FinishedOutcomes(ctx, e.nowMs()-since.Milliseconds())
	if err != nil {
		return nil, err
	}
	kinds := map[string]map[string]int{}
	for _, o := range outs {
		h := hostOfOwnerKey(o.OwnerKey)
		if h == "" {
			continue
		}
		r := get(h)
		if o.State == store.StateFailed {
			r.Failed++
			if kinds[r.Host] == nil {
				kinds[r.Host] = map[string]int{}
			}
			kinds[r.Host][dash(apierr.Kind(o.Error))]++
		} else {
			r.Done++
		}
	}
	for _, r := range by {
		if !out.AnyHost {
			ok := slices.Contains(e.Cfg.AllowedHosts, r.Host)
			r.Allowed = &ok
		}
		if n := r.Done + r.Failed; n > 0 {
			rate := float64(r.Failed) / float64(n)
			r.ErrorRate = &rate
		}
		best := 0
		for k, n := range kinds[r.Host] {
			if n > best || (n == best && k < r.TopError) {
				best, r.TopError = n, k
			}
		}
		out.Hosts = append(out.Hosts, *r)
	}
	slices.SortFunc(out.Hosts, func(a, b HostRow) int {
		na, nb := a.Misskey+a.Mastodon+a.Passive, b.Misskey+b.Mastodon+b.Passive
		if na != nb {
			return nb - na
		}
		return strings.Compare(a.Host, b.Host)
	})
	return out, nil
}

// Text renders the servers.
func (h *Hosts) Text(w io.Writer) error {
	allowed := "allowed_hosts: listed below"
	if h.AnyHost {
		allowed = "allowed_hosts: empty (any server)"
	}
	fmt.Fprintf(w, "servers (runs ended in the last %s; %s)\n", Dur(time.Duration(h.WindowSec)*time.Second), allowed)
	tw := table(w)
	fmt.Fprintln(tw, "host\tallowed\tmisskey\tmastodon\tpassive\toauth app\tdone\tfailed\terror rate\ttop error")
	for _, r := range h.Hosts {
		al := "-"
		if r.Allowed != nil {
			al = map[bool]string{true: "yes", false: "NO"}[*r.Allowed]
		}
		rate := "-"
		if r.ErrorRate != nil {
			rate = fmt.Sprintf("%.0f%%", *r.ErrorRate*100)
		}
		app := "-"
		if r.OAuthApp != nil {
			app = r.OAuthApp.Format("2006-01-02")
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%d\t%d\t%s\t%s\n", r.Host, al, r.Misskey, r.Mastodon, r.Passive, app, r.Done, r.Failed, rate, dash(r.TopError))
	}
	return tw.Flush()
}
