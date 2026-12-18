// Command fedisum summarizes a Misskey home timeline for the time you were away.
//
//	fedisum genkey                    print a new FEDISUM_SECRET
//	fedisum check    -config c.json   validate the config offline and print
//	                 the effective settings; unknown keys are errors,
//	                 settings that would not take effect are warnings
//	                 (-strict: warnings also exit 1). No DB, no network.
//	fedisum migrate  -config c.json [-dry-run]
//	                 create the database or upgrade its schema (serve and
//	                 work also do this at every start) and print the
//	                 schema version. -dry-run prints the current and
//	                 target versions and what would run, writing nothing.
//	                 A database upgraded by a newer fedisum is refused.
//	fedisum serve    -config c.json   web UI + background worker
//	                 (SIGHUP re-reads max_period_days / runs_per_day)
//	fedisum work     -config c.json   process due steps for -for, then exit (cron)
//	fedisum addtoken -config c.json -host example.com
//	                 register an account from a personal access token in
//	                 $FEDISUM_USER_TOKEN (for setups where MiAuth's callback
//	                 cannot be reached, e.g. testing). Needs read:account.
//	fedisum reduce   -config c.json -run ID
//	                 re-run only the reduce step of a stored run and print the
//	                 result as JSON without saving it (prompt tuning). With
//	                 -save, store it and re-deliver on the next work tick.
//	                 Only for unfinished runs: a run's notes and map results
//	                 are deleted when it ends.
//	fedisum rekey    -config c.json [-check] [-logout-all]
//	                 re-encrypt stored secrets with the current
//	                 FEDISUM_SECRET (keys being retired go in
//	                 FEDISUM_SECRET_PREVIOUS). Safe while serving; re-run
//	                 to resume. -check only counts values per key id and
//	                 exits 1 while any value is not on the current key.
//	                 -logout-all also deletes every login session.
//	fedisum export   -config c.json -o FILE|-
//	                 write the whole database (gzip JSON lines, one read
//	                 snapshot; the server keeps running). FILE is created
//	                 0600: it holds user handles, summaries, note URLs and
//	                 excerpts, and the encrypted tokens.
//	fedisum import   -config c.json -i FILE|- [-replace] [-drop-active] [-skip-api-tokens]
//	                 load an export into an empty database (-replace: wipe
//	                 it first); all or nothing. -drop-active fails the
//	                 unfinished runs instead of resuming them here.
//	fedisum redaily  -config c.json [-dry-run] [-account @user@host]
//	                 re-queue today's daily summaries that ended
//	                 failed, over the failed runs' own periods,
//	                 taking no runs_per_day slot and leaving the
//	                 daily reservations alone (the daily summary
//	                 is the minimum promise; its re-send is on the
//	                 house). The running serve picks the runs up.
//	                 -dry-run only lists them. -account limits the
//	                 remedy to one account (a group daily summary
//	                 matches any of its members).
//	fedisum freeze   -config c.json [-wait 20m] [-message "…"]
//	                 maintenance before a move: workers take no run, the
//	                 bot reads no mention, the web refuses changes (503)
//	                 and every page shows a maintenance banner, with the
//	                 -message (up to 200 characters, http(s) URLs linked)
//	                 if given. Waits until the steps in progress end (at
//	                 most -wait; exit 1 if some are still running).
//	fedisum unfreeze -config c.json
//	                 end the maintenance (the message is deleted too).
//
// Status commands for the administrator (admin.go, README "管理コマンド"):
// read-only, safe beside a running serve, no network unless -online; all
// take -config, -json (JSON instead of a table) and -redact (accounts as
// an opaque hash instead of @user@host). Times are in the server's zone.
//
//	fedisum status   [-since 24h] [-work-warn 3m] [-work-crit 15m] [-bot-warn 5m]
//	                 [-bot-crit 30m] [-failed-warn 1] [-failed-crit 0]
//	                 [-stuck-warn 1h] [-stuck-crit 6h] [-queue-warn 0] [-queue-crit 0]
//	                 the whole picture; exit 0 ok, 1 warn, 2 crit (also when
//	                 the database cannot be read). 0 turns a threshold off.
//	fedisum runs     [-since 24h] [-state unfinished|done|failed|STEP] [-limit 50]
//	fedisum runs show RUN_ID
//	                 runs: owner, kind, step, attempts, time taken, error
//	                 kind; show adds the chunk progress.
//	fedisum llm      providers in chain order: model, stages, rpm / tpm,
//	                 effective reasoning_effort, key env set or not, and
//	                 whether a 429 / 401 stopped it (until when).
//	fedisum tokens   the token revocation queue: queued, retrying, overdue per host.
//	fedisum bot      [-since 24h] [-online]
//	                 last poll, mentions in hand, delivery DMs, requesters at
//	                 the daily cap; -online also checks the bot token (/api/i)
//	                 and exits 1 when it fails.
//	fedisum accounts [-host H] [-limit 100]
//	fedisum accounts show @user@host
//	                 requesters: api, tokens and devices, sessions, daily
//	                 hour, last run, runs in the last 24h; show adds each
//	                 device token (label and times, never the token) and the
//	                 recent runs.
//	fedisum hosts    [-since 24h]
//	                 per server: accounts by api, OAuth app registered,
//	                 runs done / failed and the error rate,
//	                 and whether allowed_hosts lets it in.
//	fedisum gc -dry-run
//	                 what the next retention cleanup would cancel, empty and
//	                 delete, per rule (the work loop does the cleanup).
//	fedisum doctor   [-online]
//	                 config warnings, environment variables set (names only),
//	                 the database; -online also lists each provider's models
//	                 (GET base_url/models, no generation) and checks the bot
//	                 token, through netguard. Exit 0 / 1 / 2 like status.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ=Asia/Tokyo etc. on scratch images with no zoneinfo (Dockerfile ships none)

	"github.com/okinjp/fedisum/internal/bot"
	"github.com/okinjp/fedisum/internal/config"
	"github.com/okinjp/fedisum/internal/llm"
	"github.com/okinjp/fedisum/internal/misskey"
	"github.com/okinjp/fedisum/internal/norm"
	"github.com/okinjp/fedisum/internal/pipeline"
	"github.com/okinjp/fedisum/internal/secret"
	"github.com/okinjp/fedisum/internal/store"
	"github.com/okinjp/fedisum/internal/web"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	if adminCommands[cmd] {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := runAdmin(ctx, cmd, os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", "fedisum.json", "config file")
	dur := fs.Duration("for", 50*time.Second, "work: how long to run")
	tokHost := fs.String("host", "", "addtoken: Misskey host")
	runID := fs.String("run", "", "reduce: run id")
	save := fs.Bool("save", false, "reduce: save the result and re-deliver it on the next work tick")
	startRun := fs.Bool("start", false, "addtoken: also queue a summary run (delivered as a notification)")
	check := fs.Bool("check", false, "rekey: only count stored values per key id")
	logoutAll := fs.Bool("logout-all", false, "rekey: also delete every login session")
	outPath := fs.String("o", "", "export: output file, - for stdout")
	inPath := fs.String("i", "", "import: input file, - for stdin")
	replace := fs.Bool("replace", false, "import: delete everything in the database first")
	wait := fs.Duration("wait", 20*time.Minute, "freeze: how long to wait for steps in progress")
	message := fs.String("message", "", "freeze: a note from the administrator on every page's maintenance banner (up to 200 characters; \"\" deletes it)")
	dropActive := fs.Bool("drop-active", false, "import: fail unfinished runs (not counted) instead of resuming them")
	skipAPITokens := fs.Bool("skip-api-tokens", false, "import: do not import the file's API tokens")
	strict := fs.Bool("strict", false, "check: exit 1 on warnings too")
	dryRun := fs.Bool("dry-run", false, "migrate: show what would run, change nothing; redaily: list the failed daily summaries, queue nothing")
	acct := fs.String("account", "", "redaily: only this account (@user@host)")
	_ = fs.Parse(os.Args[2:])

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	switch cmd {
	case "genkey":
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			fatal(log, err)
		}
		fmt.Println(base64.StdEncoding.EncodeToString(b))
		return
	case "version":
		fmt.Println(version)
		return
	case "check":
		os.Exit(runCheck(*cfgPath, *strict, os.Stdout))
	case "migrate", "serve", "work", "addtoken", "reduce", "rekey", "export", "import", "freeze", "unfreeze", "redaily":
	default:
		usage()
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal(log, err)
	}
	log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.SlogLevel()}))
	// live holds the settings a SIGHUP reloads (serve only); every run start
	// reads its limits through limits().
	if cmd == "migrate" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := runMigrate(ctx, cfg.DB, cfg.Retention.ExcerptChars, *dryRun, os.Stdout)
		stop()
		os.Exit(code)
	}
	live := config.NewLive(cfg)
	limits := func() pipeline.Limits { return pipelineLimits(live.Limits()) }
	if cmd == "serve" || cmd == "work" {
		for _, w := range cfg.LocalWarnings(lookupIP) {
			log.Warn(w)
		}
	}
	st, err := store.Open(cfg.DB)
	if err != nil {
		fatal(log, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := st.Migrate(ctx); err != nil {
		fatal(log, err)
	}
	// results saved before 2026-11-28 kept note texts: rewrite them as
	// URL + excerpt (or delete the unreadable ones)
	if ms, err := pipeline.MigrateResults(ctx, st, cfg.Retention.ExcerptChars); err != nil {
		fatal(log, err)
	} else if ms.Converted+ms.Deleted > 0 {
		log.Info("results migrated", "converted", ms.Converted, "deleted", ms.Deleted)
	}
	if cmd == "freeze" || cmd == "unfreeze" {
		var msg *string // nil: -message not given, keep the one set before
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "message" {
				msg = message
			}
		})
		if err := freeze(ctx, st, cmd == "freeze", *wait, msg, log); err != nil {
			fatal(log, err)
		}
		return
	}
	if cmd == "redaily" {
		// a write command, but it needs no secrets and no LLM
		// chain: it only queues runs for the running serve
		if err := runRedaily(ctx, st, *acct, *dryRun, os.Stdout); err != nil {
			fatal(log, err)
		}
		return
	}
	box, err := secret.New(cfg.MasterKey, cfg.PreviousKeys...)
	if err != nil {
		fatal(log, err)
	}
	if cmd == "export" {
		if err := export(ctx, st, box, cfg, *outPath, log); err != nil {
			fatal(log, err)
		}
		return
	}
	if cmd == "import" {
		if err := importDB(ctx, st, box, cfg, *inPath, store.ImportOptions{Replace: *replace, DropActive: *dropActive, SkipAPITokens: *skipAPITokens}, log); err != nil {
			fatal(log, err)
		}
		return
	}
	if cmd == "rekey" {
		left, err := rekey(ctx, st, box, os.Stdout, *check, *logoutAll)
		if err != nil {
			fatal(log, err)
		}
		if *check && left > 0 {
			os.Exit(1)
		}
		return
	}
	if cmd == "addtoken" {
		if err := addToken(ctx, st, box, cfg, limits(), *tokHost, *startRun); err != nil {
			fatal(log, err)
		}
		return
	}
	chain, err := cfg.Chain()
	if err != nil {
		fatal(log, err)
	}
	chain.UseState(st) // provider rate-limit state survives restarts and is shared with cron "work"
	chain.Log = log
	if h, rh := chain.Head(false, llm.StageMap), chain.Head(false, llm.StageReduce); h != nil && rh != nil {
		// what the chain order decides (sizes come from the head of each step)
		log.Info("llm chain", "providers", len(chain.Providers), "map_head", h.Config().Name, "map_input", h.InputBudget(),
			"reduce_head", rh.Config().Name, "reduce_input", rh.InputBudget(), "map_parallel", chain.Fanout(cfg.Parallel))
	}
	for _, p := range chain.Providers {
		// the preset is applied silently otherwise (MODEL_ASSIGNMENT 6.2: no invisible magic)
		if c := p.Config(); c.ReasoningEffort == "" || c.ReasoningEffort == llm.ReasoningAuto {
			if re := c.EffectiveReasoningEffort(); re != "" {
				log.Info("llm reasoning_effort preset", "provider", c.Name, "model", c.Model, "reasoning_effort", re)
			}
		}
	}
	eng := &pipeline.Engine{Store: st, Box: box, LLM: chain, Log: log, Opt: pipeline.Options{
		MaxNotes:          cfg.MaxNotes,
		ChunkNotes:        cfg.ChunkNotes,
		Parallel:          cfg.Parallel,
		BaseURL:           cfg.BaseURL,
		ExcerptChars:      cfg.Retention.ExcerptChars,
		Policy:            norm.Policy{IncludeHome: *cfg.IncludeHome, IncludeFollowers: cfg.IncludeFollowers},
		AllowPrivateHosts: cfg.AllowPrivateHosts,
	}}
	if cmd == "reduce" && *save {
		if err := eng.Redo(ctx, *runID); err != nil {
			fatal(log, err)
		}
		fmt.Println("saved; run `fedisum work` to deliver")
		return
	}
	if cmd == "reduce" {
		out, err := eng.Reduce(ctx, *runID)
		if err != nil {
			fatal(log, err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", " ")
		_ = enc.Encode(out)
		return
	}

	var b *bot.Bot
	if cfg.Bot != nil {
		bc := misskey.NewAllowPrivate(cfg.Bot.Host, cfg.Bot.Token, cfg.AllowPrivateHosts)
		eng.Bot = bc
		b = &bot.Bot{Client: bc, Host: cfg.Bot.Host, Store: st, BaseURL: cfg.BaseURL, AllowedHosts: cfg.AllowedHosts, Log: log,
			MaxMentionAge: cfg.Bot.MentionAge, ResultDays: cfg.Retention.ResultDays, GroupEnabled: cfg.IsGroupEnabled(), AppName: cfg.AppName,
			LimitsFunc: limits}
	}

	if cmd == "work" {
		wctx, cancel := context.WithTimeout(ctx, *dur)
		defer cancel()
		if b != nil {
			if err := b.Init(wctx); err != nil {
				log.Error("bot init", "err", err)
			} else if _, err := b.Poll(wctx); err != nil {
				log.Warn("bot poll", "err", err)
			}
		}
		workLoop(wctx, eng, st, cfg, limits, log, cmd)
		return
	}

	srv := &web.Server{Cfg: cfg, Store: st, Box: box, Log: log, LimitsFunc: limits}
	if b != nil {
		srv.BotUsername = b.Username
		bc := eng.Bot
		// the notice of a login from a new device (bot DM)
		srv.Notify = func(ctx context.Context, acc *store.Account, text string) error {
			return pipeline.DMAccount(ctx, bc, acc, text)
		}
	}
	// SIGHUP: re-read the config file; only config.ReloadableKeys take
	// effect (runs already started keep their period), changed keys that
	// need a restart are named in a warning, and a file that fails to load
	// or validate leaves the current settings in place.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go reloadOnSignal(ctx, hup, live, *cfgPath, log)
	hs := web.NewHTTPServer(cfg.Listen, srv.Handler())
	go workLoop(ctx, eng, st, cfg, limits, log, cmd)
	if b != nil {
		go b.Run(ctx, time.Duration(cfg.Bot.PollSec)*time.Second)
		log.Info("bot mode on", "host", cfg.Bot.Host)
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	log.Info("listening", "addr", cfg.Listen, "version", version)
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal(log, err)
	}
}

// cleanupEvery: retention runs at the first tick of serve / work and then
// this often.
const cleanupEvery = 10 * time.Minute

// modelCheckEvery: how often (and once at start) each provider's model
// list is checked for a retired or deprecated model (warnings only).
const modelCheckEvery = 24 * time.Hour

// dailyEvery: how often the work loop looks for daily summaries to start.
const dailyEvery = time.Minute

// revokeEvery is how often tokens waiting in token_revocations are revoked
// (unregistering, logging out, a replaced or evicted device token).
const revokeEvery = 30 * time.Second

// Retention turns the config's retention days into store.Retention.
func Retention(cfg *config.Config) store.Retention {
	return store.Retention{
		Result:  time.Duration(cfg.Retention.ResultDays) * 24 * time.Hour,
		RunMeta: time.Duration(cfg.Retention.RunMetaDays) * 24 * time.Hour,
		MaxRun:  time.Duration(cfg.Retention.MaxRunHours) * time.Hour,
	}
}

// heartbeatEvery is how often the work loop records that it is alive
// (bot_state hb_work, read by fedisum status).
const heartbeatEvery = 30 * time.Second

func workLoop(ctx context.Context, eng *pipeline.Engine, st *store.Store, cfg *config.Config, limits func() pipeline.Limits, log *slog.Logger, cmd string) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	lastClean, lastDaily, lastModels, lastRevoke, lastBeat := time.Time{}, time.Time{}, time.Time{}, time.Time{}, time.Time{}
	allowed := func(host string) bool {
		if len(cfg.AllowedHosts) == 0 {
			return true
		}
		for _, h := range cfg.AllowedHosts {
			if strings.EqualFold(h, host) {
				return true
			}
		}
		return false
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for ctx.Err() == nil {
			did, err := eng.Tick(ctx)
			if err != nil {
				log.Error("tick", "err", err)
				break
			}
			if !did {
				break
			}
		}
		if time.Since(lastModels) > modelCheckEvery {
			// off the tick path: a slow /models must not hold up runs
			go eng.LLM.CheckModels(ctx, log)
			lastModels = time.Now()
		}
		if time.Since(lastRevoke) > revokeEvery {
			if n, err := eng.RevokeTokens(ctx); err != nil {
				log.Error("revoke tokens", "err", err)
			} else if n > 0 {
				log.Info("revoke tokens", "handled", n)
			}
			lastRevoke = time.Now()
		}
		if time.Since(lastDaily) > dailyEvery {
			if n, err := pipeline.ScheduleDailyGroups(ctx, st, time.Now(), allowed, limits().RunsPerDay, cfg.IsGroupEnabled(), log); err != nil {
				log.Error("daily", "err", err)
			} else if n > 0 {
				log.Info("daily: queued", "runs", n)
			}
			lastDaily = time.Now()
		}
		if time.Since(lastClean) > cleanupEvery {
			keep := Retention(cfg)
			if cs, err := st.Cleanup(ctx, keep); err != nil {
				log.Error("cleanup", "err", err)
			} else if cs != (store.CleanupStats{}) {
				log.Info("cleanup", "runs_cancelled", cs.RunsExpired, "results_expired", cs.ResultsExpired, "runs_deleted", cs.RunsDeleted, "orphans", cs.Orphans)
			}
			if n := eng.PruneUsage(ctx); n > 0 {
				log.Debug("usage entries dropped", "runs", n)
			}
			// SQLite: give the space of what was deleted back to the -wal
			// file's zero size (not fatal: tried again next time)
			if err := st.CheckpointWAL(ctx); err != nil && ctx.Err() == nil {
				log.Warn("wal checkpoint", "err", err)
			}
			lastClean = time.Now()
		}
		if time.Since(lastBeat) > heartbeatEvery {
			hb := store.Heartbeat{Ms: store.Now(), Cmd: cmd, Version: version, PID: os.Getpid()}
			if !lastClean.IsZero() {
				hb.CleanMs = lastClean.UnixMilli()
			}
			if err := st.SetHeartbeat(ctx, store.HeartbeatWorkKey, hb); err != nil && ctx.Err() == nil {
				log.Warn("heartbeat", "err", err)
			}
			lastBeat = time.Now()
		}
	}
}

// addToken registers an account from a personal access token. The token is
// read only from the environment so it never appears in shell history or ps.
func addToken(ctx context.Context, st *store.Store, box *secret.Box, cfg *config.Config, lim pipeline.Limits, rawHost string, start bool) error {
	tok := os.Getenv("FEDISUM_USER_TOKEN")
	if tok == "" {
		return fmt.Errorf("FEDISUM_USER_TOKEN is empty")
	}
	host, err := misskey.NormalizeHost(rawHost)
	if err != nil {
		return err
	}
	if len(cfg.AllowedHosts) > 0 && !slices.Contains(cfg.AllowedHosts, strings.ToLower(host)) {
		return fmt.Errorf("host %s is not in allowed_hosts", host)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	me, err := misskey.NewAllowPrivate(host, tok, cfg.AllowPrivateHosts).Me(cctx)
	if err != nil {
		return fmt.Errorf("i: %w", err)
	}
	enc, err := box.Seal(tok)
	if err != nil {
		return err
	}
	id, err := st.UpsertAccount(ctx, store.Account{ID: secret.RandomID(12), Host: host, RemoteUserID: me.ID, Username: me.Username, TokenEnc: enc})
	if err != nil {
		return err
	}
	acc, err := st.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	// the token is the account's "add-token" device: adding again replaces it
	if _, _, err := st.PutDeviceToken(ctx, acc, "cli:add-token", enc, store.TokenHash(tok), "add-token"); err != nil {
		return err
	}
	fmt.Printf("registered @%s@%s (account %s)\n", me.Username, host, id)
	if !start {
		return nil
	}
	run, err := pipeline.StartRun(ctx, st, acc, lim, nil)
	if err != nil {
		return err
	}
	fmt.Printf("queued run %s\n", run.ID)
	return nil
}

// reloadOnSignal re-reads the config at path each time sig delivers (SIGHUP
// in serve), until ctx ends. See config.Live.ReloadLogged.
func reloadOnSignal(ctx context.Context, sig <-chan os.Signal, live *config.Live, path string, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-sig:
			live.ReloadLogged(path, log)
		}
	}
}

// pipelineLimits converts the reloadable config limits for the pipeline.
func pipelineLimits(l config.Limits) pipeline.Limits {
	return pipeline.Limits{MaxPeriodDays: l.MaxPeriodDays, RunsPerDay: l.RunsPerDay}
}

// lookupIP resolves a local provider's host for the startup warning (2 s).
func lookupIP(host string) ([]net.IP, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, len(addrs))
	for i, a := range addrs {
		ips[i] = a.IP
	}
	return ips, nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: fedisum {genkey|check|migrate|serve|work|addtoken|reduce|rekey|export|import|freeze|unfreeze|redaily|version} [-config fedisum.json]")
	fmt.Fprintln(os.Stderr, "       fedisum {status|runs|llm|tokens|bot|accounts|hosts|gc|doctor} [-config fedisum.json] [-json] [-redact]  (read-only status, see README)")
	os.Exit(2)
}

func fatal(log *slog.Logger, err error) {
	log.Error("fatal", "err", err)
	os.Exit(1)
}
