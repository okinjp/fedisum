// Package admin builds the administrator's status reports (fedisum status,
// runs, llm, tokens, bot, accounts, hosts, gc -dry-run, doctor).
//
// Every report reads the database through the read-only queries of
// store/admin.go and shows bookkeeping only: no note text, no summary, no
// token or secret value. Accounts are shown as @user@host, or with Redact
// as an opaque keyed hash. Nothing here talks to the network, except
// doctor and bot with Online, which go through internal/netguard.
//
// Each report renders as a table for people (Text) or as JSON. Times are
// shown in Env.Loc, the zone of the server (TZ), like the web pages.
package admin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Env is what every report reads.
type Env struct {
	Store *store.Store
	Cfg   *config.Config
	// Check is the offline config check (which environment variables are
	// set; never their values). nil in tests that build Cfg by hand.
	Check   *config.CheckReport
	DBPath  string
	Version string
	// Now is the report's time; Loc the zone times are shown in.
	Now time.Time
	Loc *time.Location
	// Redact hides accounts behind a hash keyed with RedactKey (the
	// server's FEDISUM_SECRET when set: stable across runs, not
	// guessable from public handles; else a random key per run).
	Redact    bool
	RedactKey []byte

	// NewBotClient makes the client of the -online bot check; nil =
	// misskey.NewAllowPrivate (netguard: no private addresses unless
	// allow_private_hosts). Tests point it at an httptest server.
	NewBotClient func(host, token string, allowPrivate bool) *misskey.Client
	// HTTPClient makes doctor's client for the providers; nil =
	// netguard.HTTPClient. Getenv reads the providers' key variables; nil
	// = os.Getenv.
	HTTPClient func(allowPrivate bool) *http.Client
	Getenv     func(string) string
}

// NewRedactKey derives the redaction key from the master key, or makes a
// random one (then hashes differ from run to run).
func NewRedactKey(master []byte) []byte {
	if len(master) == 0 {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return b
	}
	m := hmac.New(sha256.New, master)
	m.Write([]byte("fedisum admin redact v1"))
	return m.Sum(nil)
}

func (e *Env) nowMs() int64 { return e.Now.UnixMilli() }

// Acct shows an account: @user@host, or "~" and a 10-hex keyed hash.
func (e *Env) Acct(host, user string) string {
	if host == "" && user == "" {
		return "(deleted)"
	}
	if !e.Redact {
		return "@" + user + "@" + host
	}
	m := hmac.New(sha256.New, e.RedactKey)
	m.Write([]byte(strings.ToLower(user + "@" + host)))
	return "~" + hex.EncodeToString(m.Sum(nil))[:10]
}

// Host shows a host; with Redact a host stays visible (hosts are servers,
// not people) except in per-account rows, where Acct hides it.
func (e *Env) Host(h string) string { return h }

// T is ms as a time in Loc for JSON (nil for 0).
func (e *Env) T(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).In(e.Loc).Truncate(time.Second)
	return &t
}

// F is ms as a time in Loc for a table ("-" for 0); the date is left out
// when it is today.
func (e *Env) F(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	t := time.UnixMilli(ms).In(e.Loc)
	n := e.Now.In(e.Loc)
	if t.Year() == n.Year() && t.YearDay() == n.YearDay() {
		return t.Format("15:04:05")
	}
	return t.Format("2006-01-02 15:04")
}

// Zone names Loc for the header of a table ("JST +09:00").
func (e *Env) Zone() string {
	n := e.Now.In(e.Loc)
	return n.Format("MST -07:00")
}

// Ago is the age of ms at Now ("3m10s ago"; "-" for 0).
func (e *Env) Ago(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	d := e.Now.Sub(time.UnixMilli(ms))
	if d < 0 {
		return "in " + Dur(-d)
	}
	return Dur(d) + " ago"
}

// Dur is a duration rounded for reading (seconds under an hour, minutes
// under a day, hours above).
func Dur(d time.Duration) string {
	switch {
	case d < 0:
		return "-" + Dur(-d)
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		d = d.Round(time.Second)
		if s := d % time.Minute; s != 0 {
			return fmt.Sprintf("%dm%ds", int(d/time.Minute), int(s/time.Second))
		}
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		d = d.Round(time.Minute)
		if m := d % time.Hour; m != 0 {
			return fmt.Sprintf("%dh%dm", int(d/time.Hour), int(m/time.Minute))
		}
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	d = d.Round(time.Hour)
	if h := d % (24 * time.Hour); h != 0 {
		return fmt.Sprintf("%dd%dh", int(d/(24*time.Hour)), int(h/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// Report is a rendered result.
type Report interface {
	Text(w io.Writer) error
}

// Write renders r as a table, or as indented JSON.
func Write(w io.Writer, r Report, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	return r.Text(w)
}

func table(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 2, 4, 2, ' ', 0) }

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// owners resolves run owners to display names, once each.
type owners struct {
	ctx   context.Context
	e     *Env
	cache map[string]string
}

func (e *Env) owners(ctx context.Context) *owners {
	return &owners{ctx: ctx, e: e, cache: map[string]string{}}
}

func (o *owners) name(r *store.RunInfo) string {
	k := r.Mode + "/" + r.AccountID
	if v, ok := o.cache[k]; ok {
		return v
	}
	host, user, err := o.e.Store.OwnerName(o.ctx, r.AccountID, r.Mode == store.ModePassive)
	v := o.e.Acct(host, user)
	if err != nil {
		v = "(deleted)"
	}
	o.cache[k] = v
	return v
}

// runKind is web / bot / daily, or passive for a follow-graph run.
func runKind(r *store.RunInfo) string {
	if r.Mode == store.ModePassive {
		return "passive"
	}
	return r.Trigger
}

// isUnfinished reports a run that has not ended.
func isUnfinished(state string) bool { return state != store.StateDone && state != store.StateFailed }

// phase tells where an unfinished run is: running (a worker holds its
// lease), deferred (waiting for a time: an LLM budget, a rate limit, a
// retry) or due (waiting for a worker).
func (e *Env) phase(r *store.RunInfo) string {
	if !isUnfinished(r.State) {
		return r.State
	}
	now := e.nowMs()
	switch {
	case r.LeaseUntil >= now:
		return "running"
	case r.NextMs > now:
		return "deferred"
	}
	return "due"
}

// hostOfOwnerKey is the host part of runs.owner_key ("host/user id").
func hostOfOwnerKey(k string) string {
	h, _, _ := strings.Cut(k, "/")
	return h
}
