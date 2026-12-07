package admin

import (
	"context"
	"fmt"
	"io"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// BotReport is fedisum bot.
type BotReport struct {
	Enabled bool   `json:"enabled"`
	Host    string `json:"host,omitempty"`
	PollSec int    `json:"poll_sec,omitempty"`
	BotBeat
	// in the window
	WindowSec int64          `json:"window_sec"`
	DM        map[string]int `json:"delivery_dm"` // sent / unknown / unresolved
	// AtCap: owners who used their whole runs_per_day in the last 24 hours.
	AtCap      int          `json:"owners_at_daily_cap"`
	RunsPerDay int          `json:"runs_per_day"`
	Passive    int          `json:"passive_requesters"`
	Online     *OnlineCheck `json:"online,omitempty"`

	e *Env
}

// OnlineCheck is the result of a check that talked to another host.
type OnlineCheck struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Kind   string `json:"error_kind,omitempty"`
}

// BuildBot reads the bot's state; with online it also asks the bot's
// server who the token belongs to (/api/i, through netguard).
func BuildBot(ctx context.Context, e *Env, since time.Duration, online bool) (*BotReport, error) {
	b := &BotReport{e: e, WindowSec: int64(since / time.Second), RunsPerDay: e.Cfg.RunsPerDay}
	if e.Cfg.Bot == nil {
		return b, nil
	}
	b.Enabled, b.Host, b.PollSec = true, e.Cfg.Bot.Host, e.Cfg.Bot.PollSec
	b.BotBeat.Host = b.Host
	now := e.nowMs()
	hbs, err := e.Store.Heartbeats(ctx)
	if err != nil {
		return nil, err
	}
	if hb, ok := hbs[store.HeartbeatBotOKKey]; ok {
		b.LastOK, b.LastOKAge = e.T(hb.Ms), (now-hb.Ms)/1000
	}
	if hb, ok := hbs[store.HeartbeatBotErrKey]; ok {
		b.LastErr, b.LastErrKnd = e.T(hb.Ms), hb.Kind
	}
	if b.InProgress, b.Stale, err = e.Store.MentionCounts(ctx, now); err != nil {
		return nil, err
	}
	if b.DM, err = e.Store.DMCounts(ctx, now-since.Milliseconds()); err != nil {
		return nil, err
	}
	owners, err := e.Store.QuotaOwners(ctx, now-store.QuotaWindow.Milliseconds())
	if err != nil {
		return nil, err
	}
	for _, n := range owners {
		if b.RunsPerDay > 0 && n >= b.RunsPerDay {
			b.AtCap++
		}
	}
	if b.Passive, err = e.Store.PassiveCount(ctx); err != nil {
		return nil, err
	}
	if online {
		b.Online = e.checkBotToken(ctx)
	}
	return b, nil
}

// checkBotToken asks the bot's server for the token's account.
func (e *Env) checkBotToken(ctx context.Context) *OnlineCheck {
	bc := e.Cfg.Bot
	if bc.Token == "" {
		return &OnlineCheck{Detail: "env " + bc.TokenEnv + " is not set"}
	}
	newClient := e.NewBotClient
	if newClient == nil {
		newClient = func(host, token string, allowPrivate bool) *misskey.Client {
			return misskey.NewAllowPrivate(host, token, allowPrivate)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	me, err := newClient(bc.Host, bc.Token, e.Cfg.AllowPrivateHosts).Me(cctx)
	if err != nil {
		return &OnlineCheck{Kind: apierr.Kind(err.Error()), Detail: "/api/i: " + apierr.Redact(err.Error())}
	}
	return &OnlineCheck{OK: true, Detail: "token works: @" + me.Username + "@" + bc.Host}
}

// Text renders the bot's state.
func (b *BotReport) Text(w io.Writer) error {
	if !b.Enabled {
		_, err := fmt.Fprintln(w, "bot: off (no \"bot\" in the config)")
		return err
	}
	tw := table(w)
	line := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	line("bot", fmt.Sprintf("%s (poll every %ds; times in %s)", b.Host, b.PollSec, b.e.Zone()))
	line("last poll", fmtT(b.LastOK))
	if b.LastErr != nil {
		line("last failed poll", fmtT(b.LastErr)+" ("+dash(b.LastErrKnd)+")")
	}
	line("mentions", fmt.Sprintf("%d being handled, %d to retry", b.InProgress, b.Stale))
	line("delivery DMs (last "+Dur(time.Duration(b.WindowSec)*time.Second)+")",
		fmt.Sprintf("sent %d, unknown %d, recipient not found %d", b.DM[store.DMSent], b.DM[store.DMUnknown], b.DM[store.DMUnresolved]))
	line("at the daily cap", fmt.Sprintf("%d requester(s) (runs_per_day %d, last 24h)", b.AtCap, b.RunsPerDay))
	line("passive requesters", fmt.Sprint(b.Passive))
	if b.Online != nil {
		v := "OK: " + b.Online.Detail
		if !b.Online.OK {
			v = "FAILED: " + b.Online.Detail
		}
		line("token (online)", v)
	} else {
		line("token", "not checked (add -online to ask the bot's server)")
	}
	return tw.Flush()
}
