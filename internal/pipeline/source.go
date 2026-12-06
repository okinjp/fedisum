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
	"gitlab.com/okin-jp-group/fedisum/internal/mute"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Source is where a run's notes come from and how its result is delivered.
// Fetch steps are source-specific; everything between them (screening,
// chunking, map, reduce, finish) is shared by all sources.
//
//	active  (htlSource):    queued → fetching → mentions → screening → …
//	passive (followSource): queued → following → followee_notes → screening → …
type Source interface {
	Mode() string
	// Reader is what the notes were read with; screening looks authors up
	// through it.
	Reader() fedi.Reader
	// CacheHost is the server user ids belong to (author_cache namespace).
	CacheHost() string
	// Owner labels the result: "@user@host".
	Owner() string
	// FirstState is where a queued run goes.
	FirstState() string
	// Lang decides the summary language ("ja" / "en") when the run starts.
	Lang(ctx context.Context) (string, error)
	// Fetch runs one step if r.State is one of this source's fetch states.
	Fetch(ctx context.Context, r *store.Run) (handled bool, err error)
	// Policy adjusts the operator's visibility policy for this source.
	Policy(base norm.Policy) norm.Policy
	// Deliver sends the finished summary; link is its /s/{public_id} page.
	Deliver(ctx context.Context, r *store.Run, res *Result, link string) error
}

// coverageSource is implemented by sources whose result records coverage.
type coverageSource interface {
	Coverage(ctx context.Context, r *store.Run) (*Coverage, error)
}

// Coverage tells how much of the requester's timeline a passive run saw.
type Coverage struct {
	FollowingCount int  `json:"following_count"` // as the bot's server reports it; -1 unknown
	Followees      int  `json:"followees"`       // listed by users/following (capped)
	Local          int  `json:"local"`           // on the bot's server
	Remote         int  `json:"remote"`          // only notes that reached the bot's server
	Fetched        int  `json:"fetched"`         // followees whose notes were read
	Skipped        int  `json:"skipped"`         // bot / #nobot followees, not read
	Errors         int  `json:"errors"`          // users/notes refused (suspended etc.)
	Truncated      bool `json:"truncated"`       // max_following reached
	MaxFollowing   int  `json:"max_following"`
}

// errSetup marks runs that can never proceed (bad token, bot mode off).
var errSetup = errors.New("run setup")

// errOwnerGone: the run's owner was deleted (unregistered) while the run
// was being created; the run is deleted, nobody is told.
var errOwnerGone = errors.New("run owner deleted")

func setupErr(msg string) error { return fmt.Errorf("%w: %s", errSetup, msg) }

func (e *Engine) source(ctx context.Context, r *store.Run) (Source, error) {
	if r.Mode == store.ModePassive {
		if e.Bot == nil {
			return nil, setupErr("passive run needs bot mode")
		}
		u, err := e.Store.GetPassiveUser(ctx, r.AccountID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, errOwnerGone
		}
		if err != nil {
			return nil, err
		}
		return &followSource{e: e, u: u, c: e.Bot}, nil
	}
	acc, err := e.Store.GetAccount(ctx, r.AccountID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errOwnerGone
	}
	if err != nil {
		return nil, err
	}
	// the token that last worked (one per device, store.BestToken)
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
	hs := &htlSource{e: e, acc: acc, tok: tk, hash: store.TokenHash(tok)}
	switch acc.API {
	case "", store.APIMisskey:
		hs.c = mkreader.New(e.NewClient(acc.Host, tok))
		return hs, nil
	case store.APIMastodon:
		hs.c = mdreader.New(e.NewMastodon(acc.Host, tok))
		return hs, nil
	}
	return nil, setupErr("unknown api " + acc.API)
}

// ---- active: the user's own home timeline ----

type htlSource struct {
	e    *Engine
	acc  *store.Account
	c    fedi.Reader
	tok  *store.AccountToken // the token c reads with
	hash string              // its store.TokenHash
}

func (s *htlSource) Mode() string                        { return store.ModeActive }
func (s *htlSource) Reader() fedi.Reader                 { return s.c }
func (s *htlSource) CacheHost() string                   { return s.acc.Host }
func (s *htlSource) Owner() string                       { return "@" + s.acc.Username + "@" + s.acc.Host }
func (s *htlSource) FirstState() string                  { return store.StateFetching }
func (s *htlSource) Policy(base norm.Policy) norm.Policy { return base }

// Lang follows the user's own language setting (Misskey i.lang,
// Mastodon source.language).
func (s *htlSource) Lang(ctx context.Context) (string, error) {
	me, err := s.c.Me(ctx)
	if err != nil {
		return "", err
	}
	return LangOf(&me.Lang), nil
}

func (s *htlSource) Fetch(ctx context.Context, r *store.Run) (bool, error) {
	switch r.State {
	case store.StateFetching:
		return true, s.e.stepFetch(ctx, s.c, r)
	case store.StateMentions:
		return true, s.e.stepMentions(ctx, s.c, r)
	}
	return false, nil
}

// Deliver sends the summary DM. Moving last_until_ms is stepDeliver's job.
func (s *htlSource) Deliver(ctx context.Context, r *store.Run, res *Result, link string) error {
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

// canonAcct turns "@user" / "@user@host" seen from server local into
// "user@host" (lowercase).
func canonAcct(author, local string) string { return mute.Canon(author, local) }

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
