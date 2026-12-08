// Package mkreader implements fedi.Reader on the Misskey API.
package mkreader

import (
	"context"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// PageSize is the limit of every timeline request.
const PageSize = 100

type Reader struct{ C *misskey.Client }

var _ fedi.Reader = (*Reader)(nil)

func New(c *misskey.Client) *Reader { return &Reader{C: c} }

func (r *Reader) Me(ctx context.Context) (*fedi.Me, error) {
	u, err := r.C.Me(ctx)
	if err != nil {
		return nil, err
	}
	me := &fedi.Me{ID: u.ID, Username: u.Username}
	if u.Lang != nil {
		me.Lang = *u.Lang
	}
	return me, nil
}

func (r *Reader) Timeline(ctx context.Context, kind, cursor string) (*fedi.Page, error) {
	var notes []misskey.Note
	var err error
	switch kind {
	case fedi.KindHTL:
		notes, err = r.C.Timeline(ctx, cursor, PageSize)
	case fedi.KindLTL:
		notes, err = r.C.LocalTimeline(ctx, cursor, PageSize)
	default:
		return nil, fedi.ErrUnsupportedKind
	}
	if err != nil {
		return nil, err
	}
	return r.page(notes, cursor), nil
}

func (r *Reader) Mentions(ctx context.Context, cursor string) (*fedi.Page, error) {
	notes, err := r.C.Mentions(ctx, cursor, PageSize)
	if err != nil {
		return nil, err
	}
	return r.page(notes, cursor), nil
}

func (r *Reader) Authors(ctx context.Context, ids []string) ([]fedi.Author, error) {
	users, err := r.C.UsersShow(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]fedi.Author, 0, len(users))
	for _, u := range users {
		out = append(out, fedi.Author{ID: u.ID, NoBot: norm.HasNoBot(u.Description)})
	}
	return out, nil
}

func (r *Reader) page(notes []misskey.Note, cursor string) *fedi.Page {
	p := &fedi.Page{Last: LastPage(notes, cursor)}
	for _, n := range notes {
		it := fedi.Item{ID: n.ID, CreatedMs: n.CreatedAt.UnixMilli()}
		if nn, ok := norm.FromNote(r.C, n); ok {
			it.Note = &nn
		}
		p.Items = append(p.Items, it)
	}
	if len(notes) > 0 {
		p.Next = notes[len(notes)-1].ID
	}
	return p
}

// LastPage reports whether a page (requested with limit PageSize, older
// than cursor) is the last one: it is short, or it did not move past the
// cursor (defensive: a server that ignores untilId would otherwise loop).
//
// "Short means last" holds only with allowPartial:false. Misskey 2026.10.1
// fills a page up to limit whenever more notes match in notes/mentions (no
// allowPartial) and in notes/timeline / users/notes when allowPartial is
// false; with allowPartial:true FanoutTimelineEndpointService may return a
// partial page from Redis. The misskey client sends allowPartial:false
// explicitly on those endpoints (tested in misskey.TestPageRequestsAllowPartialFalse).
func LastPage(notes []misskey.Note, cursor string) bool {
	if len(notes) < PageSize {
		return true
	}
	return cursor != "" && notes[len(notes)-1].ID >= cursor
}
