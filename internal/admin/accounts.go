package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// AccountRow is one requester: a registered account (kind "token") or a
// passive requester of the bot (kind "passive").
type AccountRow struct {
	Acct       string     `json:"acct"`
	Kind       string     `json:"kind"` // token, passive
	API        string     `json:"api"`  // misskey, mastodon (passive: misskey)
	Since      *time.Time `json:"since"`
	Tokens     int        `json:"tokens"`
	Devices    int        `json:"devices"`
	Sessions   int        `json:"sessions"`
	DailyHour  *int       `json:"daily_hour,omitempty"` // server local time
	LastRun    *time.Time `json:"last_run,omitempty"`
	LastState  string     `json:"last_run_state,omitempty"`
	QuotaUsed  int        `json:"runs_last_24h"`
	QuotaLimit int        `json:"runs_per_day"`
}

// Accounts is fedisum accounts.
type Accounts struct {
	Host      string       `json:"host,omitempty"`
	Accounts  []AccountRow `json:"accounts"`
	Truncated bool         `json:"truncated,omitempty"`

	e *Env
}

// AccountsOptions filter fedisum accounts.
type AccountsOptions struct {
	Host  string
	Limit int
}

// BuildAccounts lists the registered accounts and the passive requesters.
func BuildAccounts(ctx context.Context, e *Env, o AccountsOptions) (*Accounts, error) {
	if o.Limit <= 0 {
		o.Limit = 100
	}
	out := &Accounts{e: e, Host: o.Host, Accounts: []AccountRow{}}
	accs, err := e.Store.AccountInfos(ctx, o.Host, o.Limit+1)
	if err != nil {
		return nil, err
	}
	toks, err := e.Store.AccountTokenCounts(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := e.Store.LiveSessionCounts(ctx, e.nowMs())
	if err != nil {
		return nil, err
	}
	for _, a := range accs {
		row, err := e.accountRow(ctx, a, toks[a.ID], sess[a.ID])
		if err != nil {
			return nil, err
		}
		out.Accounts = append(out.Accounts, row)
	}
	if left := o.Limit + 1 - len(out.Accounts); left > 0 {
		ps, err := e.Store.PassiveInfos(ctx, o.Host, left)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			row, err := e.passiveRow(ctx, p)
			if err != nil {
				return nil, err
			}
			out.Accounts = append(out.Accounts, row)
		}
	}
	if len(out.Accounts) > o.Limit {
		out.Accounts, out.Truncated = out.Accounts[:o.Limit], true
	}
	return out, nil
}

func (e *Env) accountRow(ctx context.Context, a *store.AccountInfo, tc store.TokenCounts, sessions int) (AccountRow, error) {
	row := AccountRow{Acct: e.Acct(a.Host, a.Username), Kind: "token", API: a.API, Since: e.T(a.CreatedMs),
		Tokens: tc.Tokens, Devices: tc.Devices, Sessions: sessions, QuotaLimit: e.Cfg.RunsPerDay}
	if a.DailyHour.Valid {
		h := int(a.DailyHour.Int64)
		row.DailyHour = &h
	}
	if err := e.lastRun(ctx, a.ID, &row); err != nil {
		return row, err
	}
	used, _, err := e.Store.QuotaUsageAt(ctx, store.OwnerKey(a.Host, a.RemoteUserID), 0, e.nowMs())
	row.QuotaUsed = used
	return row, err
}

func (e *Env) passiveRow(ctx context.Context, p *store.PassiveInfo) (AccountRow, error) {
	row := AccountRow{Acct: e.Acct(p.Host, p.Username), Kind: "passive", API: store.APIMisskey, Since: e.T(p.CreatedMs), QuotaLimit: e.Cfg.RunsPerDay}
	rs, err := e.Store.RunsOf(ctx, p.ID, 1)
	if err != nil {
		return row, err
	}
	if len(rs) > 0 {
		row.LastRun, row.LastState = e.T(rs[0].CreatedMs), rs[0].State
		// a passive run's owner key is on the bot's server
		if row.QuotaUsed, _, err = e.Store.QuotaUsageAt(ctx, rs[0].OwnerKey, 0, e.nowMs()); err != nil {
			return row, err
		}
	}
	return row, nil
}

func (e *Env) lastRun(ctx context.Context, ownerID string, row *AccountRow) error {
	rs, err := e.Store.RunsOf(ctx, ownerID, 1)
	if err != nil {
		return err
	}
	if len(rs) > 0 {
		row.LastRun, row.LastState = e.T(rs[0].CreatedMs), rs[0].State
	}
	return nil
}

// Text renders the list.
func (a *Accounts) Text(w io.Writer) error {
	fmt.Fprintf(w, "requesters (times in %s)\n", a.e.Zone())
	tw := table(w)
	fmt.Fprintln(tw, "acct\tkind\tapi\tsince\ttokens\tdevices\tsessions\tdaily\tlast run\truns 24h")
	for _, r := range a.Accounts {
		daily := "-"
		if r.DailyHour != nil {
			daily = fmt.Sprintf("%02d:00", *r.DailyHour)
		}
		last := "-"
		if r.LastRun != nil {
			last = fmtT(r.LastRun) + " " + r.LastState
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%d/%d\n", r.Acct, r.Kind, r.API, fmtDate(r.Since), r.Tokens, r.Devices, r.Sessions,
			daily, last, r.QuotaUsed, r.QuotaLimit)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(a.Accounts) == 0 {
		fmt.Fprintln(w, "(none)")
	}
	if a.Truncated {
		fmt.Fprintln(w, "(more: raise -limit or give -host)")
	}
	return nil
}

func fmtDate(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("2006-01-02")
}

// TokenRow is one device token (no value, no hash).
type TokenRow struct {
	Label    string     `json:"label"`
	Device   bool       `json:"device"` // claimed by a device cookie
	Ended    bool       `json:"ended"`  // logged out, kept for scheduled summaries
	Hashed   bool       `json:"hashed"`
	Created  *time.Time `json:"created"`
	LastUsed *time.Time `json:"last_used"`
	LastOK   *time.Time `json:"last_ok"`
}

// AccountDetail is fedisum accounts show.
type AccountDetail struct {
	AccountRow
	LastUntil *time.Time `json:"previous_summary_until,omitempty"`
	DailyLast *time.Time `json:"daily_last_started,omitempty"`
	QuotaNext *time.Time `json:"next_run_allowed,omitempty"`
	TokenList []TokenRow `json:"token_list,omitempty"`
	Runs      []RunRow   `json:"recent_runs"`

	e *Env
}

// ParseAcct reads "@user@host" or "user@host".
func ParseAcct(s string) (user, host string, err error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "@")
	user, host, ok := strings.Cut(s, "@")
	if !ok || user == "" || host == "" || strings.Contains(host, "@") {
		return "", "", fmt.Errorf("%q: give the account as @user@host", s)
	}
	return user, strings.ToLower(host), nil
}

// BuildAccountDetail reads one requester with its tokens and recent runs.
func BuildAccountDetail(ctx context.Context, e *Env, acct string) (*AccountDetail, error) {
	user, host, err := ParseAcct(acct)
	if err != nil {
		return nil, err
	}
	d := &AccountDetail{e: e}
	var ownerID, ownerKey string
	a, err := e.Store.AccountInfoByAcct(ctx, host, user)
	switch {
	case err == nil:
		toks, err := e.Store.AccountTokenCounts(ctx)
		if err != nil {
			return nil, err
		}
		sess, err := e.Store.LiveSessionCounts(ctx, e.nowMs())
		if err != nil {
			return nil, err
		}
		if d.AccountRow, err = e.accountRow(ctx, a, toks[a.ID], sess[a.ID]); err != nil {
			return nil, err
		}
		d.LastUntil, d.DailyLast = e.T(a.LastUntilMs.Int64), e.T(a.DailyLastMs.Int64)
		ownerID, ownerKey = a.ID, store.OwnerKey(a.Host, a.RemoteUserID)
		ts, err := e.Store.AccountTokenInfos(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			d.TokenList = append(d.TokenList, TokenRow{Label: t.Label, Device: t.HasDevice, Ended: t.Ended, Hashed: t.Hashed,
				Created: e.T(t.CreatedMs), LastUsed: e.T(t.LastUsedMs), LastOK: e.T(t.LastOKMs)})
		}
	case errors.Is(err, store.ErrNotFound):
		p, perr := e.Store.PassiveInfoByAcct(ctx, host, user)
		if perr != nil {
			if errors.Is(perr, store.ErrNotFound) {
				return nil, fmt.Errorf("no account or passive requester %s", e.Acct(host, user))
			}
			return nil, perr
		}
		if d.AccountRow, err = e.passiveRow(ctx, p); err != nil {
			return nil, err
		}
		ownerID = p.ID
	default:
		return nil, err
	}
	rs, err := e.Store.RunsOf(ctx, ownerID, 10)
	if err != nil {
		return nil, err
	}
	ow := e.owners(ctx)
	d.Runs = []RunRow{}
	for _, r := range rs {
		d.Runs = append(d.Runs, e.runRow(ow, r))
		if ownerKey == "" {
			ownerKey = r.OwnerKey
		}
	}
	if ownerKey != "" && e.Cfg.RunsPerDay > 0 {
		_, next, err := e.Store.QuotaUsageAt(ctx, ownerKey, e.Cfg.RunsPerDay, e.nowMs())
		if err != nil {
			return nil, err
		}
		d.QuotaNext = e.T(next)
	}
	return d, nil
}

// Text renders one requester.
func (d *AccountDetail) Text(w io.Writer) error {
	tw := table(w)
	line := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	line("acct", d.Acct)
	line("kind", d.Kind+" ("+d.API+")")
	line("since", fmtT(d.Since))
	if d.Kind == "token" {
		line("tokens", fmt.Sprintf("%d (%d on devices), %d login sessions", d.Tokens, d.Devices, d.Sessions))
		daily := "off"
		if d.DailyHour != nil {
			daily = fmt.Sprintf("%02d:00 (last started %s)", *d.DailyHour, fmtT(d.DailyLast))
		}
		line("daily summary", daily)
		line("previous summary until", fmtT(d.LastUntil))
	}
	q := fmt.Sprintf("%d of %d in the last 24h", d.QuotaUsed, d.QuotaLimit)
	if d.QuotaNext != nil {
		q += "; next allowed " + fmtT(d.QuotaNext)
	}
	line("runs", q)
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(d.TokenList) > 0 {
		fmt.Fprintln(w, "\ntokens:")
		tw = table(w)
		fmt.Fprintln(tw, "  label\tdevice\tended\tcreated\tlast used\tlast ok")
		for _, t := range d.TokenList {
			fmt.Fprintf(tw, "  %s\t%v\t%v\t%s\t%s\t%s\n", dash(t.Label), t.Device, t.Ended, fmtT(t.Created), fmtT(t.LastUsed), fmtT(t.LastOK))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, "\nrecent runs:")
	tw = table(w)
	fmt.Fprintln(tw, "  id\tkind\tstate\tcreated\ttook\terror")
	for _, r := range d.Runs {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Kind, r.State, fmtT(r.Created), Dur(time.Duration(r.DurationSec)*time.Second), dash(r.ErrorKind))
	}
	return tw.Flush()
}
