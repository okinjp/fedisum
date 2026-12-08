package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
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

	acc  *store.Account      // the source's account
	tok  *store.AccountToken // the token Reader reads with (nil when setup failed)
	hash string              // its store.TokenHash
	// setupErr is why this source cannot be read at all (no
	// token, undecryptable token, unknown API): Reader is nil
	// and fetching marks the source failed at once, so a group
	// run goes on with the other accounts (partial success).
	setupErr string
}

// readerFor builds the Reader an account's token reads with.
func (e *Engine) readerFor(acc *store.Account, tok string) (fedi.Reader, error) {
	switch acc.API {
	case "", store.APIMisskey:
		return mkreader.New(e.NewClient(acc.Host, tok)), nil
	case store.APIMastodon:
		return mdreader.New(e.NewMastodon(acc.Host, tok)), nil
	}
	return nil, setupErr("unknown api " + acc.API)
}

// specForAccount builds one account's home-timeline spec for a
// group run. A token that cannot be had or opened does not fail
// the run: the spec carries setupErr and fetching records the
// source as failed (partial success).
func (e *Engine) specForAccount(ctx context.Context, acc *store.Account) sourceSpec {
	sp := sourceSpec{Key: "acc:" + acc.ID, AccountID: acc.ID, Kind: store.SourceHTL,
		Label: "@" + acc.Username + "@" + acc.Host, CacheHost: acc.Host,
		Guarantee: min(1000, e.Opt.MaxNotes), FetchCap: e.Opt.MaxNotes, acc: acc}
	tk, err := e.Store.BestToken(ctx, acc.ID)
	if err != nil {
		sp.setupErr = "no usable token for " + sp.Label
		return sp
	}
	tok, err := e.Box.Open(tk.TokenEnc)
	if err != nil {
		sp.setupErr = "token decrypt failed for " + sp.Label
		return sp
	}
	rd, err := e.readerFor(acc, tok)
	if err != nil {
		sp.setupErr = err.Error()
		return sp
	}
	sp.Reader, sp.tok, sp.hash = rd, tk, store.TokenHash(tok)
	return sp
}

// source builds the run's runSource: the account, the token that last
// worked (one per device, store.BestToken), and the source specs the
// run's target calls for. A group run's account is the group's
// owner (the DM and the quota are theirs); its specs are every
// current member's home timeline. Members who left after the run
// started are still read while their token works (the run keeps
// the sources it started with, run_sources); a member who joined
// after is not in this run.
func (e *Engine) source(ctx context.Context, r *store.Run) (*runSource, error) {
	acc, err := e.Store.GetAccount(ctx, r.AccountID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errOwnerGone
	}
	if err != nil {
		return nil, err
	}
	if r.Target == store.TargetGroup {
		return e.groupSource(ctx, r, acc)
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
	rd, err := e.readerFor(acc, tok)
	if err != nil {
		return nil, err
	}
	hs.c = rd
	specs, err := e.specsFor(r, acc, hs.c)
	if err != nil {
		return nil, err
	}
	for i := range specs {
		specs[i].acc, specs[i].tok, specs[i].hash = acc, tk, hs.hash
	}
	hs.specs = specs
	return hs, nil
}

// groupSource builds a group run's specs from the run_sources
// rows it started with (falling back to the current members for
// a run created without rows), resolving each member account.
func (e *Engine) groupSource(ctx context.Context, r *store.Run, owner *store.Account) (*runSource, error) {
	hs := &runSource{e: e, acc: owner}
	if r.GroupID != "" {
		if g, err := e.Store.GetGroup(ctx, r.GroupID); err == nil {
			hs.group = g
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		// a dissolved group (last member left mid-run) leaves
		// the run to its recorded sources; the owner account
		// still receives the DM
	}
	rows, err := e.Store.RunSources(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	var accountIDs []string
	seen := map[string]bool{}
	for _, rs := range rows {
		if !seen[rs.AccountID] {
			seen[rs.AccountID] = true
			accountIDs = append(accountIDs, rs.AccountID)
		}
	}
	if len(accountIDs) == 0 && hs.group != nil {
		members, err := e.Store.GroupMembers(ctx, hs.group.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			accountIDs = append(accountIDs, m.Account.ID)
			hs.members = append(hs.members, m)
		}
	}
	// owner first, then the recorded order
	sort.SliceStable(accountIDs, func(i, j int) bool {
		return accountIDs[i] == owner.ID && accountIDs[j] != owner.ID
	})
	for _, id := range accountIDs {
		macc := owner
		if id != owner.ID {
			var err error
			macc, err = e.Store.GetAccount(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				// the member unregistered mid-run: that source
				// fails, the rest go on
				hs.specs = append(hs.specs, sourceSpec{Key: "acc:" + id, AccountID: id,
					Kind: store.SourceHTL, Label: "削除されたアカウント",
					Guarantee: min(1000, e.Opt.MaxNotes), FetchCap: e.Opt.MaxNotes,
					setupErr: "account deleted"})
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		hs.specs = append(hs.specs, e.specForAccount(ctx, macc))
	}
	if len(hs.specs) == 0 {
		return nil, setupErr("group run without members")
	}
	// c / tok / hash mirror the owner's spec (or the first
	// readable one) for the steps that read as one account
	for i := range hs.specs {
		if hs.specs[i].Reader != nil && (hs.c == nil || hs.specs[i].AccountID == owner.ID) {
			hs.c, hs.tok, hs.hash = hs.specs[i].Reader, hs.specs[i].tok, hs.specs[i].hash
		}
	}
	if hs.members == nil && hs.group != nil {
		if members, err := e.Store.GroupMembers(ctx, hs.group.ID); err == nil {
			hs.members = members
		}
	}
	return hs, nil
}

// specsFor builds the source specs of a single-account run from its
// target.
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
		return nil, setupErr("group specs come from groupSource")
	default: // htl
		return []sourceSpec{mk(store.SourceHTL, "ホーム")}, nil
	}
}

type runSource struct {
	e       *Engine
	acc     *store.Account // the run's account (a group's owner)
	c       fedi.Reader
	specs   []sourceSpec
	tok     *store.AccountToken // the token c reads with
	hash    string              // its store.TokenHash
	group   *store.Group        // group runs only (nil when dissolved)
	members []store.GroupMember // group runs only, current members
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
// Mastodon source.language). A group run asks each readable
// member in turn (owner first): one member's dead token does not
// stop the summary's language from being decided.
func (s *runSource) Lang(ctx context.Context) (string, error) {
	var lastErr error
	for i := range s.specs {
		if s.specs[i].Reader == nil {
			continue
		}
		me, err := s.specs[i].Reader.Me(ctx)
		if err != nil {
			lastErr = err
			continue
		}
		return LangOf(&me.Lang), nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	if s.c == nil {
		return "", setupErr("no readable source")
	}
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
		return true, s.e.stepMentions(ctx, s, r)
	}
	return false, nil
}

// Deliver sends the summary DM. Moving last_until_ms is stepDeliver's job.
func (s *runSource) Deliver(ctx context.Context, r *store.Run, res *Result, link string) error {
	e := s.e
	body := fmt.Sprintf("%s\n(%d件中%d件を要約) %s", dmText(res.Headline, res, link), res.Stats.Fetched, res.Stats.Summarized, link)
	for _, ss := range res.Sources {
		if ss.Failed {
			body += "\n(" + ss.Label + "の取得に失敗したため、一部だけのまとめになっています)"
			break
		}
	}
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

// sourceFetchError is one source's timeline fetch failing in a
// multi-source run. The run does not fail whole for it: the source
// is retried a few times, then marked failed and the run goes on
// with the other sources (partial success, no quota refund). Only
// when every source has failed does the run fail (and refund).
type sourceFetchError struct {
	key string
	err error
	// fatal: retrying cannot heal it (no token, deleted
	// account): mark the source failed at once.
	fatal bool
}

func (e *sourceFetchError) Error() string { return "source " + e.key + ": " + e.err.Error() }
func (e *sourceFetchError) Unwrap() error { return e.err }

// sourceFetchAttempts is how many consecutive failures of one
// source are retried before it is marked failed. A client refusal
// (4xx, e.g. a missing permission for the local timeline) is not
// retried: it will not heal by waiting.
const sourceFetchAttempts = 3

func (e *Engine) handleSourceFetchErr(ctx context.Context, r *store.Run, src *runSource, sfe *sourceFetchError) error {
	// A revoked token (401) in a multi-source run is that
	// source's failure, not the run's: drop the token and retry
	// the source with another device's when one is left (each
	// retry drops one token, so this ends); with none left the
	// source is marked failed below and the run goes on without
	// it. The member account is not deleted for it: re-logging
	// in restores it, and the summary says whose part is missing.
	if fedi.IsTokenRevoked(sfe.err) {
		if sp := src.spec(sfe.key); sp != nil && sp.tok != nil {
			left, err := e.Store.DropToken(ctx, sp.tok)
			if err != nil {
				return err
			}
			if left > 0 {
				e.Log.Info("source token rejected (401); dropped, trying another", "run", r.ID, "source", sfe.key)
				return e.Store.Advance(ctx, r.ID, store.StateFetching, nil, store.Now())
			}
		}
	}
	if !sfe.fatal && !fedi.IsTokenRevoked(sfe.err) && !isClientRefusal(sfe.err) && r.Attempts+1 < sourceFetchAttempts {
		backoff := time.Duration(30<<r.Attempts) * time.Second
		e.Log.Warn("source fetch failed; retrying", "run", r.ID, "source", sfe.key, "err", sfe.err)
		_, err := e.Store.Fail(ctx, r.ID, sfe.Error(), time.Now().Add(backoff).UnixMilli(), 100)
		return err
	}
	rows, err := e.Store.RunSources(ctx, r.ID)
	if err != nil {
		return err
	}
	anyDone, anyLeft := false, false
	for i := range rows {
		if rows[i].SourceKey == sfe.key {
			rows[i].State = store.SourceFailed
			rows[i].Error = sql.NullString{String: store.ClipError(sfe.err.Error()), Valid: true}
			if err := e.Store.UpdateRunSource(ctx, rows[i]); err != nil {
				return err
			}
			continue
		}
		switch rows[i].State {
		case store.SourceDone:
			anyDone = true
		case store.SourcePending, store.SourceFetching:
			anyLeft = true
		}
	}
	e.Log.Warn("source fetch failed; continuing without it", "run", r.ID, "source", sfe.key, "err", sfe.err)
	next := time.Now().Add(e.Opt.PageDelay).UnixMilli()
	switch {
	case anyLeft:
		return e.Store.Advance(ctx, r.ID, store.StateFetching, nil, next)
	case anyDone:
		return e.Store.Advance(ctx, r.ID, store.StateMentions, nil, next)
	default: // every source failed: the run fails and refunds
		failed, err := e.Store.Fail(ctx, r.ID, sfe.Error(), store.Now(), 1)
		if err != nil {
			return err
		}
		if failed {
			e.notifyFailed(ctx, r.ID, msgFailed)
		}
		return nil
	}
}
