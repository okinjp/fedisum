package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Group runs (docs/GROUP_DESIGN.md, docs/COMMON_COMPONENTS_DESIGN.md
// §4-5 stage 4): one person's several accounts, each member's
// chosen timelines (home / local / both, group_members.target)
// sources of one run — accounts on different servers can each
// bring their local timeline. The run's account is the group's
// owner (quota, bot DM); every member may view the summary. The
// total cap is max_notes × sources (conversation units), each
// source guaranteed min(1000, max_notes), the weight is the
// source count, and one source failing is a partial success.
// There is no cap on the member count; what grows with it is
// serial fetching time and LLM volume, both proportional to
// the weight.
//
// The mute union: every member's mute list applies to every
// source. The lists are fetched at screening, once per run, kept
// in this process's memory only and never stored (muteUnion). Reading them needs the mute-list permission,
// which only the group-linking login asks for (settings_json
// "mutes_ok" records that an account's last login asked); a
// member without it is named in the summary's warnings instead
// of being silently skipped, and the group page shows the same
// with a re-authorization path. Word mutes are not part of the
// union (Mastodon filters already arrive as `filtered`).

// warn records a user-facing warning on the run (a partial
// failure the summary page must say out loud: a mute list that
// could not be read, an account's mentions that failed). Stored
// as a run_notes row of kind "warn", keyed by the text's hash so
// re-running a step does not duplicate it; finish reads them
// into Result.Warnings and retention deletes the rows with the
// other intermediate data.
func (e *Engine) warn(ctx context.Context, runID, text string) {
	sum := sha256.Sum256([]byte(text))
	id := hex.EncodeToString(sum[:8])
	j, _ := json.Marshal(map[string]string{"text": text})
	err := e.Store.PutNotes(ctx, runID, []store.RunNote{
		{NoteID: id, Kind: "warn", CreatedMs: store.Now(), NormJSON: string(j)},
	})
	if err != nil {
		e.Log.Warn("record run warning", "run", runID, "err", err)
	}
}

// warnings reads the run's recorded warnings, oldest first.
func (e *Engine) warnings(ctx context.Context, runID string) []string {
	rows, err := e.Store.Notes(ctx, runID, "warn")
	if err != nil {
		return nil
	}
	var out []string
	for _, rn := range rows {
		var w struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(rn.NormJSON), &w) == nil && w.Text != "" {
			out = append(out, w.Text)
		}
	}
	return out
}

// MutesOK reports whether the account's last login asked for the
// mute-list permission (settings_json "mutes_ok", set by the
// web layer's linking / re-authorization login, cleared by a
// plain login whose token may not carry it).
func MutesOK(a *store.Account) bool {
	if a == nil {
		return false
	}
	var st struct {
		MutesOK bool `json:"mutes_ok"`
	}
	_ = json.Unmarshal([]byte(a.SettingsJSON), &st)
	return st.MutesOK
}

// SetMutesOK records the mute-permission state on the account,
// keeping the rest of its settings.
func SetMutesOK(ctx context.Context, st *store.Store, acc *store.Account, ok bool) error {
	blob := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(acc.SettingsJSON), &blob)
	blob["mutes_ok"], _ = json.Marshal(ok)
	out, _ := json.Marshal(blob)
	if err := st.SetSettingsJSON(ctx, acc.ID, string(out)); err != nil {
		return err
	}
	acc.SettingsJSON = string(out)
	return nil
}

func (e *Engine) setMutesOK(ctx context.Context, acc *store.Account, ok bool) {
	if err := SetMutesOK(ctx, e.Store, acc, ok); err != nil {
		e.Log.Warn("record mutes_ok", "account", acc.ID, "err", err)
	}
}

// muteListTTL bounds how long mute lists stay in memory: a run's
// lists (a run lives at most max_run_hours, 24 h by default) and an
// account's last complete list kept as the fallback.
const muteListTTL = 24 * time.Hour

// runMuteLists are one run's member mute lists, by account id.
type runMuteLists struct {
	lists map[string][]string
	at    time.Time
}

// lastMuteList is an account's last complete mute list.
type lastMuteList struct {
	keys []string
	at   time.Time
}

// runMuteList returns the list already resolved for the account in
// this run, sweeping entries past muteListTTL.
func (e *Engine) runMuteList(runID, accountID string) ([]string, bool) {
	e.mutesMu.Lock()
	defer e.mutesMu.Unlock()
	now := e.clock()
	for id, rm := range e.runMutes {
		if now.Sub(rm.at) > muteListTTL {
			delete(e.runMutes, id)
		}
	}
	for id, lm := range e.lastMutes {
		if now.Sub(lm.at) > muteListTTL {
			delete(e.lastMutes, id)
		}
	}
	rm := e.runMutes[runID]
	if rm == nil {
		return nil, false
	}
	l, ok := rm.lists[accountID]
	return l, ok
}

// keepRunMuteList records the list the run uses for the account
// (complete: also as the account's last complete list).
func (e *Engine) keepRunMuteList(runID, accountID string, keys []string, complete bool) {
	e.mutesMu.Lock()
	defer e.mutesMu.Unlock()
	now := e.clock()
	if e.runMutes == nil {
		e.runMutes = map[string]*runMuteLists{}
	}
	rm := e.runMutes[runID]
	if rm == nil {
		rm = &runMuteLists{lists: map[string][]string{}, at: now}
		e.runMutes[runID] = rm
	}
	rm.lists[accountID] = keys
	if complete {
		if e.lastMutes == nil {
			e.lastMutes = map[string]lastMuteList{}
		}
		e.lastMutes[accountID] = lastMuteList{keys: keys, at: now}
	}
}

// lastMuteListOf is the account's last complete list in memory.
func (e *Engine) lastMuteListOf(accountID string) ([]string, bool) {
	e.mutesMu.Lock()
	defer e.mutesMu.Unlock()
	lm, ok := e.lastMutes[accountID]
	if !ok || e.clock().Sub(lm.at) > muteListTTL {
		return nil, false
	}
	return lm.keys, true
}

// dropRunMutes forgets a run's lists (its deciding screening pass
// is done).
func (e *Engine) dropRunMutes(runID string) {
	e.mutesMu.Lock()
	defer e.mutesMu.Unlock()
	delete(e.runMutes, runID)
}

// muteUnion returns the union of every member's mute list as
// AuthorKeys. Each member's list is fetched once per run (pages
// Opt.MutePacing apart) and kept in this process's memory for the
// run's later screening passes; nothing is stored in the database.
//
//   - A member whose token never asked for the permission is
//     warned about by name and left out (their own timeline already
//     had their mutes applied by their server; what is missing is
//     only the cross-account part).
//   - A list that cannot be read is never silently left out. With
//     the account's last complete list in memory (an earlier run of
//     this process, at most muteListTTL old), that list is used and
//     the summary says so. Without one, a refused permission is
//     treated as not re-authorized (warned, left out, as above), and
//     any other failure (429, 5xx, network) returns the error: the
//     screening step waits and retries (a 429 after its Retry-After)
//     instead of going on without that member's mutes.
//   - A list longer than the pages read (fedi.ErrMutesTruncated) is
//     used as read, joined with the last complete list if any, and
//     the summary says it is incomplete.
func (e *Engine) muteUnion(ctx context.Context, src *runSource, r *store.Run) (map[string]bool, error) {
	union := map[string]bool{}
	seen := map[string]bool{} // one account may bring two sources
	add := func(keys []string) {
		for _, k := range keys {
			union[k] = true
		}
	}
	for i := range src.specs {
		sp := &src.specs[i]
		if sp.Reader == nil || sp.acc == nil || seen[sp.AccountID] {
			continue // the failed source is already reported
		}
		seen[sp.AccountID] = true
		if keys, ok := e.runMuteList(r.ID, sp.AccountID); ok {
			add(keys)
			continue
		}
		if !MutesOK(sp.acc) {
			e.warn(ctx, r.ID, sp.Acct+" のミュートは、権限の再認可がまだのため、他のアカウント分への適用に入っていません(グループ画面から再認可できます)")
			e.keepRunMuteList(r.ID, sp.AccountID, nil, false)
			continue
		}
		keys, err := sp.Reader.Mutes(ctx)
		if errors.Is(err, fedi.ErrMutesTruncated) {
			if last, ok := e.lastMuteListOf(sp.AccountID); ok {
				keys = append(keys, last...)
			}
			e.warn(ctx, r.ID, sp.Acct+" のミュート一覧が長く、全部は読めなかったため、読めた分だけを他のアカウント分に適用しています")
			e.keepRunMuteList(r.ID, sp.AccountID, keys, false)
			add(keys)
			continue
		}
		if err == nil {
			e.keepRunMuteList(r.ID, sp.AccountID, keys, true)
			add(keys)
			continue
		}
		e.Log.Warn("mute list", "run", r.ID, "account", sp.Acct, "err", err)
		auth := fedi.IsAuthError(err)
		if auth {
			e.setMutesOK(ctx, sp.acc, false)
		}
		if last, ok := e.lastMuteListOf(sp.AccountID); ok {
			if auth {
				e.warn(ctx, r.ID, sp.Acct+" のミュート一覧を読めなかったため、前回読めた一覧を他のアカウント分に適用しています(グループ画面から再認可してください)")
			} else {
				e.warn(ctx, r.ID, sp.Acct+" のミュート一覧の取得に失敗したため、前回読めた一覧を他のアカウント分に適用しています")
			}
			e.keepRunMuteList(r.ID, sp.AccountID, last, false)
			add(last)
			continue
		}
		if auth {
			e.warn(ctx, r.ID, sp.Acct+" のミュート一覧を読めなかったため、他のアカウント分への適用に入っていません(グループ画面から再認可してください)")
			e.keepRunMuteList(r.ID, sp.AccountID, nil, false)
			continue
		}
		// fail closed: the step waits and tries again (the lists
		// already read this run are kept, so only this one is)
		return nil, fmt.Errorf("mute list of %s: %w", sp.Acct, err)
	}
	return union, nil
}

// mutedByUnion reports whether the note's author or a renoter
// is in the mute union. Accts are read as the representative
// source's server shows them, so a missing host is that host.
func mutedByUnion(n norm.NormNote, sourceHost string, union map[string]bool) bool {
	if len(union) == 0 {
		return false
	}
	if union[norm.AuthorKey(n.Author, sourceHost)] {
		return true
	}
	for _, by := range n.RenotedBy {
		if union[norm.AuthorKey(by, sourceHost)] {
			return true
		}
	}
	return false
}

// mentionCursor is a group run's mentions progress, kept in the
// run's cursor column as JSON: which member account is being
// read, and that account's page cursor.
type mentionCursor struct {
	I int    `json:"i"`
	C string `json:"c,omitempty"`
}

// stepGroupMentions reads the members' mentions account by
// account (owner first), one page per step, for the separate
// mentions frame. The total cap is max_mentions + half of it
// per extra member (100 + 50×(N−1) at the default), shared
// evenly so a busy account cannot starve the others. One
// account failing is a warning, not the run's failure.
func (e *Engine) stepGroupMentions(ctx context.Context, src *runSource, r *store.Run) error {
	var cur mentionCursor
	if r.Cursor.Valid && r.Cursor.String != "" {
		_ = json.Unmarshal([]byte(r.Cursor.String), &cur)
	}
	// mentions are per account, however many timelines the
	// account brought: the first spec of each account reads them
	accts := accountSpecs(src.specs)
	n := len(accts)
	if cur.I >= n {
		return e.Store.Advance(ctx, r.ID, store.StateScreening, nil, 0)
	}
	sp := &accts[cur.I]
	totalCap := e.Opt.MaxMentions + e.Opt.MaxMentions/2*(n-1)
	perCap := (totalCap + n - 1) / n
	advance := func(next mentionCursor, delay bool) error {
		if next.I >= n {
			return e.Store.Advance(ctx, r.ID, store.StateScreening, nil, 0)
		}
		j, _ := json.Marshal(next)
		s := string(j)
		nextMs := int64(0)
		if delay {
			nextMs = time.Now().Add(e.Opt.PageDelay).UnixMilli()
		}
		return e.Store.Advance(ctx, r.ID, store.StateMentions, &s, nextMs)
	}
	if sp.Reader == nil {
		return advance(mentionCursor{I: cur.I + 1}, false)
	}
	page, err := sp.Reader.Mentions(ctx, cur.C)
	if err != nil {
		if _, limited := fedi.RetryAfter(err); limited {
			return err // wait, as a single-account run does
		}
		e.Log.Warn("group mentions", "run", r.ID, "account", sp.Acct, "err", err)
		if fedi.IsTokenRevoked(err) && sp.tok != nil {
			_, _ = e.Store.DropToken(ctx, sp.tok)
		}
		e.warn(ctx, r.ID, sp.Acct+" 宛てのメンションの取得に失敗したため、その分は含まれていません")
		return advance(mentionCursor{I: cur.I + 1}, false)
	}
	have, err := e.Store.CountSourceKindNotes(ctx, r.ID, mentionKey(sp.AccountID), "mention")
	if err != nil {
		return err
	}
	var batch []store.RunNote
	done := page.Last
	for _, it := range page.Items {
		ms := it.CreatedMs
		if ms < r.SinceMs || have+len(batch) >= perCap {
			done = true
			break
		}
		if ms >= r.UntilMs || it.Note == nil {
			continue
		}
		nn := *it.Note
		j, _ := json.Marshal(nn)
		batch = append(batch, store.RunNote{NoteID: nn.ID, SourceKey: mentionKey(sp.AccountID), Kind: "mention",
			CreatedMs: nn.CreatedMs, AuthorID: nn.AuthorID, NormJSON: string(j)})
	}
	if err := e.Store.PutNotes(ctx, r.ID, batch); err != nil {
		return err
	}
	if done {
		return advance(mentionCursor{I: cur.I + 1}, false)
	}
	return advance(mentionCursor{I: cur.I, C: page.Next}, true)
}

// mentionKey is a group mention row's source_key: the account,
// not a timeline (an account bringing both timelines still has
// one mentions frame).
func mentionKey(accountID string) string { return "acc:" + accountID }

// accountSpecs is the first spec of each account, in spec order.
func accountSpecs(specs []sourceSpec) []sourceSpec {
	seen := map[string]bool{}
	var out []sourceSpec
	for _, sp := range specs {
		if seen[sp.AccountID] {
			continue
		}
		seen[sp.AccountID] = true
		out = append(out, sp)
	}
	return out
}

// GroupSourceCount is how many timeline sources the members'
// targets make (both counts two): the group run's weight, and
// the daily reservation's weight plus the free slot.
func GroupSourceCount(members []store.GroupMember) int {
	n := 0
	for _, m := range members {
		n += len(store.MemberSourceKinds(m.Target))
	}
	return n
}

// ErrNoGroup: a group run was asked for by an account in no group.
var ErrNoGroup = errors.New("account is not in a group")

// GroupPeriod picks a group run's window: the last d when d > 0
// (explicit), else since the group's previous summary (its own
// last_until; the members' marks do not move), capped at
// MaxPeriodDays like ActivePeriod.
func GroupPeriod(g *store.Group, lim Limits, d time.Duration, until int64) Period {
	maxMs := int64(lim.MaxPeriodDays) * 86400 * 1000
	floor := until - maxMs
	p := Period{Until: until}
	switch {
	case d > 0:
		p.Kind, p.Since = store.PeriodExplicit, until-d.Milliseconds()
	case g.LastUntilMs.Valid:
		p.Kind, p.Since = store.PeriodSinceLast, g.LastUntilMs.Int64
	default:
		p.Kind, p.Since = store.PeriodFirst, floor
	}
	if maxMs > 0 && p.Since < floor {
		p.Since, p.Capped = floor, p.Kind != store.PeriodFirst
	}
	if p.Since >= p.Until {
		p.Since = p.Until - 60*1000
	}
	return p
}

// startGroupRun queues a group run for a's group. The run's
// account and quota owner are the group's owner; the weight is
// the source count (one slot per timeline read), secured at
// start (a daily group run counts the weight minus the free
// daily slot, reserved at setting time: store/reserve.go).
// Sources are the members' targets as they are now, recorded
// on the run.
func startGroupRun(ctx context.Context, st *store.Store, a *store.Account, lim Limits, p Period) (*store.Run, bool, error) {
	g, members, err := st.GroupOf(ctx, a.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, ErrNoGroup
	}
	if err != nil {
		return nil, false, err
	}
	return startGroupRunOf(ctx, st, g, members, lim, p)
}

// startGroupRunOf is startGroupRun with the group already loaded
// (the daily scheduler's path).
func startGroupRunOf(ctx context.Context, st *store.Store, g *store.Group, members []store.GroupMember, lim Limits, p Period) (*store.Run, bool, error) {
	if len(members) == 0 {
		return nil, false, ErrNoGroup
	}
	owner := members[0].Account
	for _, m := range members {
		if m.Account.ID == g.OwnerAccountID {
			owner = m.Account
		}
	}
	sources := GroupSourceCount(members)
	run := store.Run{ID: secret.RandomID(12), AccountID: owner.ID, SinceMs: p.Since, UntilMs: p.Until,
		TriggerKind: "web", OwnerKey: store.OwnerKey(owner.Host, owner.RemoteUserID),
		PeriodKind: p.Kind, NoQuota: p.Kind == store.PeriodDaily,
		Target: store.TargetGroup, GroupID: g.ID, Weight: sources}
	if p.Kind == store.PeriodDaily {
		run.TriggerKind = "daily"
		run.Weight = sources - 1 // the free daily slot covers one source
	}
	for _, m := range members {
		for _, kind := range store.MemberSourceKinds(m.Target) {
			run.Sources = append(run.Sources, store.RunSource{
				RunID: run.ID, SourceKey: groupSourceKey(m.Account.ID, kind), AccountID: m.Account.ID,
				Kind: kind, State: store.SourcePending})
		}
	}
	// owner first, as the specs are built
	sort.SliceStable(run.Sources, func(i, j int) bool {
		return run.Sources[i].AccountID == owner.ID && run.Sources[j].AccountID != owner.ID
	})
	return st.CreateRunOnce(ctx, run, lim.RunsPerDay)
}

// GroupLabel is a group's member list for display
// ("@a@x・@b@y"), owner first.
func GroupLabel(members []store.GroupMember) string {
	var parts []string
	for _, m := range members {
		parts = append(parts, fmt.Sprintf("@%s@%s", m.Account.Username, m.Account.Host))
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "・"
		}
		out += p
	}
	return out
}

// StartGroupDaily queues the group's daily summary over the last
// DailyWindow, over the members' chosen targets. The weight is
// sources-1 (the free daily slot covers one source), reserved
// at setting time on the owner's cap. The group's last_until
// does not move, as with any daily summary.
func StartGroupDaily(ctx context.Context, st *store.Store, g *store.Group, members []store.GroupMember, until int64) (*store.Run, bool, error) {
	p := Period{Since: until - DailyWindow.Milliseconds(), Until: until, Kind: store.PeriodDaily}
	return startGroupRunOf(ctx, st, g, members, Limits{}, p)
}
