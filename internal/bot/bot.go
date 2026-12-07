// Package bot runs Bot mode: it polls the bot account's mentions and starts
// summary runs. For registered users the summary is computed from their own
// home timeline with the token they registered via MiAuth (active mode). For
// unregistered users it is computed without any user token (passive mode):
// the bot reads, on its own server only, whom the requester follows and those
// accounts' public/home notes. The subject is always the mention's sender.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

const cursorKey = "mentions_cursor"

type Bot struct {
	Client *misskey.Client // the bot account
	Host   string          // the bot's own server (for local requesters)
	Store  *store.Store
	// Limits is used when LimitsFunc is nil (tests).
	Limits pipeline.Limits
	// LimitsFunc returns the current limits (serve: reloaded on SIGHUP).
	// It is read once per mention, when the run is started; a run's period
	// is fixed then and never changed by a later reload.
	LimitsFunc func() pipeline.Limits
	BaseURL    string
	// AllowedHosts limits which home servers may use the bot (empty = any).
	AllowedHosts []string
	// Passive enables passive runs for unregistered requesters.
	Passive bool
	// PassiveLang is the summary language of passive runs (default "ja").
	PassiveLang string
	// MaxMentionAge: mentions older than this (by their createdAt) are
	// skipped and logged, e.g. after a long stop. 0 = no limit.
	MaxMentionAge time.Duration
	Log           *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
	// ResultDays is how long a summary is kept (retention.result_days,
	// default 7), told in the help text.
	ResultDays int

	selfID string
	// selfName is the bot's username once Init has run (read by the web
	// server's /about page from another goroutine).
	selfName atomic.Pointer[string]
	// hook, when set (tests), runs at "claim" (after the freeze check,
	// before a mention is claimed) and "start" (before a run is created).
	hook func(point string)
}

func (b *Bot) at(point string) {
	if b.hook != nil {
		b.hook(point)
	}
}

// limits is the current run limits (one snapshot per call).
func (b *Bot) limits() pipeline.Limits {
	if b.LimitsFunc != nil {
		return b.LimitsFunc()
	}
	return b.Limits
}

func (b *Bot) days() string {
	if b.ResultDays > 0 {
		return strconv.Itoa(b.ResultDays)
	}
	return "7"
}

type command int

const (
	cmdNone command = iota
	cmdSummary
	cmdHelp
	cmdForget
)

var reMention = regexp.MustCompile(`@[a-zA-Z0-9_]+(@[a-zA-Z0-9.\-]+(:[0-9]+)?)?`)

// Commands are matched against the whole mention text after removing the
// mentions, URLs, a period ("3時間", "2d"), a few connecting words (直近,
// 最近, 分, の, を …), punctuation and spaces. The rest must be exactly a
// command word plus an optional polite ending, so "まとめありがとう",
// "削除された投稿のまとめ" or "checksum" start nothing. Command words:
//
//	summary: まとめ 要約 サマリー サマリ summary summarize summarise sum
//	help:    help ヘルプ 使い方 つかいかた
//	forget:  登録解除 unregister forget me
//
// endings: て して してください てください お願い(します) please pls …
var (
	reCmdSummary = regexp.MustCompile(`^(?:まとめ|要約|サマリー?|summary|summarize|summarise|sum)(?:て|して|してください|てください|て下さい|して下さい|てほしい|お願い|お願いします|please|pls)?$`)
	reCmdHelp    = regexp.MustCompile(`^(?:help|ヘルプ|使い方|つかいかた)(?:は|を教えて|を教えてください|教えて|please)?$`)
	reCmdForget  = regexp.MustCompile(`^(?:登録解除|unregister|forgetme)(?:して|してください|して下さい|お願い|お願いします|please)?$`)
	reFiller     = regexp.MustCompile(`直近|最近|前回以降|前回から|ぶん|分|の|を|だけ`)
	rePunct      = regexp.MustCompile(`[\s、。，．,.!！?？~〜…・「」『』()（）:：;；]+`)
)

// parse reads the command from a mention. Only an explicit command triggers
// work, so replies to the bot's own posts do not start runs by accident.
func parse(text string) command {
	t := commandText(text)
	switch {
	case reCmdForget.MatchString(t):
		return cmdForget
	case reCmdHelp.MatchString(t):
		return cmdHelp
	case reCmdSummary.MatchString(t):
		return cmdSummary
	}
	return cmdNone
}

func commandText(text string) string {
	t := fold(mfm.Strip(text))
	t = reMention.ReplaceAllString(t, " ")
	t = reURL.ReplaceAllString(t, " ")
	t = stripPeriod(t)
	t = strings.ToLower(rePunct.ReplaceAllString(t, ""))
	return reFiller.ReplaceAllString(t, "")
}

// Username returns the bot account's username, "" until Init has read it.
func (b *Bot) Username() string {
	if p := b.selfName.Load(); p != nil {
		return *p
	}
	return ""
}

// Init remembers the bot's own id and, on first start, skips the backlog.
func (b *Bot) Init(ctx context.Context) error {
	me, err := b.Client.Me(ctx)
	if err != nil {
		return fmt.Errorf("bot: /api/i: %w", err)
	}
	b.selfID = me.ID
	name := me.Username
	b.selfName.Store(&name)
	cur, err := b.Store.GetKV(ctx, cursorKey)
	if err != nil || cur != "" {
		return err
	}
	latest, err := b.Client.Mentions(ctx, "", 1)
	if err != nil {
		return err
	}
	if len(latest) > 0 {
		return b.Store.SetKV(ctx, cursorKey, latest[0].ID)
	}
	return b.Store.SetKV(ctx, cursorKey, "0")
}

// mentionLease is how long one poller holds a mention while handling it.
const mentionLease = 5 * time.Minute

// Poll handles new mentions once, oldest first. It returns how many were
// handled.
//
// A mention is marked handled only after it was handled (replied to): a
// failure that may pass (429, 5xx, a network or database error) releases it
// and stops the poll without moving the cursor, so the next poll tries it
// again; a refusal that will not pass (4xx) is logged and the mention is
// given up. Each mention is claimed first (store.ClaimMention), so serve
// and a cron "work" polling at once never handle one twice. Mentions older
// than MaxMentionAge (by createdAt) are skipped and logged. While the
// server is frozen (fedisum freeze) no mention is read or handled: the
// claim itself checks the flag (store.MentionFrozen), and a mention whose
// run cannot be created because the server froze meanwhile
// (store.ErrFrozen) is released without a reply. Either way the poll ends
// without moving the cursor.
func (b *Bot) Poll(ctx context.Context) (int, error) {
	if frozen, err := b.Store.Maintenance(ctx); err != nil || frozen {
		return 0, err // fedisum freeze: mentions wait for the server that takes over
	}
	cur, err := b.Store.GetKV(ctx, cursorKey)
	if err != nil {
		return 0, err
	}
	if cur == "0" {
		cur = ""
	}
	notes, err := b.Client.MentionsSince(ctx, cur, 30)
	b.beat(ctx, err)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, n := range notes {
		if frozen, err := b.Store.Maintenance(ctx); err != nil || frozen {
			return handled, err // frozen meanwhile: leave the rest
		}
		b.at("claim")
		st, err := b.Store.ClaimMention(ctx, n.ID, mentionLease)
		if err != nil {
			return handled, err
		}
		switch st {
		case store.MentionBusy:
			return handled, nil // another poller has it; continue from here next time
		case store.MentionFrozen:
			return handled, nil // frozen since the check above: the server taking over handles it
		case store.MentionClaimed:
			if b.MaxMentionAge > 0 && !n.CreatedAt.IsZero() && b.now().Sub(n.CreatedAt) > b.MaxMentionAge {
				b.Log.Info("bot: mention too old, ignored", "note", n.ID, "created", n.CreatedAt.UTC().Format(time.RFC3339), "max_age", b.MaxMentionAge.String())
			} else if err := b.handle(ctx, n); err != nil {
				if errors.Is(err, store.ErrFrozen) {
					// frozen before its run was created: nothing was replied;
					// give it back for the server taking over
					if rerr := b.Store.ReleaseMention(ctx, n.ID); rerr != nil {
						return handled, rerr
					}
					return handled, nil
				}
				if !misskey.IsClientError(err) {
					if rerr := b.Store.ReleaseMention(ctx, n.ID); rerr != nil {
						b.Log.Warn("bot: release mention", "note", n.ID, "err", rerr)
					}
					return handled, err
				}
				b.Log.Warn("bot: mention given up", "note", n.ID, "err", err)
			}
			if err := b.Store.DoneMention(ctx, n.ID); err != nil {
				return handled, err
			}
			handled++
		}
		if err := b.Store.SetKV(ctx, cursorKey, n.ID); err != nil {
			return handled, err
		}
	}
	return handled, nil
}

// beat records the outcome of reading the mentions (fedisum status / bot):
// the time of the last read that reached the bot's server, or of the last
// failure with its kind (never its text). A failed write is only logged.
func (b *Bot) beat(ctx context.Context, err error) {
	key, hb := store.HeartbeatBotOKKey, store.Heartbeat{Ms: store.Now()}
	if err != nil {
		key, hb.Kind = store.HeartbeatBotErrKey, apierr.Kind(err.Error())
	}
	if werr := b.Store.SetHeartbeat(ctx, key, hb); werr != nil && ctx.Err() == nil {
		b.Log.Warn("bot: record poll heartbeat", "err", werr)
	}
}

func (b *Bot) allowed(host string) bool {
	if len(b.AllowedHosts) == 0 {
		return true
	}
	for _, h := range b.AllowedHosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func (b *Bot) handle(ctx context.Context, n misskey.Note) error {
	if n.UserID == b.selfID || n.User.IsBot {
		return nil
	}
	cmd := parse(deref(n.Text))
	if cmd == cmdNone {
		return nil
	}
	home := strings.ToLower(b.Host)
	if n.User.Host != nil && *n.User.Host != "" {
		home = strings.ToLower(*n.User.Host)
	}
	acct := "@" + n.User.Username + "@" + home
	trig := &pipeline.BotTrigger{NoteID: n.ID, UserID: n.UserID, Acct: acct}

	if cmd == cmdHelp {
		if b.Passive {
			return b.reply(ctx, trig, "「まとめ」(または「要約」「summary」)とだけメンションすると、あなたのタイムラインをまとめて返信します(公開・ホームのノートのみ)。\n"+
				"このサーバーのアカウントで未登録なら簡易モード: フォロー一覧が公開されている場合に、その一覧と各フォロー先のノートから作ります(他のサーバーのアカウントは登録が必要です)。期間は「3時間」「2日」などで指定でき、無ければあなたの直前の投稿以降です。\n"+
				"登録すると、あなた自身のホームタイムラインの前回以降(期間の指定も可)をまとめます(ミュート・ブロックも反映): "+b.registerURL(home)+"\n「登録解除」で登録とトークン・まとめを削除します。まとめは作ってから"+b.days()+"日で削除します。")
		}
		return b.reply(ctx, trig, "「まとめ」(または「要約」「summary」)とだけメンションすると、前回以降のあなたのホームタイムラインをまとめて返信します(公開・ホームのノートのみ)。「3時間」「2日」などで期間も指定できます。初回は登録が必要です: "+b.registerURL(home)+"\n「登録解除」で登録とトークン・まとめを削除します。まとめは作ってから"+b.days()+"日で削除します。")
	}
	if !b.allowed(home) {
		return b.reply(ctx, trig, "このbotは "+home+" のアカウントには対応していません。")
	}
	acc, err := b.Store.FindAccountByAcct(ctx, home, n.User.Username)
	if errors.Is(err, store.ErrNotFound) {
		if cmd == cmdForget {
			had, err := b.Store.DeletePassiveUser(ctx, n.UserID)
			if err != nil {
				return err
			}
			if had {
				return b.reply(ctx, trig, "登録はありません。簡易モードのまとめ(実行中のものを含む)を削除しました。bot からのダイレクト投稿は残るので、不要ならご自身で削除してください。")
			}
			return b.reply(ctx, trig, "登録はありません。")
		}
		if b.Passive && strings.EqualFold(home, b.Host) {
			return b.startPassive(ctx, n, home, trig)
		}
		if b.Passive {
			// The bot's server only knows a remote user's follows of its own
			// users, so a follow-graph summary would be mostly empty.
			return b.reply(ctx, trig, "他のサーバーのアカウントは登録が必要です(このサーバーからはあなたのフォローの大半が見えないため)。こちらから一度ログインしてください(求める権限は「アカウントの情報を見る」「ミュート・ブロック・チャンネルを見る」のみ): "+b.registerURL(home))
		}
		return b.reply(ctx, trig, "まだ登録されていません。こちらから一度ログインしてください(求める権限は「アカウントの情報を見る」のみ): "+b.registerURL(home))
	}
	if err != nil {
		return err
	}
	if cmd == cmdForget {
		if err := b.Store.DeleteAccount(ctx, acc.ID); err != nil {
			return err
		}
		if _, err := b.Store.DeletePassiveUser(ctx, n.UserID); err != nil {
			return err
		}
		return b.reply(ctx, trig, "登録を解除し、トークン・ミュート設定・まとめ(実行中のものを含む)を削除しました。bot からのダイレクト投稿は残るので、不要ならご自身で削除してください。アクセストークンはサーバーの設定(Misskey は「設定 → API」、Mastodon 系は「認証済みアプリ」)からも取り消せます。")
	}
	if prev, err := b.Store.RunByTrigger(ctx, n.ID); err == nil {
		// this mention already started a run (an earlier attempt failed
		// after that, e.g. while replying): only reply
		return b.reply(ctx, trig, ackAgain(prev))
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// An explicit period in the mention ("3時間") overrides "since the last
	// summary", as in passive mode. The period ends at the mention's time.
	d, _ := ParsePeriod(deref(n.Text))
	b.at("start")
	run, p, created, err := pipeline.StartActive(ctx, b.Store, acc, b.limits(), trig, d, b.mentionTime(n).UnixMilli())
	if errors.Is(err, pipeline.ErrLimit) {
		return b.reply(ctx, trig, pipeline.LimitMessage(err))
	}
	if err != nil {
		return err
	}
	if !created {
		return b.reply(ctx, trig, msgBusy)
	}
	if run.PeriodKind == store.PeriodSinceLast && !p.Capped {
		return b.reply(ctx, trig, "まとめ始めました。数分かかることがあります。")
	}
	return b.reply(ctx, trig, p.Label()+"のまとめを始めました。数分かかることがあります。")
}

const msgBusy = "前回のまとめをまだ作っています。できたらそちらでお知らせします。"

func ackAgain(r *store.Run) string {
	if r.State == store.StateDone || r.State == store.StateFailed {
		return "このメンションのまとめは処理済みです。"
	}
	return "まとめ始めました。数分かかることがあります。"
}

// mentionTime is the mention's createdAt (not when it is processed), so a
// mention handled late still covers the period up to when it was written.
func (b *Bot) mentionTime(n misskey.Note) time.Time {
	now := b.now()
	if n.CreatedAt.IsZero() || n.CreatedAt.After(now) {
		return now
	}
	return n.CreatedAt
}

func (b *Bot) registerURL(host string) string {
	return pipeline.RegisterURL(b.BaseURL, host, "")
}

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Period defaults for passive runs.
const (
	defaultPassivePeriod = 24 * time.Hour
	minDerivedPeriod     = time.Hour // floor when derived from the requester's last note
)

// startPassive queues a passive run for an unregistered requester.
// Lookups here are best effort: a failure only loses the following count or
// falls back to the default period, so the mention is never dropped. One
// exception: when the requester's followingVisibility says the follow
// list is not public, the mention is refused on the spot (no run), even
// if the server would return the list; the setting is honored over the
// server's enforcement. A failed lookup cannot judge the setting, so the
// run is queued and pipeline.stepFollowing re-checks before reading.
func (b *Bot) startPassive(ctx context.Context, n misskey.Note, home string, trig *pipeline.BotTrigger) error {
	if prev, err := b.Store.RunByTrigger(ctx, n.ID); err == nil {
		return b.reply(ctx, trig, ackAgain(prev))
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	lim := b.limits() // one snapshot: the cap here and in StartPassiveRun agree
	now := b.mentionTime(n)
	d, how := b.period(ctx, n, now)
	if max := time.Duration(lim.MaxPeriodDays) * 24 * time.Hour; max > 0 && d > max {
		d, how = max, "上限"
	}
	pu := store.PassiveUser{ID: "p" + secret.RandomID(12), Host: home, Username: n.User.Username, BotUserID: n.UserID}
	if us, err := b.Client.UsersShow(ctx, []string{n.UserID}); err == nil && len(us) == 1 {
		if us[0].FollowingHidden() {
			return b.reply(ctx, trig, "フォロー一覧が公開されていないため、登録なしの簡易モードではまとめを作れません。登録すると、あなた自身のホームタイムラインからまとめを作れます: "+b.registerURL(home))
		}
		if us[0].FollowingCount != nil {
			pu.FollowingCount.Int64, pu.FollowingCount.Valid = int64(*us[0].FollowingCount), true
		}
	} else if err != nil {
		b.Log.Warn("bot: requester lookup failed; continuing without it", "user", n.UserID, "err", err)
	}
	u, err := b.Store.UpsertPassiveUser(ctx, pu)
	if err != nil {
		return err
	}
	lang := b.PassiveLang
	if lang == "" {
		lang = "ja"
	}
	b.at("start")
	_, created, err := pipeline.StartPassiveRun(ctx, b.Store, u, lim, trig, now.Add(-d).UnixMilli(), now.UnixMilli(), lang)
	if errors.Is(err, pipeline.ErrLimit) {
		return b.reply(ctx, trig, pipeline.LimitMessage(err))
	}
	if err != nil {
		return err
	}
	if !created {
		return b.reply(ctx, trig, msgBusy)
	}
	return b.reply(ctx, trig, "登録なしの簡易モードで、直近"+pipeline.PeriodLabel(d)+"("+how+")のまとめを作り始めました。"+
		"あなたのフォロー一覧と、各フォロー先の公開・ホームのノートから作るので、数分〜十数分かかることがあります。")
}

// period picks a passive run's length: explicit in the mention, else since
// the requester's previous note (as seen on the bot's server), else 24h.
func (b *Bot) period(ctx context.Context, n misskey.Note, now time.Time) (time.Duration, string) {
	if d, ok := ParsePeriod(deref(n.Text)); ok {
		return d, "指定"
	}
	last, err := b.Client.LatestNoteBefore(ctx, n.UserID, n.ID)
	if err != nil {
		b.Log.Warn("bot: requester's last note lookup failed; using the default period", "user", n.UserID, "err", err)
	}
	if err != nil || last == nil || last.CreatedAt.IsZero() {
		return defaultPassivePeriod, "既定"
	}
	d := now.Sub(last.CreatedAt)
	if d < minDerivedPeriod {
		d = minDerivedPeriod
	}
	return d, "前回の投稿以降"
}

// reply answers the mention with a specified note to its author (without
// replyId if the mention is gone by now).
func (b *Bot) reply(ctx context.Context, t *pipeline.BotTrigger, text string) error {
	return pipeline.SendDM(ctx, b.Client, misskey.NoteCreate{
		Text:           t.Acct + " " + text,
		Visibility:     "specified",
		VisibleUserIDs: []string{t.UserID},
		ReplyID:        t.NoteID,
	})
}

// Run polls until ctx is done.
func (b *Bot) Run(ctx context.Context, every time.Duration) {
	for {
		if err := b.Init(ctx); err == nil {
			break
		} else {
			b.Log.Error("bot init", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		wait := time.Duration(0)
		if _, err := b.Poll(ctx); err != nil {
			var rl *misskey.RateLimitError
			if errors.As(err, &rl) {
				wait = rl.RetryAfter
			}
			b.Log.Warn("bot poll", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
