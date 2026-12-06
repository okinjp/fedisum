package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/fedi/mkreader"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// followSource is passive mode: no user token. The bot account, on its own
// server only, lists whom the requester follows (users/following) and reads
// each followee's notes in the period (users/notes), which approximates the
// requester's home timeline. Remote servers are never contacted directly, so
// remote followees contribute only notes that reached the bot's server, and
// for a remote requester the bot's server knows only some of their follows.
type followSource struct {
	e *Engine
	u *store.PassiveUser
	c *misskey.Client // the bot account
}

func (s *followSource) Mode() string        { return store.ModePassive }
func (s *followSource) Reader() fedi.Reader { return mkreader.New(s.c) }
func (s *followSource) CacheHost() string   { return s.c.Host }
func (s *followSource) Owner() string       { return "@" + s.u.Username + "@" + s.u.Host }
func (s *followSource) FirstState() string  { return store.StateFollowing }

// Lang: passive runs have no user token to read i.lang; the operator's
// passive language is used.
func (s *followSource) Lang(context.Context) (string, error) { return s.e.Opt.PassiveLang, nil }

// Policy: passive runs summarize public and home notes only. Followers-only
// notes the bot happens to see are never included, even with a local LLM.
func (s *followSource) Policy(base norm.Policy) norm.Policy {
	base.IncludeFollowers = false
	return base
}

func (s *followSource) Fetch(ctx context.Context, r *store.Run) (bool, error) {
	switch r.State {
	case store.StateFollowing:
		return true, s.stepFollowing(ctx, r)
	case store.StateFolloweeNotes:
		return true, s.stepFolloweeNotes(ctx, r)
	}
	return false, nil
}

// stepFollowing reads one users/following page (newest follows first).
func (s *followSource) stepFollowing(ctx context.Context, r *store.Run) error {
	e := s.e
	cursor := ""
	if r.Cursor.Valid {
		cursor = r.Cursor.String
	}
	if cursor == "" {
		// Before the first page, re-check the requester's
		// followingVisibility: the setting is honored even when the
		// server would return the list anyway (some do not enforce
		// it). This catches a setting changed after the mention, a
		// failed lookup in bot.startPassive, and runs queued by an
		// older version. A failed re-check is an error (retry)
		// rather than reading the list unjudged; an empty setting
		// value cannot be judged, so the server's own enforcement
		// (FORBIDDEN below) decides.
		us, err := s.c.UsersShow(ctx, []string{s.u.BotUserID})
		if err != nil {
			return err
		}
		if len(us) != 1 {
			return fmt.Errorf("passive: requester lookup returned %d users", len(us))
		}
		if us[0].FollowingHidden() {
			return s.refuse(ctx, r, "following hidden",
				"フォロー一覧が公開されていないため、登録なしの簡易まとめは作れませんでした。登録すると、あなた自身のホームタイムラインからまとめを作れます: ")
		}
	}
	page, err := s.c.UsersFollowing(ctx, s.u.BotUserID, cursor, 100)
	if err != nil {
		if misskey.IsForbidden(err) {
			return s.refuse(ctx, r, "following hidden",
				"フォロー一覧が公開されていないため、登録なしの簡易まとめは作れませんでした。登録すると、あなた自身のホームタイムラインからまとめを作れます: ")
		}
		return err
	}
	var batch []store.Followee
	for _, f := range page {
		u := misskey.User{ID: f.FolloweeID}
		if f.Followee != nil {
			u = *f.Followee
		}
		if u.ID == "" {
			continue
		}
		fe := store.Followee{UserID: u.ID, Acct: u.Acct(), IsLocal: u.Host == nil || *u.Host == ""}
		nobot := norm.HasNoBot(u.Description)
		switch {
		case u.IsBot:
			fe.Skip.String, fe.Skip.Valid = norm.ExcludedBot, true
		case nobot:
			fe.Skip.String, fe.Skip.Valid = norm.ExcludedNoBot, true
		}
		if u.Description != nil { // followee is UserDetailed: prime the #nobot cache
			if err := e.Store.PutAuthor(ctx, s.CacheHost(), u.ID, nobot); err != nil {
				return err
			}
		}
		batch = append(batch, fe)
	}
	// newest follows first, up to MaxFollowing (followees stored by an
	// earlier run of this same page do not count twice)
	total, full, err := e.Store.PutFolloweesUpTo(ctx, r.ID, batch, e.Opt.MaxFollowing)
	if err != nil {
		return err
	}
	next := time.Now().Add(e.Opt.PageDelay).UnixMilli()
	// users/following has no allowPartial (DB query with LIMIT): a short page is the last.
	if full || len(page) < 100 || (cursor != "" && page[len(page)-1].ID == cursor) {
		if total == 0 {
			return s.refuse(ctx, r, "no visible followees",
				"このサーバーから見えるあなたのフォローがないため、登録なしの簡易まとめは作れませんでした(他のサーバーのアカウントの場合、このサーバーが把握しているフォローだけが対象です)。登録すると、あなた自身のホームタイムラインからまとめを作れます: ")
		}
		return e.Store.Advance(ctx, r.ID, store.StateFolloweeNotes, nil, next)
	}
	last := page[len(page)-1].ID
	return e.Store.Advance(ctx, r.ID, store.StateFollowing, &last, next)
}

// stepFolloweeNotes reads one users/notes page of one followee. The goal is
// the newest MaxNotes notes of the period across all followees (as a home
// timeline would show them), not "followees in follow order until full":
//
//  1. every followee's first page (newest first) is read once;
//  2. after that, the next page always comes from the pending followee whose
//     frontier (timeline time of the last note read from them) is newest:
//     a k-way merge over the followees' newest-first streams;
//  3. once MaxNotes notes are stored and every pending frontier is no newer
//     than the MaxNotes-th newest stored note, no further page can add a
//     note that would be kept, so paging stops.
//
// After each page, notes beyond the newest MaxNotes are deleted (the cut-off
// only moves newer as pages come in, so a deleted note could never have been
// kept). Progress (cursor, frontier, state) is kept per followee, so a crash
// or a 429 resumes exactly where it stopped. One step = one API call.
func (s *followSource) stepFolloweeNotes(ctx context.Context, r *store.Run) error {
	e := s.e
	f, err := e.Store.NextFollowee(ctx, r.ID)
	if errors.Is(err, store.ErrNotFound) {
		return s.endFolloweeNotes(ctx, r)
	}
	if err != nil {
		return err
	}
	if f.FrontierMs.Valid { // phase 2: stop when nothing newer can come
		kth, full, err := e.Store.NthNewest(ctx, r.ID, "tl", e.Opt.MaxNotes)
		if err != nil {
			return err
		}
		if full && f.FrontierMs.Int64 <= kth {
			if err := e.Store.CloseFollowees(ctx, r.ID); err != nil {
				return err
			}
			return s.endFolloweeNotes(ctx, r)
		}
	}
	next := time.Now().Add(e.Opt.PageDelay).UnixMilli()
	notes, err := s.c.UserNotes(ctx, f.UserID, r.SinceMs, r.UntilMs, f.Cursor.String, 100)
	if err != nil {
		if misskey.IsClientError(err) {
			// one followee refused with a 4xx (suspended, deleted ...): skip
			// them. 5xx, timeouts and 429 are retried (the step fails or is
			// deferred), so a server hiccup does not drop a followee.
			e.Log.Info("passive: users/notes refused", "run", r.ID, "user", f.UserID, "err", err)
			if err := e.Store.UpdateFollowee(ctx, r.ID, f.UserID, store.FolloweeError, nil, nil, 0); err != nil {
				return err
			}
			return e.Store.Advance(ctx, r.ID, store.StateFolloweeNotes, nil, next)
		}
		return err
	}
	var batch []tlNote
	done := mkreader.LastPage(notes, f.Cursor.String)
	for _, n := range notes { // newest first; the period is [since, until)
		ms := n.CreatedAt.UnixMilli()
		if ms < r.SinceMs {
			done = true
			break
		}
		if ms >= r.UntilMs {
			continue
		}
		nn, ok := norm.FromNote(s.c, n)
		if !ok {
			continue
		}
		batch = append(batch, tlNote{nn, ms})
	}
	if err := e.putTL(ctx, r.ID, batch); err != nil {
		return err
	}
	state, cursor, frontier := store.FolloweeDone, (*string)(nil), (*int64)(nil)
	if len(notes) > 0 {
		last := notes[len(notes)-1]
		ms := last.CreatedAt.UnixMilli()
		frontier = &ms
		if !done {
			id := last.ID
			state, cursor = store.FolloweePending, &id
		}
	}
	if err := e.Store.UpdateFollowee(ctx, r.ID, f.UserID, state, cursor, frontier, len(batch)); err != nil {
		return err
	}
	if _, err := e.Store.KeepNewest(ctx, r.ID, "tl", e.Opt.MaxNotes); err != nil {
		return err
	}
	return e.Store.Advance(ctx, r.ID, store.StateFolloweeNotes, nil, next)
}

func (s *followSource) endFolloweeNotes(ctx context.Context, r *store.Run) error {
	if _, err := s.e.Store.KeepNewest(ctx, r.ID, "tl", s.e.Opt.MaxNotes); err != nil {
		return err
	}
	return s.e.Store.Advance(ctx, r.ID, store.StateScreening, nil, 0)
}

// refuse tells the requester why no passive summary can be made, offers the
// registration link, and ends the run (failed, with reason) without retry.
// The DM goes through the run's single DM slot, so a retry after a crash
// does not send it twice. A refused run does not count toward the daily cap.
func (s *followSource) refuse(ctx context.Context, r *store.Run, reason, msg string) error {
	if err := s.e.dmOnce(ctx, r, msg+RegisterURL(s.e.Opt.BaseURL, s.u.Host, "")); err != nil && !misskey.SendUnknown(err) {
		return err
	}
	_, err := s.e.Store.Fail(ctx, r.ID, reason, store.Now(), 1)
	return err
}

func (s *followSource) Coverage(ctx context.Context, r *store.Run) (*Coverage, error) {
	st, err := s.e.Store.FolloweeStats(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	c := &Coverage{FollowingCount: -1, Followees: st.Total, Local: st.Local, Remote: st.Remote,
		Fetched: st.Fetched, Skipped: st.Skipped, Errors: st.Errors,
		Truncated: st.Total >= s.e.Opt.MaxFollowing, MaxFollowing: s.e.Opt.MaxFollowing}
	if s.u.FollowingCount.Valid {
		c.FollowingCount = int(s.u.FollowingCount.Int64)
	}
	return c, nil
}

// Deliver replies to the mention with the summary, the coverage, and the
// registration link; the post list page needs registration (mute filtering).
func (s *followSource) Deliver(ctx context.Context, r *store.Run, res *Result, link string) error {
	e := s.e
	var b strings.Builder
	b.WriteString(e.Opt.NotifyHeader + "(登録なしの簡易モード・直近" + PeriodLabel(time.Duration(r.UntilMs-r.SinceMs)*time.Millisecond) + "): ")
	b.WriteString(dmText(res.Headline, res, link))
	b.WriteString("\n")
	b.WriteString(CoverageLine(res))
	b.WriteString("\n投稿リストの閲覧には登録が必要です(あなたのミュート・ブロック・ミュートワードを反映して表示します): ")
	b.WriteString(RegisterURL(e.Opt.BaseURL, s.u.Host, "/s/"+r.PublicID.String))
	return e.botDM(ctx, r, b.String())
}

// CoverageLine summarizes a passive result's coverage in one line.
func CoverageLine(res *Result) string {
	c := res.Coverage
	if c == nil {
		return fmt.Sprintf("(%d件中%d件を要約)", res.Stats.Fetched, res.Stats.Summarized)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "(フォロー%d人", c.Followees)
	if c.FollowingCount > c.Followees {
		fmt.Fprintf(&b, "/プロフィール上%d人", c.FollowingCount)
	}
	fmt.Fprintf(&b, "[このサーバー%d・他サーバー%d]のうち%d人のノート%d件中%d件を要約", c.Local, c.Remote, c.Fetched, res.Stats.Fetched, res.Stats.Summarized)
	if c.Truncated {
		fmt.Fprintf(&b, "。フォローは新しい順に%d人まで", c.MaxFollowing)
	}
	if res.Stats.Truncated {
		b.WriteString("。ノート数の上限に達したため一部のみ")
	}
	b.WriteString("。他サーバーの人のノートは、このサーバーに届いたものだけが対象です)")
	return b.String()
}

// FilterNotes removes the note refs hide reports true for, from topics,
// notable and mentions. A topic whose notes are all hidden is removed with
// them (its summary is about those notes). It returns how many note refs and
// topics were removed.
func (res *Result) FilterNotes(hide func(NoteRef) bool) (notes, topics int) {
	var keptTopics []Topic
	for _, t := range res.Topics {
		var kept []NoteRef
		for _, n := range t.Notes {
			if hide(n) {
				notes++
				continue
			}
			kept = append(kept, n)
		}
		if len(t.Notes) > 0 && len(kept) == 0 {
			topics++
			continue
		}
		t.Notes = kept
		keptTopics = append(keptTopics, t)
	}
	res.Topics = keptTopics
	var keptNotable []Notable
	for _, n := range res.Notable {
		if hide(n.Note) {
			notes++
			continue
		}
		keptNotable = append(keptNotable, n)
	}
	res.Notable = keptNotable
	var keptMentions []NoteRef
	for _, m := range res.Mentions {
		if hide(m) {
			notes++
			continue
		}
		keptMentions = append(keptMentions, m)
	}
	res.Mentions = keptMentions
	return notes, topics
}
