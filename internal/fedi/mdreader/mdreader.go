// Package mdreader implements fedi.Reader on the Mastodon API.
package mdreader

import (
	"context"
	"errors"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// PageSize is the limit of every timeline request (Mastodon's maximum
// for timelines and notifications is 40).
const PageSize = 40

// accountsBatch is how many ids one GET /api/v1/accounts asks for.
const accountsBatch = 40

type Reader struct {
	C *mastodon.Client
	// noBatch: the server has no GET /api/v1/accounts?id[] (Mastodon
	// before 4.3, or an implementation that answers 501), look
	// accounts up one by one.
	noBatch bool
	// MutePacing waits between mute-list pages.
	MutePacing fedi.MutePacing
}

var _ fedi.Reader = (*Reader)(nil)

func New(c *mastodon.Client) *Reader { return &Reader{C: c} }

func (r *Reader) Me(ctx context.Context) (*fedi.Me, error) {
	a, err := r.C.VerifyCredentials(ctx)
	if err != nil {
		return nil, err
	}
	me := &fedi.Me{ID: a.ID, Username: a.Username}
	if a.Source != nil {
		me.Lang = a.Source.Language
	}
	return me, nil
}

// Timeline reads a timeline. The end is where the Link header has no
// rel="next" (not a short page: implementations differ there). Mastodon
// keeps only the latest ~800 entries of a home feed, so the end may come
// before the period's start.
func (r *Reader) Timeline(ctx context.Context, kind, cursor string) (*fedi.Page, error) {
	var sts []mastodon.Status
	var next string
	var err error
	switch kind {
	case fedi.KindHTL:
		sts, next, err = r.C.Home(ctx, cursor, PageSize)
	case fedi.KindLTL:
		sts, next, err = r.C.Local(ctx, cursor, PageSize)
	default:
		return nil, fedi.ErrUnsupportedKind
	}
	if err != nil {
		return nil, err
	}
	p := &fedi.Page{Next: next}
	for _, s := range sts {
		it := fedi.Item{ID: s.ID, CreatedMs: s.CreatedAt.UnixMilli()}
		if nn, ok := norm.FromStatus(s); ok {
			it.Note = &nn
		}
		p.Items = append(p.Items, it)
	}
	p.Last = last(next, cursor, len(sts))
	return p, nil
}

// Mentions reads mention notifications; the cursor is a notification id.
func (r *Reader) Mentions(ctx context.Context, cursor string) (*fedi.Page, error) {
	ns, next, err := r.C.Mentions(ctx, cursor, PageSize)
	if err != nil {
		return nil, err
	}
	p := &fedi.Page{Next: next}
	for _, n := range ns {
		it := fedi.Item{ID: n.ID, CreatedMs: n.CreatedAt.UnixMilli()}
		if n.Type == "mention" && n.Status != nil {
			if nn, ok := norm.FromStatus(*n.Status); ok {
				it.Note = &nn
			}
		}
		p.Items = append(p.Items, it)
	}
	p.Last = last(next, cursor, len(ns))
	return p, nil
}

// last: no next link, an empty page, or a next cursor that did not move
// (defensive: a server that ignores max_id would otherwise loop).
func last(next, cursor string, n int) bool {
	return next == "" || n == 0 || next == cursor
}

func (r *Reader) Authors(ctx context.Context, ids []string) ([]fedi.Author, error) {
	var out []fedi.Author
	add := func(a mastodon.Account) {
		out = append(out, fedi.Author{ID: a.ID, NoBot: norm.HasNoBotHTML(a.Note)})
	}
	for start := 0; start < len(ids) && !r.noBatch; start += accountsBatch {
		end := min(start+accountsBatch, len(ids))
		accs, err := r.C.Accounts(ctx, ids[start:end])
		if err != nil {
			if fedi.IsAuthError(err) || !batchUnsupported(err) {
				return nil, err
			}
			r.noBatch = true // no batch endpoint: fall back below
			out = nil
			break
		}
		for _, a := range accs {
			add(a)
		}
	}
	if !r.noBatch {
		return out, nil
	}
	for _, id := range ids {
		a, err := r.C.Account(ctx, id)
		if err != nil {
			if isClientError(err) && !fedi.IsAuthError(err) {
				continue // gone or suspended: left out
			}
			return nil, err
		}
		add(*a)
	}
	return out, nil
}

func isClientError(err error) bool {
	var ae *mastodon.APIError
	return errors.As(err, &ae) && ae.Status/100 == 4 && ae.Status != 429
}

// batchUnsupported: the batch endpoint is not there. Older Mastodon
// answers 404 (or another 4xx); Friendica answers 501 for endpoints it
// has not implemented. Other 5xx are treated as transient failures:
// falling back to one-by-one lookups would only add load.
func batchUnsupported(err error) bool {
	if isClientError(err) {
		return true
	}
	var ae *mastodon.APIError
	return errors.As(err, &ae) && ae.Status == 501
}

// mutePageSize is the mutes limit (Mastodon's maximum is 80);
// mutePages caps the paging.
const (
	mutePageSize = 80
	mutePages    = 125
)

// Mutes lists the token owner's muted accounts as AuthorKeys.
// Expired mutes are left out. Pages are r.MutePacing apart; a list
// longer than mutePages comes back as read so far with
// fedi.ErrMutesTruncated.
func (r *Reader) Mutes(ctx context.Context) ([]string, error) {
	var out []string
	maxID := ""
	now := time.Now()
	for page := 0; page < mutePages; page++ {
		if page > 0 {
			if err := r.MutePacing.Wait(ctx); err != nil {
				return nil, err
			}
		}
		ms, next, err := r.C.Mutes(ctx, maxID, mutePageSize)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.MuteExpiresAt != nil && !m.MuteExpiresAt.After(now) {
				continue
			}
			if k := norm.AuthorKey(m.Acct, r.C.Host); k != "" {
				out = append(out, k)
			}
		}
		if next == "" || next == maxID || len(ms) == 0 {
			return out, nil
		}
		maxID = next
	}
	return out, fedi.ErrMutesTruncated
}
