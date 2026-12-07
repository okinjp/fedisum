package admin

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// overdueAfter: a revocation due this long ago and still queued means the
// revoker (the work loop, every 30 s) is not running.
const overdueAfter = 5 * time.Minute

// TokenQueueHost is the revocation queue of one host and API.
type TokenQueueHost struct {
	Host     string     `json:"host"`
	API      string     `json:"api"`
	Pending  int        `json:"pending"`
	Retrying int        `json:"retrying"` // failed at least once (network, 429, 5xx)
	Overdue  int        `json:"overdue"`
	MaxTries int        `json:"max_attempts"`
	Oldest   *time.Time `json:"oldest"`
	NextDue  *time.Time `json:"next_due"`
}

// Tokens is fedisum tokens: the revocation queue.
type Tokens struct {
	Pending  int              `json:"pending"`
	Retrying int              `json:"retrying"`
	Overdue  int              `json:"overdue"`
	Oldest   *time.Time       `json:"oldest,omitempty"`
	GiveUpAt *time.Time       `json:"oldest_given_up_at,omitempty"` // when the oldest is dropped (store.RevokeKeep)
	Hosts    []TokenQueueHost `json:"hosts"`
	// Unhashed: tokens copied by schema step 2 whose hash the work loop has
	// not filled in yet (needed to tell a token in use from one to revoke).
	Unhashed int `json:"tokens_unhashed"`

	e *Env
}

// BuildTokens reads the revocation queue.
func BuildTokens(ctx context.Context, e *Env) (*Tokens, error) {
	rv, err := e.Store.RevocationInfos(ctx)
	if err != nil {
		return nil, err
	}
	out := &Tokens{e: e, Hosts: []TokenQueueHost{}}
	by := map[string]*TokenQueueHost{}
	var oldest int64
	now := e.nowMs()
	for _, r := range rv {
		k := r.Host + " " + r.API
		h := by[k]
		if h == nil {
			h = &TokenQueueHost{Host: r.Host, API: r.API}
			by[k] = h
		}
		h.Pending++
		out.Pending++
		if r.Attempts > 0 {
			h.Retrying++
			out.Retrying++
		}
		if r.DueMs < now-overdueAfter.Milliseconds() {
			h.Overdue++
			out.Overdue++
		}
		h.MaxTries = max(h.MaxTries, r.Attempts)
		if h.Oldest == nil || r.CreatedMs < h.Oldest.UnixMilli() {
			h.Oldest = e.T(r.CreatedMs)
		}
		if h.NextDue == nil || r.DueMs < h.NextDue.UnixMilli() {
			h.NextDue = e.T(r.DueMs)
		}
		if oldest == 0 || r.CreatedMs < oldest {
			oldest = r.CreatedMs
		}
	}
	out.Oldest = e.T(oldest)
	if oldest > 0 {
		out.GiveUpAt = e.T(oldest + store.RevokeKeep.Milliseconds())
	}
	for _, h := range by {
		h.Host = e.Host(h.Host)
		out.Hosts = append(out.Hosts, *h)
	}
	slices.SortFunc(out.Hosts, func(a, b TokenQueueHost) int {
		if a.Pending != b.Pending {
			return b.Pending - a.Pending
		}
		return strings.Compare(a.Host+a.API, b.Host+b.API)
	})
	if out.Unhashed, err = e.Store.UnhashedTokenCount(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Text renders the queue.
func (t *Tokens) Text(w io.Writer) error {
	fmt.Fprintf(w, "token revocations: %d queued, %d retrying, %d overdue (times in %s)\n", t.Pending, t.Retrying, t.Overdue, t.e.Zone())
	if t.Oldest != nil {
		fmt.Fprintf(w, "oldest queued %s; dropped unrevoked at %s if it keeps failing\n", fmtT(t.Oldest), fmtT(t.GiveUpAt))
	}
	if len(t.Hosts) > 0 {
		tw := table(w)
		fmt.Fprintln(tw, "host\tapi\tqueued\tretrying\toverdue\tmax tries\toldest\tnext due")
		for _, h := range t.Hosts {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\n", h.Host, h.API, h.Pending, h.Retrying, h.Overdue, h.MaxTries, fmtT(h.Oldest), fmtT(h.NextDue))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if t.Overdue > 0 {
		fmt.Fprintln(w, "overdue: the work loop revokes every 30 s; check that serve / work is running (fedisum status)")
	}
	fmt.Fprintf(w, "tokens waiting for their hash: %d\n", t.Unhashed)
	fmt.Fprintln(w, "(revocations a server refused (4xx) or that failed for a day are dropped and not counted: the log has them)")
	return nil
}
