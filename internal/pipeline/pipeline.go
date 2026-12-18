// Package pipeline runs the summary state machine one short, idempotent step
// at a time, persisting progress so a run can resume after any crash. The
// step granularity matches what a PHP request on shared hosting can do.
package pipeline

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/okinjp/fedisum/internal/apierr"
	"github.com/okinjp/fedisum/internal/fedi"
	"github.com/okinjp/fedisum/internal/llm"
	"github.com/okinjp/fedisum/internal/mastodon"
	"github.com/okinjp/fedisum/internal/mfm"
	"github.com/okinjp/fedisum/internal/misskey"
	"github.com/okinjp/fedisum/internal/norm"
	"github.com/okinjp/fedisum/internal/secret"
	"github.com/okinjp/fedisum/internal/store"
	"github.com/okinjp/fedisum/internal/zatsu"
)

type Options struct {
	MaxNotes     int           // per run, default 2000
	ChunkNotes   int           // max notes per map chunk; 0 = AutoChunkNotes(max_output_tokens of the map head)
	MaxMentions  int           // default 100
	PageDelay    time.Duration // between timeline pages, default 1s
	AuthorTTL    time.Duration // author_cache freshness, default 24h
	Policy       norm.Policy
	BaseURL      string // public base URL for summary links
	NotifyHeader string
	// Lease is how long a worker holds a run while running one of its steps
	// (default: 3 × the slowest provider timeout + 2 min, at least 10 min).
	Lease time.Duration
	// ExcerptChars is how much of each note's text a result keeps
	// (retention.excerpt_chars, default 40).
	ExcerptChars int
	// AllowPrivateHosts lifts the SSRF guard on Misskey / Mastodon connections
	// (allow_private_hosts config).
	AllowPrivateHosts bool
	// Parallel caps the map requests one step keeps in flight (the config's
	// "parallel"): 0 = derived from the providers (llm.Chain.Fanout), 1 = one
	// chunk per step as before 2026-12.
	Parallel int
	// MapStepWindow is how long one map step keeps starting requests
	// (default mapStepWindow); it then waits for the ones in flight and
	// ends, so other runs get their turn. Not a config key (tests shorten it).
	MapStepWindow time.Duration
	// MutePacing waits between the pages of a group member's mute
	// list (fedi.MutePacing: 0 = fedi.DefaultMutePageDelay). Not a
	// config key; tests inject the wait.
	MutePacing fedi.MutePacing
}

type Engine struct {
	// Bot posts replies for bot-triggered runs (nil when bot mode is off).
	Bot       *misskey.Client
	Store     *store.Store
	Box       *secret.Box
	LLM       *llm.Chain
	Opt       Options
	NewClient func(host, token string) *misskey.Client
	// NewMastodon builds the client for accounts with api=mastodon.
	NewMastodon func(host, token string) *mastodon.Client
	Log         *slog.Logger
	// Worker identifies this process in run leases (default: random).
	Worker string

	// usage accumulates this process's LLM requests per run for the
	// one-line summary logged when the summary is made (logUsage). A
	// run that moves between processes (serve + cron work, a restart)
	// is summarized per process, so the line can be partial; it is an
	// operations record, not accounting.
	//
	// An entry is also dropped when its run ends without a summary made
	// here: a failed step that ends the run, the run deleted (its owner
	// gone), and, through PruneUsage on the cleanup tick, a run expired,
	// finished in another process, or older than usageMaxAge.
	usageMu sync.Mutex
	usage   map[string]*runUsage
	// mutes holds group mute lists in this process's memory only
	// (never in the database): each run's lists, fetched once per
	// member and reused by every screening pass, and each account's
	// last complete list, the fallback when a fetch fails (group.go).
	mutesMu   sync.Mutex
	runMutes  map[string]*runMuteLists
	lastMutes map[string]lastMuteList
	// now is the clock of the usage entries (nil: time.Now); tests set it.
	now func() time.Time
}

// usageMaxAge: PruneUsage drops an entry not updated for this long
// whatever its run's state (a run lives at most max_run_hours, 24 h by
// default, before it is expired).
const usageMaxAge = 24 * time.Hour

// runUsage is one run's LLM requests in this process, by provider.
type runUsage struct {
	byProvider map[string]*providerUsage
	at         time.Time // last request recorded
}

func (e *Engine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// forgetUsage drops a run's usage entry.
func (e *Engine) forgetUsage(runID string) {
	e.usageMu.Lock()
	delete(e.usage, runID)
	e.usageMu.Unlock()
}

// forgetIfEnded drops the run's usage entry when the run is gone or has
// ended (done or failed): called after a step that did not go on normally.
func (e *Engine) forgetIfEnded(ctx context.Context, runID string) {
	r, err := e.Store.GetRun(context.WithoutCancel(ctx), runID)
	if errors.Is(err, store.ErrNotFound) || err == nil && (r.State == store.StateDone || r.State == store.StateFailed) {
		e.forgetUsage(runID)
	}
}

// PruneUsage drops the usage entries of runs that ended or are gone, and
// any entry older than usageMaxAge; the work loop calls it after Cleanup.
// A run already delivering has its summary: when it was made here,
// logUsage ran in that same step, so an entry left is one whose reduce ran
// in another process. Call it from the goroutine that runs Tick (the work
// loop), so it never falls between a step's Finish and its logUsage. It
// returns how many entries it dropped.
func (e *Engine) PruneUsage(ctx context.Context) int {
	now := e.clock()
	e.usageMu.Lock()
	var check []string
	dropped := 0
	for id, u := range e.usage {
		if now.Sub(u.at) > usageMaxAge {
			delete(e.usage, id)
			dropped++
		} else {
			check = append(check, id)
		}
	}
	e.usageMu.Unlock()
	for _, id := range check {
		r, err := e.Store.GetRun(ctx, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (r.State == store.StateDone || r.State == store.StateFailed || r.State == store.StateDelivering) {
			e.usageMu.Lock()
			if _, ok := e.usage[id]; ok {
				delete(e.usage, id)
				dropped++
			}
			e.usageMu.Unlock()
		}
	}
	return dropped
}

// usageLen is the number of usage entries (tests).
func (e *Engine) usageLen() int {
	e.usageMu.Lock()
	defer e.usageMu.Unlock()
	return len(e.usage)
}

type providerUsage struct {
	ok, failed int
	in, out    int
	took       time.Duration
}

// recordUsage notes one finished LLM request of a run (res nil = failed).
func (e *Engine) recordUsage(runID, provider string, res *llm.Response) {
	if runID == "" || provider == "" {
		return
	}
	e.usageMu.Lock()
	defer e.usageMu.Unlock()
	if e.usage == nil {
		e.usage = map[string]*runUsage{}
	}
	u := e.usage[runID]
	if u == nil {
		u = &runUsage{byProvider: map[string]*providerUsage{}}
		e.usage[runID] = u
	}
	u.at = e.clock()
	p := u.byProvider[provider]
	if p == nil {
		p = &providerUsage{}
		u.byProvider[provider] = p
	}
	if res == nil {
		p.failed++
		return
	}
	p.ok++
	p.in += res.InTok
	p.out += res.OutTok
	p.took += res.Took
}

// logUsage logs the run's LLM usage as one Info line and forgets it:
// which providers served how many requests, the tokens they reported
// and how long they took. Per-request detail stays at Debug.
func (e *Engine) logUsage(runID string, chunksFailed int) {
	e.usageMu.Lock()
	u := e.usage[runID]
	delete(e.usage, runID)
	e.usageMu.Unlock()
	if u == nil || len(u.byProvider) == 0 {
		return
	}
	names := make([]string, 0, len(u.byProvider))
	for n := range u.byProvider {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	var ok, failed, in, out int
	var took time.Duration
	for _, n := range names {
		p := u.byProvider[n]
		parts = append(parts, fmt.Sprintf("%s:%d ok/%d failed, %d+%d tok, %s",
			n, p.ok, p.failed, p.in, p.out, p.took.Round(time.Millisecond)))
		ok += p.ok
		failed += p.failed
		in += p.in
		out += p.out
		took += p.took
	}
	e.Log.Info("run llm usage", "run", runID, "providers", strings.Join(parts, "; "),
		"requests", ok, "failed", failed, "in", in, "out", out,
		"took", took.Round(time.Millisecond).String(), "chunks_failed", chunksFailed)
}

func (e *Engine) defaults() {
	if e.Opt.MaxNotes == 0 {
		e.Opt.MaxNotes = 2000
	}
	if e.Opt.MaxMentions == 0 {
		e.Opt.MaxMentions = 100
	}
	if e.Opt.PageDelay == 0 {
		e.Opt.PageDelay = time.Second
	}
	if e.Opt.AuthorTTL == 0 {
		e.Opt.AuthorTTL = 24 * time.Hour
	}
	if e.Opt.NotifyHeader == "" {
		e.Opt.NotifyHeader = "不在中のまとめ"
	}
	if e.NewClient == nil {
		allow := e.Opt.AllowPrivateHosts
		e.NewClient = func(host, token string) *misskey.Client {
			return misskey.NewAllowPrivate(host, token, allow)
		}
	}
	if e.NewMastodon == nil {
		allow := e.Opt.AllowPrivateHosts
		e.NewMastodon = func(host, token string) *mastodon.Client {
			return mastodon.NewAllowPrivate(host, token, allow)
		}
	}
	if e.Log == nil {
		e.Log = slog.Default()
	}
	if e.Worker == "" {
		e.Worker = secret.RandomID(9)
	}
	if e.Opt.Lease == 0 {
		e.Opt.Lease = 3*e.LLM.MaxTimeout() + 2*time.Minute
		if e.Opt.Lease < 10*time.Minute {
			e.Opt.Lease = 10 * time.Minute
		}
	}
	if e.Opt.ExcerptChars == 0 {
		e.Opt.ExcerptChars = DefaultExcerptChars
	}
	if e.Opt.MapStepWindow == 0 {
		e.Opt.MapStepWindow = mapStepWindow
	}
	// followers-only notes may only ever go to a local model
	if e.Opt.Policy.IncludeFollowers && !e.LLM.HasLocal() {
		e.Opt.Policy.IncludeFollowers = false
	}
}

// Tick runs at most one step of one due run. It reports whether it did work.
// The run is leased to this worker for the step (store.ClaimDueRun), so a
// second worker (serve plus a cron "work") never runs the same run at once.
func (e *Engine) Tick(ctx context.Context) (bool, error) {
	e.defaults()
	r, err := e.Store.ClaimDueRun(ctx, store.ClaimOptions{Owner: e.Worker, Lease: e.Opt.Lease})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() {
		if err := e.Store.Release(context.WithoutCancel(ctx), r.ID, e.Worker); err != nil {
			e.Log.Warn("release run lease", "run", r.ID, "err", err)
		}
	}()
	return true, e.Step(ctx, r)
}

// Step executes one step for the run and records the outcome.
func (e *Engine) Step(ctx context.Context, r *store.Run) error {
	e.defaults()
	src, err := e.source(ctx, r)
	if errors.Is(err, errOwnerGone) {
		e.Log.Info("run owner deleted; run deleted", "run", r.ID)
		e.forgetUsage(r.ID)
		return e.Store.DeleteRun(ctx, r.ID)
	}
	if errors.Is(err, errSetup) {
		defer e.forgetIfEnded(ctx, r.ID)
		failed, ferr := e.Store.Fail(ctx, r.ID, err.Error(), store.Now(), 1)
		if errors.Is(ferr, store.ErrRunGone) {
			return nil
		}
		if ferr != nil {
			return ferr
		}
		if failed {
			e.notifyFailed(ctx, r.ID, msgFailed)
		}
		return nil
	}
	if err != nil {
		return err
	}

	var stepErr error
	if handled, err := src.Fetch(ctx, r); handled {
		stepErr = err
	} else {
		switch r.State {
		case store.StateQueued:
			stepErr = e.stepQueued(ctx, src, r)
		case store.StateScreening:
			stepErr = e.stepScreen(ctx, src, r)
		case store.StateChunking:
			stepErr = e.stepChunk(ctx, src, r)
		case store.StateMapping:
			stepErr = e.stepMap(ctx, r)
		case store.StateReducing:
			stepErr = e.stepReduce(ctx, src, r)
		case store.StateDelivering:
			stepErr = e.stepDeliver(ctx, src, r)
		default:
			return nil
		}
	}
	if stepErr == nil {
		e.tokenWorked(ctx, src)
		return nil
	}
	// a failure can end the run (failed, deleted, cancelled): its usage
	// entry would never be logged here
	defer e.forgetIfEnded(ctx, r.ID)
	if errors.Is(stepErr, store.ErrRunGone) {
		// the owner unregistered (or the token was revoked), or the run was
		// cancelled for taking too long (store.ExpireRuns), mid-step: its
		// data is gone; drop the step
		e.Log.Info("run deleted or cancelled during its step; stopped", "run", r.ID)
		return nil
	}
	if err := e.handleErr(ctx, r, src, stepErr); !errors.Is(err, store.ErrRunGone) {
		return err
	}
	e.Log.Info("run deleted or cancelled during its step; stopped", "run", r.ID)
	return nil
}

// stepQueued decides the summary language, then starts fetching.
func (e *Engine) stepQueued(ctx context.Context, src *runSource, r *store.Run) error {
	if r.Lang == "" {
		lang, err := src.Lang(ctx)
		if err != nil {
			return err
		}
		if err := e.Store.SetLang(ctx, r.ID, lang); err != nil {
			return err
		}
	}
	return e.Store.Advance(ctx, r.ID, store.StateFetching, nil, 0)
}

// Requester-facing messages.
const (
	msgFailed    = "まとめを作れませんでした。時間をおいてもう一度試してください。"
	msgReauth    = "あなたのアカウントのアクセストークンがサーバーに拒否されたため、まとめを作れませんでした(取り消された可能性があります)。再登録が必要です: "
	msgDelayed   = "サーバー側の問題で、まとめが遅れています。直りしだい続きを作ってお届けします。"
	maxAttempts  = 5
	errLLMBudget = "waiting for LLM budget"
)

// BotError marks an error of a call made with the bot account's token, so a
// rejected bot token is not mistaken for a rejected user token.
type BotError struct{ Err error }

func (e *BotError) Error() string { return "bot: " + e.Err.Error() }
func (e *BotError) Unwrap() error { return e.Err }

func (e *Engine) handleErr(ctx context.Context, r *store.Run, src *runSource, err error) error {
	var bud *llm.ErrBudget
	var be *BotError
	wait, limited := fedi.RetryAfter(err)
	var sfe *sourceFetchError
	switch {
	case errors.As(err, &sfe):
		// one source of a multi-source run: partial success, not
		// the whole run (a 403 here is that endpoint's permission,
		// not the token's)
		return e.handleSourceFetchErr(ctx, r, src, sfe)
	case limited:
		return e.Store.Defer(ctx, r.ID, time.Now().Add(wait).UnixMilli(), "server rate limited")
	case errors.As(err, &bud):
		if derr := e.Store.Defer(ctx, r.ID, bud.RetryAt.UnixMilli(), errLLMBudget); derr != nil {
			return derr
		}
		// A deferral the requester can feel (a minute or more, or every
		// provider stopped for a day) is Info; the seconds-long pacing
		// waits inside a mapping step are Debug, or the log fills with
		// the normal rhythm of the free quotas.
		wait := time.Until(bud.RetryAt).Round(time.Second)
		args := []any{"run", r.ID, "state", r.State, "retry_at", bud.RetryAt.UTC().Format(time.RFC3339),
			"wait", wait.String(), "disabled", bud.Disabled, "busy", strings.Join(bud.Busy, ",")}
		if bud.Disabled || wait >= time.Minute {
			e.Log.Info("run deferred: llm budget", args...)
		} else {
			e.Log.Debug("run deferred: llm budget", args...)
		}
		if bud.Disabled {
			e.noticeDelayed(ctx, r, src)
		}
		return nil
	case fedi.IsAuthError(err) && errors.As(err, &be):
		// the bot account's token was refused: nobody can be told by DM
		e.Log.Error("bot token rejected by its server (revoked?); run failed", "run", r.ID)
		_, ferr := e.Store.Fail(ctx, r.ID, "bot token rejected by server", store.Now(), 1)
		return ferr
	case r.Target == store.TargetGroup && fedi.IsAuthError(err):
		// Outside fetching (language, screening), a group run's
		// auth error means no member token could be read with:
		// the run fails and refunds, and no member account is
		// deleted for it (re-logging in restores the member).
		failed, ferr := e.Store.Fail(ctx, r.ID, "group tokens rejected by their servers", store.Now(), 1)
		if ferr != nil {
			return ferr
		}
		if failed {
			e.notifyFailed(ctx, r.ID, msgReauth+RegisterURL(e.Opt.BaseURL, src.acc.Host, ""))
		}
		return nil
	case fedi.IsTokenRevoked(err):
		// a 401: this token is gone, another device's may still work
		return e.tokenRejected(ctx, r, src)
	case fedi.IsAuthError(err):
		failed, ferr := e.Store.Fail(ctx, r.ID, "user token rejected by server (revoked?)", store.Now(), 1)
		if ferr != nil {
			return ferr
		}
		host := src.acc.Host
		if failed {
			e.notifyFailed(ctx, r.ID, msgReauth+RegisterURL(e.Opt.BaseURL, host, ""))
		}
		return nil
	}
	backoff := time.Duration(30*math.Pow(2, float64(r.Attempts))) * time.Second
	// the error string carries at most 200 runes of a server's own text
	// (apierr.Snippet); the full text goes to Debug only
	e.Log.Warn("step failed", "run", r.ID, "state", r.State, "err", err)
	if d := apierr.DetailOf(err); d != "" {
		e.Log.Debug("step failed: server error text", "run", r.ID, "text", d)
	}
	failed, ferr := e.Store.Fail(ctx, r.ID, err.Error(), time.Now().Add(backoff).UnixMilli(), maxAttempts)
	if ferr != nil {
		return ferr
	}
	if failed {
		e.notifyFailed(ctx, r.ID, msgFailed)
	}
	return nil
}

// notifyFailed tells the requester (by bot DM) that their run gave up. It
// is sent at most once, and never after the summary itself was sent.
func (e *Engine) notifyFailed(ctx context.Context, runID, text string) {
	r, err := e.Store.GetRun(ctx, runID)
	if err != nil || r.State != store.StateFailed || e.Bot == nil {
		return
	}
	if err := e.dmOnce(ctx, r, text); err != nil {
		e.Log.Warn("bot failure reply", "run", r.ID, "err", err)
	}
}

// noticeDelayed tells the requester once that their summary is delayed by
// a server-side problem (every LLM provider stopped by a 401/403-like reply).
func (e *Engine) noticeDelayed(ctx context.Context, r *store.Run, src *runSource) {
	ok, err := e.Store.ClaimNotice(ctx, r.ID, "delayed")
	if err != nil || !ok {
		return
	}
	if e.Bot == nil {
		return // without a bot account nobody is notified
	}
	if err := e.botDM(ctx, r, msgDelayed); err != nil {
		e.Log.Warn("delay notice", "run", r.ID, "err", err)
	}
}

// dmOnce sends a DM of the run's single DM slot (delivery, refusal or
// failure notice): claimed before sending, so it is never sent twice. A
// send that definitely did not happen gives the slot back; one whose result
// is unknown (timeout, gateway error) keeps it, and is not sent again.
func (e *Engine) dmOnce(ctx context.Context, r *store.Run, text string) error {
	ok, err := e.Store.ClaimDM(ctx, r.ID)
	if err != nil || !ok {
		return err
	}
	if err := e.botDM(ctx, r, text); err != nil {
		state := ""
		if misskey.SendUnknown(err) {
			state = store.DMUnknown
		}
		if serr := e.Store.SetDMState(ctx, r.ID, state); serr != nil {
			return serr
		}
		return err
	}
	return e.Store.SetDMState(ctx, r.ID, store.DMSent)
}

// ---- fetching ----

// stepFetch advances the first unfinished source by one page. Sources
// are fetched in order, each with its own cursor and cap
// (run_sources); when every source is done the run moves to mentions.
// A run created before schema version 5 (or imported from an older
// export) has no source rows: they are made here, seeded from the
// run's old single cursor and feed_short flag.
func (e *Engine) stepFetch(ctx context.Context, src *runSource, r *store.Run) error {
	rows, err := e.Store.RunSources(ctx, r.ID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		seed := make([]store.RunSource, 0, len(src.specs))
		for i, sp := range src.specs {
			rs := store.RunSource{RunID: r.ID, SourceKey: sp.Key, AccountID: sp.AccountID,
				Kind: sp.Kind, State: store.SourcePending}
			if i == 0 {
				// the old single cursor and feed flag were the (only)
				// source's
				rs.Cursor, rs.FeedShort = r.Cursor, r.FeedShort
				if rs.Cursor.Valid {
					rs.State = store.SourceFetching
				}
				if n, err := e.Store.CountSourceNotes(ctx, r.ID, sp.Key); err == nil {
					rs.Fetched = n
				}
			}
			seed = append(seed, rs)
		}
		if err := e.Store.EnsureRunSources(ctx, seed); err != nil {
			return err
		}
		rows = seed
	}
	var cur *store.RunSource
	for i := range rows {
		if rows[i].State == store.SourcePending || rows[i].State == store.SourceFetching {
			cur = &rows[i]
			break
		}
	}
	if cur == nil { // every source done or failed
		return e.Store.Advance(ctx, r.ID, store.StateMentions, nil, time.Now().Add(e.Opt.PageDelay).UnixMilli())
	}
	sp := src.spec(cur.SourceKey)
	if sp == nil {
		return setupErr("unknown source " + cur.SourceKey)
	}
	if sp.Reader == nil {
		// no usable token for this account: the source fails,
		// the other accounts go on (partial success)
		return &sourceFetchError{key: sp.Key, err: errors.New(sp.setupErr), fatal: true}
	}
	cursor := ""
	if cur.Cursor.Valid {
		cursor = cur.Cursor.String
	}
	page, err := sp.Reader.Timeline(ctx, sp.Kind, cursor)
	if err != nil {
		// A multi-source run does not fail whole for one source:
		// handleErr retries it a few times, then marks the source
		// failed and moves on (partial success). A rate limit
		// waits as usual. A 401 is the source's too (its token
		// is dropped there), except in both, where the same
		// token reads every source and the run-level token
		// handling applies.
		if len(src.specs) > 1 || r.Target == store.TargetGroup {
			if _, limited := fedi.RetryAfter(err); !limited &&
				!(r.Target == store.TargetBoth && fedi.IsTokenRevoked(err)) {
				return &sourceFetchError{key: sp.Key, err: err}
			}
		}
		return err
	}
	have, err := e.Store.CountSourceNotes(ctx, r.ID, sp.Key)
	if err != nil {
		return err
	}
	var batch []tlNote
	reachedSince := page.Last
	stopped := false // reached the period's start or the note cap
	capStopped := false
	for _, it := range page.Items { // the period is [since, until)
		ms := it.CreatedMs
		if ms < r.SinceMs {
			reachedSince, stopped = true, true
			break
		}
		if ms >= r.UntilMs {
			continue
		}
		if have+len(batch) >= sp.FetchCap {
			reachedSince, stopped, capStopped = true, true, true
			break
		}
		if it.Note == nil {
			continue
		}
		nn := *it.Note
		nn.Sources = []string{sp.Key}
		batch = append(batch, tlNote{nn, ms})
	}
	if err := e.putTL(ctx, r.ID, sp.Key, batch); err != nil {
		return err
	}
	fetched, err := e.Store.CountSourceNotes(ctx, r.ID, sp.Key)
	if err != nil {
		return err
	}
	cur.Fetched = fetched
	cur.Error = sql.NullString{}
	if page.Last && !stopped {
		// The timeline ended inside the period: older posts are gone from
		// the server's feed, and the page says from when it covers.
		cur.FeedShort = true
		if err := e.Store.MarkFeedShort(ctx, r.ID); err != nil {
			return err
		}
		if ms, ok, err := e.Store.MinSourceNoteMs(ctx, r.ID, sp.Key); err != nil {
			return err
		} else if ok {
			cur.FeedFromMs = sql.NullInt64{Int64: ms, Valid: true}
		} else {
			cur.FeedFromMs = sql.NullInt64{Int64: r.UntilMs, Valid: true}
		}
	}
	if capStopped {
		cur.Truncated = true
	}
	next := time.Now().Add(e.Opt.PageDelay).UnixMilli()
	if reachedSince {
		cur.State = store.SourceDone
		cur.Cursor = sql.NullString{}
		if err := e.Store.UpdateRunSource(ctx, *cur); err != nil {
			return err
		}
		// Another source still to fetch? Stay in fetching; the run's
		// single cursor mirrors the next source's, for older readers.
		for i := range rows {
			if rows[i].SourceKey != cur.SourceKey &&
				(rows[i].State == store.SourcePending || rows[i].State == store.SourceFetching) {
				var c *string
				if rows[i].Cursor.Valid {
					c = &rows[i].Cursor.String
				}
				return e.Store.Advance(ctx, r.ID, store.StateFetching, c, next)
			}
		}
		return e.Store.Advance(ctx, r.ID, store.StateMentions, nil, next)
	}
	cur.State = store.SourceFetching
	cur.Cursor = sql.NullString{String: page.Next, Valid: true}
	if err := e.Store.UpdateRunSource(ctx, *cur); err != nil {
		return err
	}
	last := page.Next
	return e.Store.Advance(ctx, r.ID, store.StateFetching, &last, next)
}

func (e *Engine) stepMentions(ctx context.Context, src *runSource, r *store.Run) error {
	if r.Target == store.TargetGroup {
		return e.stepGroupMentions(ctx, src, r)
	}
	c := src.c
	cursor := ""
	if r.Cursor.Valid {
		cursor = r.Cursor.String
	}
	page, err := c.Mentions(ctx, cursor)
	if err != nil {
		return err
	}
	have, err := e.Store.CountNotes(ctx, r.ID, "mention")
	if err != nil {
		return err
	}
	var batch []store.RunNote
	done := page.Last
	for _, it := range page.Items {
		ms := it.CreatedMs
		if ms < r.SinceMs || have+len(batch) >= e.Opt.MaxMentions {
			done = true
			break
		}
		if ms >= r.UntilMs || it.Note == nil {
			continue
		}
		nn := *it.Note
		j, _ := json.Marshal(nn)
		batch = append(batch, store.RunNote{NoteID: nn.ID, Kind: "mention", CreatedMs: nn.CreatedMs, AuthorID: nn.AuthorID, NormJSON: string(j)})
	}
	if err := e.Store.PutNotes(ctx, r.ID, batch); err != nil {
		return err
	}
	if done {
		return e.Store.Advance(ctx, r.ID, store.StateScreening, nil, 0)
	}
	last := page.Next
	return e.Store.Advance(ctx, r.ID, store.StateMentions, &last, time.Now().Add(e.Opt.PageDelay).UnixMilli())
}

// tlNote is a normalized note with the time it entered the timeline (the
// renote's time for a renote, else the note's own).
type tlNote struct {
	nn   norm.NormNote
	atMs int64
}

// putTL stores timeline notes, merging a note seen more than once (the post
// and renotes of it, in this page or an earlier one) into one row whose time
// is its latest appearance.
func (e *Engine) putTL(ctx context.Context, runID, sourceKey string, batch []tlNote) error {
	if len(batch) == 0 {
		return nil
	}
	merged := map[string]tlNote{}
	var order []string
	for _, t := range batch {
		if m, ok := merged[t.nn.ID]; ok {
			t.nn = norm.Merge(m.nn, t.nn)
			if m.atMs > t.atMs {
				t.atMs = m.atMs
			}
		} else {
			order = append(order, t.nn.ID)
		}
		merged[t.nn.ID] = t
	}
	prev, err := e.Store.NotesByID(ctx, runID, sourceKey, "tl", order)
	if err != nil {
		return err
	}
	rows := make([]store.RunNote, 0, len(order))
	for _, id := range order {
		t := merged[id]
		if p, ok := prev[id]; ok {
			var old norm.NormNote
			if json.Unmarshal([]byte(p.NormJSON), &old) == nil {
				t.nn = norm.Merge(old, t.nn)
			}
		}
		j, _ := json.Marshal(t.nn)
		rows = append(rows, store.RunNote{NoteID: id, SourceKey: sourceKey, Kind: "tl", CreatedMs: t.atMs, AuthorID: t.nn.AuthorID, NormJSON: string(j)})
	}
	return e.Store.PutNotes(ctx, runID, rows)
}

// ---- screening: #nobot lookup, then exclusion decisions ----

func (e *Engine) loadNorm(ctx context.Context, runID, kind string) ([]norm.NormNote, []store.RunNote, error) {
	rows, err := e.Store.Notes(ctx, runID, kind)
	if err != nil {
		return nil, nil, err
	}
	out := make([]norm.NormNote, 0, len(rows))
	for _, rn := range rows {
		var nn norm.NormNote
		if err := json.Unmarshal([]byte(rn.NormJSON), &nn); err != nil {
			return nil, nil, err
		}
		// the run-internal identity: source_key + note_id (ids
		// collide across servers)
		nn.Key = rn.SourceKey + "\x1f" + rn.NoteID
		out = append(out, nn)
	}
	return out, rows, nil
}

func (e *Engine) stepScreen(ctx context.Context, src *runSource, r *store.Run) error {
	pol := e.Opt.Policy
	all, rows, err := e.loadNorm(ctx, r.ID, "tl")
	if err != nil {
		return err
	}
	// The same post seen through several sources is one note
	// (canonical URI; see norm.DedupByURI). Merged-away sightings are
	// excluded as duplicates, and the kept note carries every source
	// it was seen through. This runs on every screening pass, so a
	// pass that stops for author lookups re-derives the same result.
	// A URI-less local post merges by server-local id within
	// the server it was read from (both timelines of one
	// account, or two accounts on one server); across servers
	// only the canonical URI merges.
	sourceHost := map[string]string{}
	for _, sp := range src.specs {
		sourceHost[sp.Key] = sp.CacheHost
	}
	notes, keptIdx, _ := norm.DedupByURIHosts(all, sourceHost)
	keptRows := make([]store.RunNote, len(keptIdx))
	isKept := make([]bool, len(all))
	for i, j := range keptIdx {
		keptRows[i] = rows[j]
		isKept[j] = true
	}
	// The representative source of each kept note: its author id
	// is that server's, its author acct is read against that
	// host, and #nobot lookups go through that source's reader
	// and cache host.
	repSpec := make([]*sourceSpec, len(notes))
	for i := range notes {
		repSpec[i] = src.spec(keptRows[i].SourceKey)
	}
	// The group mute union (group runs only; both is one
	// account, whose server already applied its mutes). Each
	// member's list is fetched once per run and kept in memory
	// for the later screening passes (muteUnion); a list that
	// cannot be read falls back to an earlier complete list of
	// that account when one is at hand, and otherwise the run
	// goes on with a warning on the summary page.
	var union map[string]bool
	if r.Target == store.TargetGroup {
		union = e.muteUnion(ctx, src, r)
	}
	muted := make([]bool, len(notes))
	for i, n := range notes {
		host := src.acc.Host
		if repSpec[i] != nil {
			host = repSpec[i].CacheHost
		}
		muted[i] = mutedByUnion(n, host, union)
	}
	// Only authors whose notes could be summarized need a lookup,
	// grouped by the host their ids belong to: one account's
	// sources share a host, a group's members may each bring
	// their own. At most 100 lookups a step, one host at a time.
	type hostAuthors struct {
		host   string
		reader fedi.Reader
		label  string
		ids    map[string]bool
	}
	byHost := map[string]*hostAuthors{}
	var hosts []string
	for i, n := range notes {
		if muted[i] || norm.Decide(n, pol, false) != norm.Included {
			continue
		}
		host, reader, label := src.acc.Host, src.c, src.Owner()
		if repSpec[i] != nil {
			host, reader, label = repSpec[i].CacheHost, repSpec[i].Reader, repSpec[i].Label
		}
		ha := byHost[host]
		if ha == nil {
			ha = &hostAuthors{host: host, reader: reader, label: label, ids: map[string]bool{}}
			byHost[host] = ha
			hosts = append(hosts, host)
		}
		ha.ids[n.AuthorID] = true
	}
	sort.Strings(hosts)
	known := map[string]bool{} // host + "\x1f" + author id -> #nobot
	// unknown: authors whose lookup could not be made (their
	// source's token is dead): excluded, fail-closed, with a
	// warning, rather than summarized unchecked.
	unknown := map[string]bool{}
	for _, host := range hosts {
		ha := byHost[host]
		ids := make([]string, 0, len(ha.ids))
		for id := range ha.ids {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		cached, err := e.Store.AuthorNoBot(ctx, host, ids, e.Opt.AuthorTTL.Milliseconds())
		if err != nil {
			return err
		}
		var missing []string
		for _, id := range ids {
			if v, ok := cached[id]; ok {
				known[host+"\x1f"+id] = v
			} else {
				missing = append(missing, id)
			}
		}
		if len(missing) == 0 {
			continue
		}
		if ha.reader == nil {
			for _, id := range missing {
				unknown[host+"\x1f"+id] = true
			}
			e.warn(ctx, r.ID, ha.label+" の著者確認ができなかったため、確認できなかった著者のノートは対象外にしています")
			continue
		}
		if len(missing) > 100 {
			missing = missing[:100]
		}
		users, err := ha.reader.Authors(ctx, missing)
		if err != nil {
			if r.Target == store.TargetGroup && fedi.IsAuthError(err) {
				// that member's token is dead: fail closed for
				// the authors only it could check
				for id := range ha.ids {
					if _, ok := known[host+"\x1f"+id]; !ok {
						unknown[host+"\x1f"+id] = true
					}
				}
				e.warn(ctx, r.ID, ha.label+" の著者確認ができなかったため、確認できなかった著者のノートは対象外にしています")
				continue
			}
			return err
		}
		seen := map[string]bool{}
		for _, u := range users {
			seen[u.ID] = true
			if err := e.Store.PutAuthor(ctx, host, u.ID, u.NoBot); err != nil {
				return err
			}
		}
		for _, id := range missing { // deleted / suspended users
			if !seen[id] {
				_ = e.Store.PutAuthor(ctx, host, id, false)
			}
		}
		// stay in screening; next step continues with the rest
		return e.Store.Advance(ctx, r.ID, store.StateScreening, nil, time.Now().Add(e.Opt.PageDelay).UnixMilli())
	}
	// the deciding pass: the run's mute lists are not needed again
	e.dropRunMutes(r.ID)
	decisions := map[string]string{}
	for i, n := range notes {
		host := src.acc.Host
		if repSpec[i] != nil {
			host = repSpec[i].CacheHost
		}
		switch {
		case muted[i]:
			decisions[n.Ref()] = norm.ExcludedMuted
		case unknown[host+"\x1f"+n.AuthorID] && norm.Decide(n, pol, false) == norm.Included:
			decisions[n.Ref()] = norm.ExcludedNoBot
		default:
			decisions[n.Ref()] = norm.Decide(n, pol, known[host+"\x1f"+n.AuthorID])
		}
	}
	// Reply chains (conversations) count as one note (their first one).
	before := make([]norm.NormNote, len(notes))
	copy(before, notes)
	notes = norm.MergeThreads(notes, decisions)
	// Allocation over the included conversation heads: each source
	// keeps its guarantee, the total cap is max_notes × sources,
	// and an overflow is thinned by time buckets (allocate.go).
	// Normally the fetch caps keep this a no-op.
	var included []norm.NormNote
	for _, n := range notes {
		if decisions[n.Ref()] == norm.Included {
			included = append(included, n)
		}
	}
	alloc := allocInput{Notes: included, TotalCap: e.Opt.MaxNotes * len(src.specs),
		SinceMs: r.SinceMs, UntilMs: r.UntilMs}
	for _, sp := range src.specs {
		alloc.Sources = append(alloc.Sources, sourceAlloc{Key: sp.Key, Guarantee: sp.Guarantee})
	}
	if res := allocate(alloc); res.Dropped > 0 {
		for _, n := range included {
			if !res.Kept[n.Ref()] {
				decisions[n.Ref()] = norm.ExcludedAllocated
			}
		}
		e.Log.Info("allocation thinned an overflowing run", "run", r.ID,
			"included", len(included), "kept", len(res.Kept), "cap", alloc.TotalCap)
	}
	var changed []store.RunNote
	for i, n := range notes {
		if n.ThreadText != before[i].ThreadText || n.ThreadPrivate != before[i].ThreadPrivate ||
			n.ThreadCount != before[i].ThreadCount || n.ThreadLastMs != before[i].ThreadLastMs ||
			len(n.Sources) != len(all[keptIdx[i]].Sources) {
			j, _ := json.Marshal(n)
			changed = append(changed, store.RunNote{NoteID: n.ID, SourceKey: keptRows[i].SourceKey,
				Kind: "tl", CreatedMs: keptRows[i].CreatedMs, AuthorID: n.AuthorID, NormJSON: string(j)})
		}
	}
	if err := e.Store.PutNotes(ctx, r.ID, changed); err != nil {
		return err
	}
	ex := map[store.NoteKey]string{}
	for i, rn := range rows {
		if !isKept[i] {
			ex[store.NoteKey{SourceKey: rn.SourceKey, NoteID: rn.NoteID}] = norm.ExcludedDuplicate
		}
	}
	for i, n := range notes {
		ex[store.NoteKey{SourceKey: keptRows[i].SourceKey, NoteID: n.ID}] = decisions[n.Ref()]
	}
	if err := e.Store.SetExcluded(ctx, r.ID, ex); err != nil {
		return err
	}
	return e.Store.Advance(ctx, r.ID, store.StateChunking, nil, 0)
}

// ---- chunking ----

const promptOverhead = 900 // system prompt + JSON scaffolding, tokens

func (e *Engine) included(ctx context.Context, runID string) ([]norm.NormNote, error) {
	notes, rows, err := e.loadNorm(ctx, runID, "tl")
	if err != nil {
		return nil, err
	}
	var out []norm.NormNote
	for i, rn := range rows {
		if !rn.Excluded.Valid {
			out = append(out, notes[i])
		}
	}
	return out, nil
}

func (e *Engine) stepChunk(ctx context.Context, src *runSource, r *store.Run) error {
	notes, err := e.included(ctx, r.ID)
	if err != nil {
		return err
	}
	if len(notes) == 0 {
		return e.finish(ctx, src, r, reduceOut{Headline: promptsFor(r.Lang).empty})
	}
	budget := e.LLM.MaxInputTokensFor(e.Opt.Policy.IncludeFollowers, llm.StageMap) - promptOverhead
	if budget < 500 {
		return fmt.Errorf("provider max_input_tokens too small")
	}
	var chunks []store.Chunk
	var cur []string
	used := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		j, _ := json.Marshal(cur)
		chunks = append(chunks, store.Chunk{Idx: len(chunks), NoteIDs: string(j)})
		cur, used = nil, 0
	}
	perChunk := e.Opt.ChunkNotes
	if perChunk <= 0 {
		perChunk = AutoChunkNotes(e.LLM.MaxOutputTokensFor(e.Opt.Policy.IncludeFollowers, llm.StageMap))
	}
	for _, n := range notes {
		t := norm.EstimateTokens(norm.LineRef(n, itoa3(len(cur)+1)))
		if used+t > budget || len(cur) >= perChunk {
			flush()
		}
		cur = append(cur, n.Ref())
		used += t
	}
	flush()
	if err := e.Store.PutChunks(ctx, r.ID, chunks); err != nil {
		return err
	}
	return e.Store.Advance(ctx, r.ID, store.StateMapping, nil, 0)
}

// AutoChunkNotes is the chunk size used when chunk_notes is 0: as many
// notes as the map reply for them fits in maxOut tokens. The reply grows
// with the notes (a topic per few notes, and a short number per cited
// note), measured at roughly 13 tokens a note plus a fixed part; 16 and 300
// leave a margin. A reply that is still cut off splits the chunk (stepMap).
func AutoChunkNotes(maxOut int) int {
	n := (maxOut - autoChunkBase) / autoChunkPerNote
	if n < 10 {
		n = 10
	}
	if n > 200 {
		n = 200
	}
	return n
}

const (
	autoChunkBase    = 300
	autoChunkPerNote = 16
)

func itoa3(i int) string { return strconv.Itoa(i) }

// ---- map ----

type mapTopic struct {
	Title   string   `json:"title"`
	Summary string   `json:"summary"`
	NoteIDs noteRefs `json:"note_ids"`
	Weight  int      `json:"weight"`
}

// noteRefs reads note_ids written as numbers ([3, 12]) or strings
// (["3", "n:atyb…"]); the map step turns them into note IDs.
type noteRefs []string

func (r *noteRefs) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(noteRefs, 0, len(raw))
	for _, x := range raw {
		var s string
		if string(x) == "null" {
			continue
		}
		if json.Unmarshal(x, &s) == nil {
			out = append(out, s)
			continue
		}
		var f float64
		if json.Unmarshal(x, &f) == nil && f == math.Trunc(f) && f >= 0 && f < 1e9 {
			out = append(out, strconv.Itoa(int(f)))
		}
	}
	*r = out
	return nil
}

type mapOut struct {
	Topics []mapTopic `json:"topics"`
	Failed bool       `json:"failed,omitempty"` // stored for a chunk dropped after JSON retries
}

func decode(content string, v any) error {
	js, err := llm.ExtractJSON(content)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(js), v)
}

// errBadJSON: the model's reply was not the requested JSON, also after the
// retries.
var errBadJSON = errors.New("llm reply is not valid JSON")

// jsonRetries is how many times a reply that is not valid JSON is asked for
// again, at once, within the same step (spec §5: at most 2).
const jsonRetries = 2

// completeJSON sends req and decodes the reply into out, asking again up to
// jsonRetries times when the reply is not valid JSON. Provider errors (and
// budget waits) are returned as they are; errBadJSON after the retries.
func (e *Engine) completeJSON(ctx context.Context, runID string, req llm.Request, out any) error {
	if e.LLM.HasConditional() {
		n, err := e.Store.LLMBacklog(ctx)
		if err != nil {
			return err
		}
		req.Backlog = n
	}
	for try := 0; ; try++ {
		res, err := e.LLM.Complete(ctx, req)
		if err != nil {
			var se *llm.SendError
			if errors.As(err, &se) {
				e.recordUsage(runID, se.Provider, nil)
			}
			return err
		}
		e.recordUsage(runID, res.Provider, res)
		if derr := decode(res.Content, out); derr == nil {
			return nil
		}
		if try >= jsonRetries {
			return errBadJSON
		}
		e.Log.Info("llm reply not valid JSON; asking again", "run", runID, "stage", req.Stage,
			"provider", res.Provider, "try", try+1)
	}
}

// resolveRefs turns the per-chunk numbers the model cites ("3", "[3]",
// "n:3") into note IDs; anything else is kept for filterIDs to check (a
// model that copies a real ID still works).
func resolveRefs(refs []string, byRef map[string]string) []string {
	out := make([]string, 0, len(refs))
	for _, x := range refs {
		k := strings.TrimSpace(x)
		k = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(k, "["), "]"), "n:")
		if id, ok := byRef[k]; ok {
			out = append(out, id)
		} else {
			out = append(out, x)
		}
	}
	return out
}

func filterIDs(ids []string, valid map[string]bool, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimPrefix(strings.TrimSpace(id), "n:")
		if valid[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
			if max > 0 && len(out) >= max {
				break
			}
		}
	}
	return out
}

// canonicalIDs maps note references to Refs: a reference already
// a Ref stays, a bare note id (a chunk or map result stored
// before references carried the source) becomes its Ref when
// the id is unique among the included notes. Anything else is
// kept for filterIDs to drop.
func canonicalIDs(ids []string, valid map[string]bool, bare map[string]string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		k := strings.TrimPrefix(strings.TrimSpace(id), "n:")
		if valid[k] {
			out = append(out, k)
		} else if ref, ok := bare[k]; ok {
			out = append(out, ref)
		} else {
			out = append(out, id)
		}
	}
	return out
}

// bareRefs maps each included note's bare id to its Ref, only
// while the id is unique (ids collide across servers).
func bareRefs(notes []norm.NormNote) map[string]string {
	out := map[string]string{}
	for _, n := range notes {
		if _, dup := out[n.ID]; dup {
			out[n.ID] = ""
		} else {
			out[n.ID] = n.Ref()
		}
	}
	for id, ref := range out {
		if ref == "" {
			delete(out, id)
		}
	}
	return out
}

// ---- reduce ----

type reduceTopic struct {
	Title      string   `json:"title"`
	Summary    string   `json:"summary"`
	From       []int    `json:"from,omitempty"`
	NoteIDs    []string `json:"note_ids"`
	Importance int      `json:"importance"`
}
type notable struct {
	NoteID string `json:"note_id"`
	Reason string `json:"reason"`
}

// notables reads the reduce reply's notable list leniently: an element
// that is not a {note_id, reason} object ("" or a number, as gpt-oss on
// Groq sometimes interleaves; json_object mode checks syntax only) or null
// is dropped instead of failing the whole reply, which would cost a JSON
// retry. Bad ids in the objects kept are removed later (filterIDs). A
// notable that is not an array is still an error.
type notables []notable

func (ns *notables) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(notables, 0, len(raw))
	for _, x := range raw {
		if bytes.HasPrefix(bytes.TrimSpace(x), []byte("{")) {
			var n notable
			if json.Unmarshal(x, &n) == nil {
				out = append(out, n)
			}
		}
	}
	*ns = out
	return nil
}

// ReduceOut is the reduce step's result.
type ReduceOut = reduceOut

type reduceOut struct {
	Headline string        `json:"headline"`
	Topics   []reduceTopic `json:"topics"`
	Notable  notables      `json:"notable"`
}

func (e *Engine) stepReduce(ctx context.Context, src *runSource, r *store.Run) error {
	out, err := e.Reduce(ctx, r.ID)
	if err != nil {
		return err
	}
	return e.finish(ctx, src, r, out)
}

// Reduce merges a run's stored map results into the final topic list. It does
// not change the run, so it can also be replayed against a finished run.
func (e *Engine) Reduce(ctx context.Context, runID string) (ReduceOut, error) {
	run, err := e.Store.GetRun(ctx, runID)
	if err != nil {
		return reduceOut{}, err
	}
	if run.State == store.StateDone || run.State == store.StateFailed {
		return reduceOut{}, errFinished
	}
	results, err := e.Store.ChunkResults(ctx, runID)
	if err != nil {
		return reduceOut{}, err
	}
	pr := promptsFor(run.Lang)
	var topics []mapTopic
	for _, s := range results {
		var m mapOut
		if json.Unmarshal([]byte(s), &m) == nil {
			topics = append(topics, m.Topics...)
		}
	}
	all, err := e.included(ctx, runID)
	if err != nil {
		return reduceOut{}, err
	}
	valid := map[string]bool{}
	needLocal := false
	for _, n := range all {
		valid[n.Ref()] = true
		if n.NeedsLocal() {
			needLocal = true
		}
	}
	bare := bareRefs(all)
	for i := range topics {
		topics[i].NoteIDs = canonicalIDs(topics[i].NoteIDs, valid, bare)
	}
	if len(topics) == 0 {
		return reduceOut{Headline: pr.noTopics}, nil
	}
	sort.SliceStable(topics, func(i, j int) bool {
		if topics[i].Weight != topics[j].Weight {
			return topics[i].Weight > topics[j].Weight
		}
		return len(topics[i].NoteIDs) > len(topics[j].NoteIDs)
	})
	headBudget := e.LLM.MaxInputTokensFor(needLocal, llm.StageReduce)
	kept, input := fitReduceTopics(topics, headBudget)
	if len(kept) == 0 {
		// No provider can take a reduce request at all (no local provider
		// for a followers-only run, or even one topic is over the head
		// budget): retrying cannot change that, so deliver the map topics
		// as they are instead of failing the run after maxAttempts.
		e.Log.Warn("reduce: no provider can take the request; using the map topics as they are",
			"run", runID, "topics", len(topics), "head_budget", headBudget, "require_local", needLocal)
		return fallbackReduce(topics, valid, pr), nil
	}
	var out reduceOut
	err = e.completeJSON(ctx, runID, llm.Request{
		Messages:       []llm.Message{{Role: "system", Content: pr.reduceSystem}, {Role: "user", Content: string(input)}},
		EstInputTokens: norm.EstimateTokens(string(input)) + promptOverhead,
		RequireLocal:   needLocal,
		Stage:          llm.StageReduce,
	}, &out)
	if errors.Is(err, errBadJSON) {
		e.Log.Warn("reduce: no valid JSON; using the map topics as they are", "run", runID)
		return fallbackReduce(kept, valid, pr), nil
	}
	if errors.Is(err, llm.ErrNoProvider) {
		// Deterministic: the same request is refused before sending on
		// every retry, so do not burn the run's attempts on it.
		e.Log.Warn("reduce: no provider can serve the request; using the map topics as they are",
			"run", runID, "err", err)
		return fallbackReduce(kept, valid, pr), nil
	}
	if errors.Is(err, llm.ErrTruncated) {
		// Every provider that could take the request cut the reply off
		// at max_tokens (Complete already tried the next provider each
		// time). Retrying the same input at the step level would burn
		// the run's attempts on the same cut-off reply, so deliver the
		// map topics as they are, as for unreadable JSON.
		e.Log.Warn("reduce: reply truncated at max_tokens; using the map topics as they are",
			"run", runID, "err", err)
		return fallbackReduce(kept, valid, pr), nil
	}
	if err != nil {
		return reduceOut{}, err
	}
	cleanTopics := consolidate(out.Topics, kept, valid)
	var cleanNotable []notable
	for _, n := range out.Notable {
		ids := filterIDs([]string{n.NoteID}, valid, 1)
		if len(ids) == 1 {
			n.NoteID = ids[0]
			cleanNotable = append(cleanNotable, n)
		}
		if len(cleanNotable) >= 5 {
			break
		}
	}
	out.Topics, out.Notable = cleanTopics, cleanNotable
	return out, nil
}

// fitReduceTopics packs the highest-weight topics (topics is sorted) into
// the reduce input and returns them with the marshalled input. The packed
// estimate, promptOverhead included, never exceeds headBudget (the input
// budget of the reduce head, llm.Chain.MaxInputTokensFor): topics are
// counted in their indexed form ({"i":N, ...}), and the built input is
// checked as a whole, dropping from the tail until it fits. Counting the
// bare topic JSON instead undercounts by the wrapper of every topic, so a
// run with many small topics could pack "within budget" and still hand
// the chain a request no provider may take (ErrNoProvider on every retry,
// 2026-12-07). kept is empty when not even one topic fits, or when
// headBudget is 0 (no provider serves reduce, or none is local when the
// run needs one).
func fitReduceTopics(topics []mapTopic, headBudget int) (kept []mapTopic, input []byte) {
	type indexed struct {
		I int `json:"i"`
		mapTopic
	}
	build := func(kept []mapTopic) []byte {
		in := make([]indexed, len(kept))
		for i, t := range kept {
			in[i] = indexed{i, t}
		}
		b, _ := json.Marshal(map[string]any{"topics": in})
		return b
	}
	used := norm.EstimateTokens(`{"topics":[]}`)
	for i, t := range topics {
		j, _ := json.Marshal(indexed{i, t})
		tk := norm.EstimateTokens(string(j))
		if used+tk+promptOverhead > headBudget {
			break // lowest-weight topics are dropped first
		}
		kept = append(kept, t)
		used += tk
	}
	input = build(kept)
	// EstimateTokens is not additive (ascii/4 rounding), so verify the
	// exact input the chain will judge and shed from the tail if needed.
	for len(kept) > 0 && norm.EstimateTokens(string(input))+promptOverhead > headBudget {
		kept = kept[:len(kept)-1]
		input = build(kept)
	}
	return kept, input
}

// fallbackReduce builds a result straight from the map topics (highest
// weight first, at most 10, up to 5 notes each) when the reduce reply could
// not be read: unmerged, but nothing the map step found is lost.
func fallbackReduce(kept []mapTopic, valid map[string]bool, pr prompts) reduceOut {
	out := reduceOut{Headline: pr.noHeadline}
	for _, t := range kept {
		ids := filterIDs(t.NoteIDs, valid, 5)
		if len(ids) == 0 {
			continue
		}
		out.Topics = append(out.Topics, reduceTopic{Title: t.Title, Summary: t.Summary, NoteIDs: ids, Importance: t.Weight})
		if len(out.Topics) >= 10 {
			break
		}
	}
	return out
}

// errFinished: Reduce / Redo of a finished run, whose notes and map results
// were deleted when it ended (retention).
var errFinished = errors.New("run finished: its notes and map results were deleted when it ended")

// Redo re-runs the reduce step of a stored run, saves the new result and puts
// the run back to delivering so the next worker tick sends it again (an
// operator command: the DM slot is reset on purpose). Only an unfinished
// run can be redone: a finished run's notes and map results were deleted
// when it ended (retention).
func (e *Engine) Redo(ctx context.Context, runID string) error {
	e.defaults()
	r, err := e.Store.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if r.State == store.StateDone || r.State == store.StateFailed {
		return errFinished
	}
	src, err := e.source(ctx, r)
	if err != nil {
		return err
	}
	out, err := e.Reduce(ctx, runID)
	if err != nil {
		return err
	}
	if err := e.finish(ctx, src, r, out); err != nil {
		return err
	}
	return e.Store.SetDMState(ctx, runID, "")
}

// ---- final result ----

// ResultVersion is the result_json format written since 2026-11-28
// (retention): a note is kept as its URL and a short excerpt, never its
// text. Results without it are converted at startup (MigrateResults).
const ResultVersion = 2

// NoteRef is a note as a saved result keeps it: where it is (URL), a short
// excerpt (mfm.Excerpt: the first retention.excerpt_chars characters, or the
// CW text for a CW note) and who wrote it. The note's text is never stored
// in a result.
type NoteRef struct {
	URL     string `json:"url"`
	Excerpt string `json:"excerpt"`
	// CW: the note has a content warning; Excerpt is its CW text.
	CW bool `json:"cw,omitempty"`
	// Author is shown on the page ("@user" / "@user@host"); no display name
	// is stored.
	Author string `json:"author"`
	// Thread: replies merged into this note's conversation (shown as
	// "会話 N件" with the note itself); 0 for a single note.
	Thread int `json:"thread,omitempty"`
}

// ConvSize is the number of notes in the note's conversation (itself and
// the merged replies), 0 for a single note.
func (n NoteRef) ConvSize() int {
	if n.Thread == 0 {
		return 0
	}
	return n.Thread + 1
}

type Topic struct {
	Title      string    `json:"title"`
	Summary    string    `json:"summary"`
	Notes      []NoteRef `json:"notes"`
	Importance int       `json:"importance"`
}
type Notable struct {
	Note   NoteRef `json:"note"`
	Reason string  `json:"reason"`
}
type Stats struct {
	Fetched         int  `json:"fetched"`
	Summarized      int  `json:"summarized"`
	ExcludedPrivate int  `json:"excluded_private"`
	ExcludedBot     int  `json:"excluded_bot"`
	ExcludedLow     int  `json:"excluded_low"`
	ExcludedMuted   int  `json:"excluded_muted,omitempty"` // muted on a group member's account (the union)
	MergedReplies   int  `json:"merged_replies"`           // replies merged into their conversation's first note
	Deduped         int  `json:"deduped,omitempty"`        // sightings merged into the same post from another source
	AllocatedOut    int  `json:"allocated_out,omitempty"`  // included units dropped by allocation
	Thinned         int  `json:"thinned,omitempty"`        // of those, dropped by time-bucket thinning
	Truncated       bool `json:"truncated"`
	Mentions        int  `json:"mentions"`
	MentionsHidden  int  `json:"mentions_hidden"`
	ChunksFailed    int  `json:"chunks_failed,omitempty"` // map chunks dropped (no valid JSON after retries)
	// FeedFromMs: the home timeline ended inside the period, and the oldest
	// note it gave was posted then (the period's end when it gave none).
	// 0 = the timeline reached the period's start.
	FeedFromMs int64 `json:"feed_from_ms,omitempty"`
}

// Excluded is how many fetched notes were not summarized (private,
// bot/#nobot, too short, merged replies, ...), for the one-line display.
func (s Stats) Excluded() int {
	if n := s.Fetched - s.Summarized; n > 0 {
		return n
	}
	return 0
}

// SourceStat is one fetch source's outcome, as the result keeps it.
type SourceStat struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Kind       string `json:"kind"`
	Account    string `json:"account,omitempty"` // "@user@host" of the source account
	Fetched    int    `json:"fetched"`
	Summarized int    `json:"summarized"` // conversation units attributed to this source
	Truncated  bool   `json:"truncated,omitempty"`
	FeedShort  bool   `json:"feed_short,omitempty"`
	FeedFromMs int64  `json:"feed_from_ms,omitempty"`
	// OldestMs is the oldest note this source gave (timeline-entry
	// time): with Truncated, the effective start of the summary.
	OldestMs int64 `json:"oldest_ms,omitempty"`
	// Guarantee is the source's allocation minimum (conversation
	// units, min(1000, max_notes)). It is a floor within what was
	// fetched and passed screening, not a promise to fetch
	// deeper: a timeline of long reply chains folds below it.
	Guarantee int    `json:"guarantee,omitempty"`
	Failed    bool   `json:"failed,omitempty"`
	Error     string `json:"error,omitempty"`
}

type Result struct {
	Version int    `json:"version"` // ResultVersion
	RunID   string `json:"run_id"`
	// Target is what was summarized: "htl" / "ltl" / "both" / "group"
	// (absent on results from before schema version 5 = htl).
	Target string `json:"target,omitempty"`
	// Sources is each fetch source's outcome (absent on old results).
	Sources []SourceStat `json:"sources,omitempty"`
	Period  struct {
		SinceMs int64 `json:"since_ms"`
		UntilMs int64 `json:"until_ms"`
	} `json:"period"`
	// Private is true when followers-only notes (local LLM only) or
	// login-only notes (kmyblue) were summarized.
	// nil on results saved before 2026-11-28 (see web).
	Private  *bool  `json:"private,omitempty"`
	Lang     string `json:"lang,omitempty"`
	Account  string `json:"account"`
	Stats    Stats  `json:"stats"`
	Headline string `json:"headline"`
	// Zatsu is the 雑まとめ (see internal/zatsu): joke texts stitched
	// mechanically from the summarized notes' fragments at finish time —
	// Zatsu is the long one (大盛り一杯), ZatsuShorts the short ones
	// (小鉢三つ). Shown in the summary page's side column only when the
	// owner turned it on; never in the DM, the daily summary text or the
	// downloads. Absent when there was not enough safe material.
	Zatsu       string    `json:"zatsu,omitempty"`
	ZatsuShorts []string  `json:"zatsu_shorts,omitempty"`
	Topics      []Topic   `json:"topics"`
	Notable     []Notable `json:"notable"`
	Mentions    []NoteRef `json:"mentions"`
	// MentionGroups is the mentions frame split by member
	// account (group runs only; Mentions stays the flat union).
	MentionGroups []MentionGroup `json:"mention_groups,omitempty"`
	// Warnings are partial failures the page must say out loud
	// (a mute list not read, an account's mentions missing).
	Warnings []string `json:"warnings,omitempty"`
}

// MentionGroup is one member account's mentions in a group run.
type MentionGroup struct {
	Account string    `json:"account"` // "@user@host"
	Notes   []NoteRef `json:"notes"`
}

func (e *Engine) finish(ctx context.Context, src *runSource, r *store.Run, out reduceOut) error {
	notes, rows, err := e.loadNorm(ctx, r.ID, "tl")
	if err != nil {
		return err
	}
	byID := map[string]norm.NormNote{}
	var st Stats
	st.Fetched = len(notes)
	if r.FeedShort {
		st.FeedFromMs = r.UntilMs
		for _, n := range notes {
			st.FeedFromMs = min(st.FeedFromMs, n.CreatedMs)
		}
	}
	srcRows, err := e.Store.RunSources(ctx, r.ID)
	if err != nil {
		return err
	}
	for _, rs := range srcRows {
		if rs.Truncated {
			st.Truncated = true
		}
		// fetched exactly the cap: older notes may exist beyond
		// it (the pre-run_sources rule, now per source)
		if sp := src.spec(rs.SourceKey); sp != nil && sp.FetchCap > 0 && rs.Fetched >= sp.FetchCap {
			st.Truncated = true
		}
		if rs.FeedShort && rs.FeedFromMs.Valid && (st.FeedFromMs == 0 || rs.FeedFromMs.Int64 < st.FeedFromMs) {
			st.FeedFromMs = rs.FeedFromMs.Int64
		}
	}
	if len(srcRows) == 0 && len(notes) >= e.Opt.MaxNotes {
		st.Truncated = true // a run from before run_sources
	}
	private := false
	var included []norm.NormNote
	for i, rn := range rows {
		byID[notes[i].Ref()] = notes[i]
		switch rn.Excluded.String {
		case "":
			st.Summarized++
			private = private || notes[i].NeedsLocal() || notes[i].LoginOnly()
			included = append(included, notes[i])
		case norm.ExcludedDuplicate:
			st.Deduped++
		case norm.ExcludedAllocated:
			st.AllocatedOut++
			st.Thinned++
		case norm.ExcludedThread:
			st.MergedReplies++
			private = private || notes[i].LoginOnly() // merged into a summarized conversation
		case norm.ExcludedPrivate:
			st.ExcludedPrivate++
		case norm.ExcludedBot, norm.ExcludedNoBot:
			st.ExcludedBot++
		case norm.ExcludedLow:
			st.ExcludedLow++
		case norm.ExcludedMuted:
			st.ExcludedMuted++
		}
	}
	bare := bareRefs(included)
	ref := func(id string) NoteRef {
		if n, ok := byID[id]; ok {
			return e.noteRef(n)
		}
		return e.noteRef(byID[bare[id]])
	}
	var res Result
	res.Version = ResultVersion
	res.RunID = r.ID
	res.Private = &private
	res.Lang = r.Lang
	res.Period.SinceMs, res.Period.UntilMs = r.SinceMs, r.UntilMs
	res.Account = src.Owner()
	res.Target = r.Target
	for _, rs := range srcRows {
		ss := SourceStat{Key: rs.SourceKey, Kind: rs.Kind, Fetched: rs.Fetched,
			Truncated: rs.Truncated, FeedShort: rs.FeedShort,
			Failed: rs.State == store.SourceFailed, Error: rs.Error.String}
		if rs.FeedFromMs.Valid {
			ss.FeedFromMs = rs.FeedFromMs.Int64
		}
		if sp := src.spec(rs.SourceKey); sp != nil {
			ss.Label = sp.Label
			ss.Guarantee = sp.Guarantee
			if sp.acc != nil {
				ss.Account = "@" + sp.acc.Username + "@" + sp.acc.Host
			}
		}
		if ss.Account == "" && rs.AccountID == src.acc.ID {
			ss.Account = src.Owner()
		}
		if ss.Label == "" {
			ss.Label = ss.Account
		}
		for i, rn := range rows {
			if rn.SourceKey == rs.SourceKey && (ss.OldestMs == 0 || rn.CreatedMs < ss.OldestMs) {
				ss.OldestMs = rn.CreatedMs
			}
			if rn.Excluded.String != "" {
				continue
			}
			for _, k := range notes[i].Sources {
				if k == rs.SourceKey {
					ss.Summarized++
				}
			}
			// notes stored before sources were recorded belong to the
			// run's only source
			if len(notes[i].Sources) == 0 && len(srcRows) == 1 {
				ss.Summarized++
			}
		}
		res.Sources = append(res.Sources, ss)
	}
	// LLM text is kept as plain text with **bold** only (see mfm.CleanMarkdown);
	// DMs defuse MFM on top of that (mfm.ForNote), pages render the bold.
	res.Headline = mfm.CleanMarkdown(out.Headline)
	for _, t := range out.Topics {
		tp := Topic{Title: mfm.CleanMarkdown(t.Title), Summary: mfm.CleanMarkdown(t.Summary), Importance: t.Importance}
		for _, id := range t.NoteIDs {
			tp.Notes = append(tp.Notes, ref(id))
		}
		res.Topics = append(res.Topics, tp)
	}
	for _, n := range out.Notable {
		res.Notable = append(res.Notable, Notable{Note: ref(n.NoteID), Reason: mfm.CleanMarkdown(n.Reason)})
	}
	mentions, mentionRows, err := e.loadNorm(ctx, r.ID, "mention")
	if err != nil {
		return err
	}
	// newest first; a group run also splits the frame by member
	// account (the flat list is the union, deduplicated by URL:
	// a note mentioning two members is one entry there, and one
	// in each member's group)
	seenMention := map[string]bool{}
	groupIdx := map[string]int{}
	for i := len(mentions) - 1; i >= 0; i-- {
		m := mentions[i]
		st.Mentions++
		if m.Vis != "public" && m.Vis != "home" {
			st.MentionsHidden++ // the page is reachable by URL; never show private mentions
			continue
		}
		nr := e.noteRef(m)
		if !seenMention[nr.URL] {
			seenMention[nr.URL] = true
			res.Mentions = append(res.Mentions, nr)
		}
		if r.Target == store.TargetGroup {
			key := mentionRows[i].SourceKey
			gi, ok := groupIdx[key]
			if !ok {
				label := key
				for i := range src.specs {
					if mentionKey(src.specs[i].AccountID) == key && src.specs[i].Acct != "" {
						label = src.specs[i].Acct
						break
					}
				}
				res.MentionGroups = append(res.MentionGroups, MentionGroup{Account: label})
				gi = len(res.MentionGroups) - 1
				groupIdx[key] = gi
			}
			res.MentionGroups[gi].Notes = append(res.MentionGroups[gi].Notes, nr)
		}
	}
	// member order (owner first), not newest-mention order
	if len(res.MentionGroups) > 1 {
		order := map[string]int{}
		for i, sp := range accountSpecs(src.specs) {
			order[sp.Acct] = i
		}
		sort.SliceStable(res.MentionGroups, func(i, j int) bool {
			return order[res.MentionGroups[i].Account] < order[res.MentionGroups[j].Account]
		})
	}
	res.Warnings = e.warnings(ctx, r.ID)
	if chunks, err := e.Store.ChunkResults(ctx, r.ID); err == nil {
		for _, c := range chunks {
			var m mapOut
			if json.Unmarshal([]byte(c), &m) == nil && m.Failed {
				st.ChunksFailed++
			}
		}
	} else {
		return err
	}
	res.Stats = st
	// 雑まとめ: built here, at finish time, from the notes just summarized
	// (never at display time, so a run's page is stable). Deterministic in
	// the run ID. See internal/zatsu for the safety rules.
	res.Zatsu, res.ZatsuShorts = zatsu.FromNotes(included, r.ID)
	sj, _ := json.Marshal(st)
	rj, _ := json.Marshal(res)
	pid := secret.RandomID(16)
	if r.PublicID.Valid {
		pid = r.PublicID.String
	}
	// No topics means no summary was made (nothing in the period, every
	// chunk failed, or nothing worth a topic): it does not use up the cap.
	if err := e.Store.FinishRun(ctx, r.ID, pid, string(sj), string(rj), len(res.Topics) == 0); err != nil {
		return err
	}
	e.logUsage(r.ID, st.ChunksFailed)
	return nil
}

// noteRef is what the result keeps of a note: URL, excerpt and author.
func (e *Engine) noteRef(n norm.NormNote) NoteRef {
	return NoteRef{URL: n.URL, Excerpt: mfm.Excerpt(n.Text, n.CW, n.HasCW, e.Opt.ExcerptChars), CW: n.HasCW,
		Author: n.Author, Thread: n.ThreadCount}
}

// ---- deliver ----

// stepDeliver sends the summary once. The DM slot is claimed before sending
// (store.ClaimDM): a worker that died mid-send, or a send whose result is
// unknown (timeout, gateway error), is not repeated; the run still
// finishes, and the page has the summary.
func (e *Engine) stepDeliver(ctx context.Context, src *runSource, r *store.Run) error {
	var res Result
	if err := json.Unmarshal([]byte(r.ResultJSON.String), &res); err != nil {
		return err
	}
	link := strings.TrimSuffix(e.Opt.BaseURL, "/") + "/s/" + r.PublicID.String
	switch r.DMState {
	case "":
		ok, err := e.Store.ClaimDM(ctx, r.ID)
		if err != nil {
			return err
		}
		if !ok { // claimed meanwhile; look again next tick
			return nil
		}
		err = src.Deliver(ctx, r, &res, link)
		var ue *unresolvedError
		switch {
		case err == nil:
			if err := e.Store.SetDMState(ctx, r.ID, store.DMSent); err != nil {
				return err
			}
		case errors.As(err, &ue):
			// the summary exists; the page is reachable from /run/{id}
			e.Log.Warn("delivery: recipient not found on the bot's server; summary kept on its page", "run", r.ID)
			if err := e.Store.SetDMState(ctx, r.ID, store.DMUnresolved); err != nil {
				return err
			}
		case misskey.SendUnknown(err):
			e.Log.Warn("delivery: result unknown, not sending again", "run", r.ID, "err", err)
			if err := e.Store.SetDMState(ctx, r.ID, store.DMUnknown); err != nil {
				return err
			}
		default:
			if serr := e.Store.SetDMState(ctx, r.ID, ""); serr != nil {
				return serr
			}
			return err
		}
	case store.DMSending:
		e.Log.Warn("delivery: an earlier attempt stopped mid-send; not sending again", "run", r.ID)
		if err := e.Store.SetDMState(ctx, r.ID, store.DMUnknown); err != nil {
			return err
		}
	}
	if r.Target == store.TargetHTL && advancesLastUntil(r.PeriodKind) {
		if err := e.Store.SetLastUntil(ctx, r.AccountID, r.UntilMs); err != nil {
			return err
		}
	}
	// a group run moves the group's own mark, never a member's
	// individual one; a group dissolved mid-run just loses it
	if r.Target == store.TargetGroup && advancesLastUntil(r.PeriodKind) && r.GroupID != "" {
		if err := e.Store.SetGroupLastUntil(ctx, r.GroupID, r.UntilMs); err != nil {
			e.Log.Warn("group last_until not moved", "run", r.ID, "err", err)
		}
	}
	return e.Store.Advance(ctx, r.ID, store.StateDone, nil, 0)
}

// advancesLastUntil: a run with an explicit period ("3時間") covers only
// that window, so "since the previous summary" stays where it was. The
// caller also requires the home target: last_until_ms is the home
// timeline's mark, and a local/both run must not move it.
func advancesLastUntil(kind string) bool {
	return kind != store.PeriodExplicit && kind != store.PeriodDaily
}

// unresolvedError: the bot's server could not find the requester (web-started
// run of a user the bot cannot reach).
type unresolvedError struct{ err error }

func (e *unresolvedError) Error() string { return "recipient not found: " + e.err.Error() }
func (e *unresolvedError) Unwrap() error { return e.err }

// botDM sends a direct (specified) note from the bot to the run's owner.
// Bot-started runs reply to the triggering mention (or, if that note is gone,
// send the same note without replyId); web-started runs look the owner up on
// the bot's server (resolving remote users over ActivityPub). Errors of the
// bot's calls are *BotError.
func (e *Engine) botDM(ctx context.Context, r *store.Run, text string) error {
	n := misskey.NoteCreate{Visibility: "specified"}
	if r.TriggerKind == "bot" && r.ReplyNoteID.Valid {
		n.Text = r.ReplyAcct.String + " " + text
		n.VisibleUserIDs = []string{r.ReplyUserID.String}
		n.ReplyID = r.ReplyNoteID.String
	} else {
		acc, err := e.Store.GetAccount(ctx, r.AccountID)
		if err != nil {
			return err
		}
		u, err := e.Bot.UserByName(ctx, acc.Username, acc.Host) // as DMAccount, with the run's error kinds
		if err != nil {
			if misskey.IsClientError(err) {
				return &unresolvedError{err}
			}
			return &BotError{fmt.Errorf("resolve %s@%s on bot server: %w", acc.Username, acc.Host, err)}
		}
		n.Text = u.Acct() + " " + text
		n.VisibleUserIDs = []string{u.ID}
	}
	return SendDM(ctx, e.Bot, n)
}

// SendDM posts n with the bot; when the reply target is gone it posts the
// same specified note without replyId. Errors are *BotError.
func SendDM(ctx context.Context, bot *misskey.Client, n misskey.NoteCreate) error {
	_, err := bot.NotesCreate(ctx, n)
	if err != nil && n.ReplyID != "" && misskey.IsReplyTargetGone(err) {
		n.ReplyID = ""
		_, err = bot.NotesCreate(ctx, n)
	}
	if err != nil {
		return &BotError{err}
	}
	return nil
}

// dmText prepares LLM-written text (the headline) for a DM: URLs are
// removed unless fedisum itself put them in the result (the page link, the
// original notes' URLs), so a prompt-injected link cannot ride on the bot's
// DM; then MFM syntax is defused (mfm.ForNote).
func dmText(text string, res *Result, link string) string {
	allowed := map[string]bool{link: true}
	for _, t := range res.Topics {
		for _, n := range t.Notes {
			allowed[n.URL] = true
		}
	}
	for _, n := range res.Notable {
		allowed[n.Note.URL] = true
	}
	text = reURL.ReplaceAllStringFunc(text, func(u string) string {
		if allowed[u] {
			return u
		}
		return ""
	})
	return mfm.ForNote(strings.Join(strings.Fields(text), " "))
}

var reURL = regexp.MustCompile(`(?i)https?://[^\s<>"'）」』】]+`)

// ---- starting runs (shared by web and bot) ----

// ErrLimit is returned (wrapped in *store.LimitError, which carries the time
// a new run is accepted again) when the per-user daily run cap is reached.
var ErrLimit = store.ErrLimit

type Limits struct {
	MaxPeriodDays int
	RunsPerDay    int
}

// BotTrigger identifies the mention a bot-started run replies to.
type BotTrigger struct {
	NoteID string // mention note id, as seen by the bot's server
	UserID string // requester id, as seen by the bot's server
	Acct   string // "@user" or "@user@host" for the reply text
}

// Period is a run's time window [Since, Until) and how it was chosen.
type Period struct {
	Since, Until int64
	Kind         string // store.Period*
	Capped       bool   // cut at MaxPeriodDays
}

// Label renders the period for replies: 「前回以降」「直近3時間(指定)」
// 「直近7日(上限)」「前回以降(上限の7日で切りました)」「直近7日(初回)」.
func (p Period) Label() string {
	d := PeriodLabel(time.Duration(p.Until-p.Since) * time.Millisecond)
	switch p.Kind {
	case store.PeriodExplicit:
		if p.Capped {
			return "直近" + d + "(上限)"
		}
		return "直近" + d + "(指定)"
	case store.PeriodFirst:
		return "直近" + d + "(初回)"
	case store.PeriodDaily:
		return "直近" + d + "(毎日のまとめ)"
	case store.PeriodSinceLast:
		if p.Capped {
			return "前回以降(上限の" + d + "で切りました)"
		}
		return "前回以降"
	}
	return "直近" + d
}

// ActivePeriod picks an active run's window ending at until: the last d when
// d > 0 (an explicit "3時間"), else since the previous summary; either way at
// most MaxPeriodDays.
func ActivePeriod(a *store.Account, lim Limits, d time.Duration, until int64) Period {
	maxMs := int64(lim.MaxPeriodDays) * 86400 * 1000
	floor := until - maxMs
	p := Period{Until: until}
	switch {
	case d > 0:
		p.Kind, p.Since = store.PeriodExplicit, until-d.Milliseconds()
	case a.LastUntilMs.Valid:
		p.Kind, p.Since = store.PeriodSinceLast, a.LastUntilMs.Int64
	default:
		p.Kind, p.Since = store.PeriodFirst, floor
	}
	if maxMs > 0 && p.Since < floor {
		p.Since, p.Capped = floor, p.Kind != store.PeriodFirst
	}
	if p.Since >= p.Until { // e.g. the previous summary ended after this mention
		p.Since = p.Until - 60*1000
	}
	return p
}

// ErrTargetNotYet: the target is not one a run can start with.
var ErrTargetNotYet = errors.New("target not supported")

// StartActive queues an active run of target (store.TargetHTL /
// TargetLTL / TargetBoth / TargetGroup; "" = htl) over
// ActivePeriod(a, lim, d, until) (GroupPeriod for a group run)
// (until <= 0 means now). The "since the last summary" mark belongs to
// the home timeline, so a local or both run without an explicit period
// covers the last 24 hours instead and does not move the mark. A both
// run takes two slots of the daily cap, secured at start; with fewer
// than two left it cannot start. If the user already has an
// unfinished run, that run is returned with created=false; at the
// daily cap it returns a *store.LimitError (errors.Is ErrLimit).
func StartActive(ctx context.Context, st *store.Store, a *store.Account, lim Limits, bot *BotTrigger, d time.Duration, until int64, target string) (*store.Run, Period, bool, error) {
	if target == "" {
		target = store.TargetHTL
	}
	if target != store.TargetHTL && target != store.TargetLTL && target != store.TargetBoth && target != store.TargetGroup {
		return nil, Period{}, false, ErrTargetNotYet
	}
	if until <= 0 {
		until = store.Now()
	}
	if target == store.TargetGroup {
		// the group's own "since the previous summary" mark;
		// ErrNoGroup when a is in no group. The weight is the
		// member count, against the owner's quota.
		g, _, err := st.GroupOf(ctx, a.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, Period{}, false, ErrNoGroup
		}
		if err != nil {
			return nil, Period{}, false, err
		}
		p := GroupPeriod(g, lim, d, until)
		run, created, err := startGroupRun(ctx, st, a, lim, p)
		return run, p, created, err
	}
	if target != store.TargetHTL && d <= 0 {
		d = DailyWindow
	}
	p := ActivePeriod(a, lim, d, until)
	run, created, err := startRun(ctx, st, a.ID, store.OwnerKey(a.Host, a.RemoteUserID), p, lim, bot, "", target)
	return run, p, created, err
}

// StartRun queues an active run "since the last summary" up to now (web).
func StartRun(ctx context.Context, st *store.Store, a *store.Account, lim Limits, bot *BotTrigger) (*store.Run, error) {
	run, _, _, err := StartActive(ctx, st, a, lim, bot, 0, 0, store.TargetHTL)
	return run, err
}

// DailyWindow is the period of a daily summary.
const DailyWindow = 24 * time.Hour

// StartDaily queues the account's daily summary over the last DailyWindow
// ending at until, over the account's daily target (DailyTargetOf). It
// does not move "since the previous summary". A home or local daily
// summary is not counted in runs_per_day; a both daily summary counts
// one extra slot, reserved when the mode was set (store/reserve.go).
// created is false when the user already has an unfinished run (that
// run is returned and nothing is queued, and no reservation is spent).
func StartDaily(ctx context.Context, st *store.Store, a *store.Account, until int64) (*store.Run, bool, error) {
	p := Period{Since: until - DailyWindow.Milliseconds(), Until: until, Kind: store.PeriodDaily}
	return startRun(ctx, st, a.ID, store.OwnerKey(a.Host, a.RemoteUserID), p, Limits{}, nil, "", DailyTargetOf(a))
}

func startRun(ctx context.Context, st *store.Store, ownerID, ownerKey string, p Period, lim Limits, bot *BotTrigger, lang, target string) (*store.Run, bool, error) {
	run := store.Run{ID: secret.RandomID(12), AccountID: ownerID, SinceMs: p.Since, UntilMs: p.Until, TriggerKind: "web",
		OwnerKey: ownerKey, PeriodKind: p.Kind, Lang: lang, NoQuota: p.Kind == store.PeriodDaily, Target: target}
	if target == store.TargetBoth {
		run.Weight = 2 // one slot per source
		if p.Kind == store.PeriodDaily {
			run.Weight = 1 // the free daily slot covers the other source
		}
	}
	if p.Kind == store.PeriodDaily {
		run.TriggerKind = "daily"
	}
	if bot != nil {
		run.TriggerKind = "bot"
		run.ReplyNoteID = sql.NullString{String: bot.NoteID, Valid: true}
		run.ReplyUserID = sql.NullString{String: bot.UserID, Valid: true}
		run.ReplyAcct = sql.NullString{String: bot.Acct, Valid: true}
	}
	return st.CreateRunOnce(ctx, run, lim.RunsPerDay)
}

// LimitMessage is the reply when the daily cap is reached: the cap and when
// the next run is accepted (server local time).
func LimitMessage(err error) string {
	var le *store.LimitError
	if errors.As(err, &le) && le.NextMs > 0 {
		t := time.UnixMilli(le.NextMs).In(time.Local)
		return fmt.Sprintf("実行回数の上限(24時間に%d回、失敗した回は数えません)に達しました。次は %s から使えます。", le.Limit, t.Format("1/2 15:04 MST"))
	}
	return "実行回数の上限に達しました。時間をおいて試してください。"
}
