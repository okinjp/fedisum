package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/fedi/mdreader"
	"gitlab.com/okin-jp-group/fedisum/internal/fedi/mkreader"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// A run reads one or more sources (sourceSpec): both is one account's
// home and local timelines, a group is several accounts' home
// timelines, and a single-target run is the one-source case. Fetching
// walks the sources in order, one page per step; everything after it
// (mentions, screening, chunking, map, reduce, finish) is shared:
//
//	queued → fetching → mentions → screening → …
//
// See docs/COMMON_COMPONENTS_DESIGN.md.

// errSetup marks runs that can never proceed (bad token).
var errSetup = errors.New("run setup")

// errOwnerGone: the run's owner was deleted (unregistered) while the run
// was being created; the run is deleted, nobody is told.
var errOwnerGone = errors.New("run owner deleted")

func setupErr(msg string) error { return fmt.Errorf("%w: %s", errSetup, msg) }

// sourceSpec is one fetch source of a run.
type sourceSpec struct {
	Key       string // unique in the run: "htl" / "ltl" / "acc:<account_id>"
	AccountID string
	Kind      string // store.SourceHTL / store.SourceLTL
	Label     string // for display: "ホーム" / "ローカル" / "@user@host"
	Reader    fedi.Reader
	CacheHost string // author_cache host for #nobot lookups
	Guarantee int    // allocation minimum (conversation units)
	FetchCap  int    // fetch cap (raw notes)
}

// source builds the run's runSource: the account, the token that last
// worked (one per device, store.BestToken), and the source specs the
// run's target calls for.
func (e *Engine) source(ctx context.Context, r *store.Run) (*runSource, error) {
	acc, err := e.Store.GetAccount(ctx, r.AccountID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errOwnerGone
	}
	if err != nil {
		return nil, err
	}
	tk, err := e.Store.BestToken(ctx, acc.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errOwnerGone
	}
	if err != nil {
		return nil, err
	}
	tok, err := e.Box.Open(tk.TokenEnc)
	if err != nil {
		return nil, setupErr("token decrypt failed")
	}
	hs := &runSource{e: e, acc: acc, tok: tk, hash: store.TokenHash(tok)}
	switch acc.API {
	case "", store.APIMisskey:
		hs.c = mkreader.New(e.NewClient(acc.Host, tok))
	case store.APIMastodon:
		hs.c = mdreader.New(e.NewMastodon(acc.Host, tok))
	default:
		return nil, setupErr("unknown api " + acc.API)
	}
	specs, err := e.specsFor(r, acc, hs.c)
	if err != nil {
		return nil, err
	}
	hs.specs = specs
	return hs, nil
}

// specsFor builds the source specs of a single-account run from its
// target. A group run's specs come from its members (group stage).
func (e *Engine) specsFor(r *store.Run, acc *store.Account, reader fedi.Reader) ([]sourceSpec, error) {
	mk := func(kind, label string) sourceSpec {
		return sourceSpec{Key: kind, AccountID: acc.ID, Kind: kind, Label: label,
			Reader: reader, CacheHost: acc.Host,
			Guarantee: min(1000, e.Opt.MaxNotes), FetchCap: e.Opt.MaxNotes}
	}
	switch r.Target {
	case store.TargetLTL:
		return []sourceSpec{mk(store.SourceLTL, "ローカル")}, nil
	case store.TargetBoth:
		return []sourceSpec{mk(store.SourceHTL, "ホーム"), mk(store.SourceLTL, "ローカル")}, nil
	case store.TargetGroup:
		return nil, setupErr("group runs are not supported yet")
	default: // htl
		return []sourceSpec{mk(store.SourceHTL, "ホーム")}, nil
	}
}

type runSource struct {
	e     *Engine
	acc   *store.Account
	c     fedi.Reader
	specs []sourceSpec
	tok   *store.AccountToken // the token c reads with
	hash  string              // its store.TokenHash
}

// spec returns the spec of a source key, nil when there is none.
func (s *runSource) spec(key string) *sourceSpec {
	for i := range s.specs {
		if s.specs[i].Key == key {
			return &s.specs[i]
		}
	}
	return nil
}

func (s *runSource) Reader() fedi.Reader { return s.c }
func (s *runSource) CacheHost() string   { return s.acc.Host }
func (s *runSource) Owner() string       { return "@" + s.acc.Username + "@" + s.acc.Host }

// Lang follows the user's own language setting (Misskey i.lang,
// Mastodon source.language).
func (s *runSource) Lang(ctx context.Context) (string, error) {
	me, err := s.c.Me(ctx)
	if err != nil {
		return "", err
	}
	return LangOf(&me.Lang), nil
}

func (s *runSource) Fetch(ctx context.Context, r *store.Run) (bool, error) {
	switch r.State {
	case store.StateFetching:
		return true, s.e.stepFetch(ctx, s, r)
	case store.StateMentions:
		return true, s.e.stepMentions(ctx, s.c, r)
	}
	return false, nil
}

// Deliver sends the summary DM. Moving last_until_ms is stepDeliver's job.
func (s *runSource) Deliver(ctx context.Context, r *store.Run, res *Result, link string) error {
	e := s.e
	body := fmt.Sprintf("%s\n(%d件中%d件を要約) %s", dmText(res.Headline, res, link), res.Stats.Fetched, res.Stats.Summarized, link)
	header := e.Opt.NotifyHeader
	if r.PeriodKind == store.PeriodDaily {
		header = DailyHeader
	}
	if e.Bot == nil {
		// Without a bot account nobody is notified: the summary is on the
		// web page and in the history.
		return nil
	}
	// Delivery is a direct (specified) note from the bot: only the requester
	// can see it. The user's own token is used for reading only.
	return e.botDM(ctx, r, header+": "+body)
}

// ---- helpers shared with web and bot ----

// RegisterURL is the login/registration link for a user of host. next (a
// "/s/{id}" path) is where the browser goes after logging in.
func RegisterURL(base, host, next string) string {
	q := url.Values{}
	q.Set("host", host)
	if next != "" {
		q.Set("next", next)
	}
	return strings.TrimSuffix(base, "/") + "/?" + q.Encode()
}

// PeriodLabel renders a duration in Japanese ("3時間", "2日", "1日12時間", "45分").
func PeriodLabel(d time.Duration) string {
	if d < time.Hour {
		m := int(d.Round(time.Minute) / time.Minute)
		if m < 1 {
			m = 1
		}
		return fmt.Sprintf("%d分", m)
	}
	h := int(d.Round(time.Hour) / time.Hour)
	if h < 24 {
		return fmt.Sprintf("%d時間", h)
	}
	if h%24 == 0 {
		return fmt.Sprintf("%d日", h/24)
	}
	return fmt.Sprintf("%d日%d時間", h/24, h%24)
}
