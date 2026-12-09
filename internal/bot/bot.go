// Package bot runs Bot mode: it polls the bot account's mentions and starts
// summary runs. The summary is computed from the registered user's own home
// timeline with the token they registered via MiAuth; unregistered users are
// sent the registration link. The subject is always the mention's sender.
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
	// MaxMentionAge: mentions older than this (by their createdAt) are
	// skipped and logged, e.g. after a long stop. 0 = no limit.
	MaxMentionAge time.Duration
	Log           *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
	// ResultDays is how long a summary is kept (retention.result_days,
	// default 7), told in the help text.
	ResultDays int
	// GroupEnabled is the server's group_enabled: the unregister reply
	// and the help then say that group summaries stay.
	GroupEnabled bool
	// AppName is the service name (app_name, default "fedisum"), told in
	// the unregister reply.
	AppName string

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

// groupStays is the sentence the unregister reply and the help add
// while the group feature is on: the summaries of the groups the user
// was in are kept (spec §16). "" while it is off.
func (b *Bot) groupStays() string {
	if b.GroupEnabled {
		return "参加していたグループのまとめは残ります。"
	}
	return ""
}

// appName is the service name the unregister reply names ("fedisum"
// when unset, as in config).
func (b *Bot) appName() string {
	if b.AppName != "" {
		return b.AppName
	}
	return "fedisum"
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
		return b.reply(ctx, trig, "「まとめ」(または「要約」「summary」)とだけメンションすると、前回以降のあなたのホームタイムラインをまとめて返信します(公開・ホームのノートのみ)。「3時間」「2日」などで期間も指定できます。初回は登録が必要です: "+b.registerURL(home)+"\n「登録解除」で登録とトークン・まとめを削除します。"+b.groupStays()+"まとめは作ってから"+b.days()+"日で削除します。")
	}
	if !b.allowed(home) {
		return b.reply(ctx, trig, "このbotは "+home+" のアカウントには対応していません。")
	}
	acc, err := b.Store.FindAccountByAcct(ctx, home, n.User.Username)
	if errors.Is(err, store.ErrNotFound) {
		if cmd == cmdForget {
			return b.reply(ctx, trig, "登録はありません。")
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
		return b.reply(ctx, trig, "登録を解除し、トークン・まとめ(実行中のものを含む)を削除しました。アクセストークンは、"+b.appName()+"側から取り消します。もし残っている場合は、ご利用のサーバー側で消してください。"+b.groupStays())
	}
	if prev, err := b.Store.RunByTrigger(ctx, n.ID); err == nil {
		// this mention already started a run (an earlier attempt failed
		// after that, e.g. while replying): only reply
		return b.reply(ctx, trig, ackAgain(prev))
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// An explicit period in the mention ("3時間") overrides "since the last
	// summary". The period ends at the mention's time.
	d, _ := ParsePeriod(deref(n.Text))
	b.at("start")
	run, p, created, err := pipeline.StartActive(ctx, b.Store, acc, b.limits(), trig, d, b.mentionTime(n).UnixMilli(), store.TargetHTL)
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
