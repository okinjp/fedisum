package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/admin"
	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The administrator's status commands (spec §25). They open the database
// read-only, never migrate it, and talk to no other host unless -online is
// given (doctor, bot). Exit codes: status 0 / 1 / 2 (ok / warn / crit,
// 2 also when it cannot read the database); the others 0, or 1 on error.
var adminCommands = map[string]bool{
	"status": true, "runs": true, "llm": true, "tokens": true, "bot": true,
	"accounts": true, "hosts": true, "gc": true, "doctor": true,
}

// adminFlags are the flags every admin command takes.
type adminFlags struct {
	fs      *flag.FlagSet
	cfgPath *string
	asJSON  *bool
	redact  *bool
}

func newAdminFlags(cmd string, errOut io.Writer) *adminFlags {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(errOut)
	return &adminFlags{
		fs:      fs,
		cfgPath: fs.String("config", "fedisum.json", "config file"),
		asJSON:  fs.Bool("json", false, "print JSON instead of a table"),
		redact:  fs.Bool("redact", false, "show accounts as an opaque hash instead of @user@host"),
	}
}

// parse parses flags and positional arguments in any order ("runs show ID
// -json" as well as "runs -json show ID").
func (a *adminFlags) parse(args []string) ([]string, error) {
	var pos []string
	for {
		if err := a.fs.Parse(args); err != nil {
			return nil, err
		}
		rest := a.fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// adminEnv loads the config without requiring the secrets (like check) and
// opens the database read-only.
func adminEnv(cfgPath string, redact bool) (*admin.Env, func(), error) {
	r := config.Check(cfgPath, os.Getenv)
	if r.Config == nil {
		return nil, nil, fmt.Errorf("config: %s", strings.Join(r.Errors, "; "))
	}
	cfg := r.Config
	st, err := store.OpenReadOnly(cfg.DB)
	if err != nil {
		return nil, nil, fmt.Errorf("database %s: %w", cfg.DB, err)
	}
	e := &admin.Env{Store: st, Cfg: cfg, Check: r, DBPath: cfg.DB, Version: version, Now: time.Now(), Loc: time.Local, Redact: redact}
	if redact {
		e.RedactKey = admin.NewRedactKey(cfg.MasterKey)
	}
	return e, func() { st.DB.Close() }, nil
}

// schemaGuard refuses a database this build does not know (newer) and
// warns about one not yet migrated: the reads may then miss a column.
func schemaGuard(ctx context.Context, e *admin.Env, errOut io.Writer) error {
	plan, err := e.Store.PlanMigration(ctx)
	if errors.Is(err, store.ErrSchemaTooNew) {
		return err
	}
	if err != nil {
		return err
	}
	if plan.Current == 0 {
		return errors.New("no schema version recorded: not a fedisum database, or never migrated")
	}
	if len(plan.Steps) > 0 {
		fmt.Fprintf(errOut, "warning: database schema %d, this fedisum expects %d (run fedisum migrate); some columns may be missing\n", plan.Current, plan.Target)
	}
	return nil
}

// adminBuild builds a command's report; code is the exit code on success.
type adminBuild func(ctx context.Context, e *admin.Env, pos []string) (r admin.Report, code int, err error)

// runAdmin runs one admin command and returns the exit code.
func runAdmin(ctx context.Context, cmd string, args []string, out, errOut io.Writer) int {
	fail := 1
	if cmd == "status" {
		fail = 2
	}
	a := newAdminFlags(cmd, errOut)
	build := registerAdmin(cmd, a.fs)
	if build == nil {
		fmt.Fprintf(errOut, "unknown command %q\n", cmd)
		return fail
	}
	pos, err := a.parse(args)
	if err != nil {
		return fail
	}
	e, closeDB, err := adminEnv(*a.cfgPath, *a.redact)
	if err != nil {
		fmt.Fprintf(errOut, "%s: %v\n", cmd, err)
		if cmd == "status" && *a.asJSON {
			_ = admin.Write(out, &admin.Status{Level: admin.Crit, ExitCode: 2, Checks: []admin.Check{{Name: "database", Level: admin.Crit, Detail: err.Error()}}}, true)
		}
		return fail
	}
	defer closeDB()
	if cmd != "status" {
		if err := schemaGuard(ctx, e, errOut); err != nil {
			fmt.Fprintf(errOut, "%s: %v\n", cmd, err)
			return fail
		}
	}
	r, code, err := build(ctx, e, pos)
	if err != nil {
		fmt.Fprintf(errOut, "%s: %v\n", cmd, err)
		return fail
	}
	if err := admin.Write(out, r, *a.asJSON); err != nil {
		fmt.Fprintf(errOut, "%s: %v\n", cmd, err)
		return fail
	}
	return code
}

// registerAdmin adds the command's own flags to fs and returns its
// builder (nil for an unknown command).
func registerAdmin(cmd string, fs *flag.FlagSet) adminBuild {
	switch cmd {
	case "status":
		so := admin.DefaultStatusOptions()
		fs.DurationVar(&so.Since, "since", so.Since, "window of the run counts")
		fs.DurationVar(&so.WorkWarn, "work-warn", so.WorkWarn, "warn when the work loop's heartbeat is older (0: off)")
		fs.DurationVar(&so.WorkCrit, "work-crit", so.WorkCrit, "crit when the work loop's heartbeat is older (0: off)")
		fs.DurationVar(&so.BotWarn, "bot-warn", so.BotWarn, "warn when the last bot poll is older (0: off)")
		fs.DurationVar(&so.BotCrit, "bot-crit", so.BotCrit, "crit when the last bot poll is older (0: off)")
		fs.IntVar(&so.FailedWarn, "failed-warn", so.FailedWarn, "warn at this many failed runs in the window (0: off)")
		fs.IntVar(&so.FailedCrit, "failed-crit", so.FailedCrit, "crit at this many failed runs in the window (0: off)")
		fs.DurationVar(&so.StuckWarn, "stuck-warn", so.StuckWarn, "warn when the oldest unfinished run is older (0: off)")
		fs.DurationVar(&so.StuckCrit, "stuck-crit", so.StuckCrit, "crit when the oldest unfinished run is older (0: off)")
		fs.IntVar(&so.QueueWarn, "queue-warn", so.QueueWarn, "warn at this many unfinished runs waiting (0: off)")
		fs.IntVar(&so.QueueCrit, "queue-crit", so.QueueCrit, "crit at this many unfinished runs waiting (0: off)")
		return func(ctx context.Context, e *admin.Env, _ []string) (admin.Report, int, error) {
			s, err := admin.BuildStatus(ctx, e, so)
			if err != nil {
				return nil, 0, err
			}
			return s, s.ExitCode, nil
		}
	case "runs":
		o := admin.RunsOptions{}
		fs.DurationVar(&o.Since, "since", 24*time.Hour, "list runs that ended this far back (unfinished runs are always listed)")
		fs.StringVar(&o.State, "state", "", "only runs in this state: unfinished, done, failed, or a step (mapping, ...)")
		fs.IntVar(&o.Limit, "limit", 50, "at most this many runs")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			switch {
			case len(pos) == 0:
				r, err := admin.BuildRuns(ctx, e, o)
				return r, 0, err
			case pos[0] == "show" && len(pos) == 2:
				r, err := admin.BuildRunDetail(ctx, e, pos[1])
				return r, 0, err
			}
			return nil, 0, errors.New("usage: fedisum runs [-since 24h] [-state S] [-limit N] | fedisum runs show RUN_ID")
		}
	case "llm":
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			r, err := admin.BuildLLM(ctx, e)
			return r, 0, err
		}
	case "tokens":
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			r, err := admin.BuildTokens(ctx, e)
			return r, 0, err
		}
	case "bot":
		since := fs.Duration("since", 24*time.Hour, "window of the delivery DM counts")
		online := fs.Bool("online", false, "also check the bot token on the bot's server (/api/i)")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			r, err := admin.BuildBot(ctx, e, *since, *online)
			if err != nil {
				return nil, 0, err
			}
			if r.Online != nil && !r.Online.OK {
				return r, 1, nil
			}
			return r, 0, nil
		}
	case "accounts":
		o := admin.AccountsOptions{}
		fs.StringVar(&o.Host, "host", "", "only requesters of this server")
		fs.IntVar(&o.Limit, "limit", 100, "at most this many requesters")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			switch {
			case len(pos) == 0:
				r, err := admin.BuildAccounts(ctx, e, o)
				return r, 0, err
			case pos[0] == "show" && len(pos) == 2:
				r, err := admin.BuildAccountDetail(ctx, e, pos[1])
				return r, 0, err
			}
			return nil, 0, errors.New("usage: fedisum accounts [-host H] [-limit N] | fedisum accounts show @user@host")
		}
	case "hosts":
		since := fs.Duration("since", 24*time.Hour, "window of the run outcomes")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			r, err := admin.BuildHosts(ctx, e, *since)
			return r, 0, err
		}
	case "gc":
		dry := fs.Bool("dry-run", false, "required: count what the next cleanup would remove (gc never removes anything itself)")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			if !*dry {
				return nil, 0, errors.New("only -dry-run is supported: the work loop of serve / work does the cleanup itself")
			}
			r, err := admin.BuildGC(ctx, e)
			return r, 0, err
		}
	case "doctor":
		online := fs.Bool("online", false, "also ask each provider for its model list and the bot's server for the bot token (network)")
		return func(ctx context.Context, e *admin.Env, pos []string) (admin.Report, int, error) {
			d := admin.BuildDoctor(ctx, e, *online)
			return d, d.ExitCode, nil
		}
	}
	return nil
}
