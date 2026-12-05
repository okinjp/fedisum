package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// export writes the database to path ("-" = stdout), spec §22.1. A file is
// created 0600 and removed again if the export fails.
func export(ctx context.Context, st *store.Store, box *secret.Box, cfg *config.Config, path string, log *slog.Logger) (err error) {
	if path == "" {
		return errors.New("export: -o FILE or -o - is required")
	}
	var w io.Writer = os.Stdout
	if path != "-" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if err := f.Chmod(0o600); err != nil { // an existing file keeps its mode otherwise
			f.Close()
			return err
		}
		defer func() {
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(path)
			}
		}()
		w = f
	}
	es, err := st.Export(ctx, w, store.ExportOptions{
		AppVersion: version,
		BaseURL:    cfg.BaseURL,
		Retention:  Retention(cfg),
		KID:        func(_ store.SealedColumn, v string) string { return sealedKID(box, v) },
	})
	if err != nil {
		return err
	}
	if es.Unreadable > 0 {
		log.Warn("export: stored secrets that no configured key opens (exported as they are)", "values", es.Unreadable)
	}
	log.Info("exported", "rows", es.Rows)
	return nil
}

// sealedKID names the key that sealed v: its prefix, or for the legacy
// unprefixed form the key that opens it ("" if none does).
func sealedKID(box *secret.Box, v string) string {
	if k := secret.KIDOf(v); k != "" {
		return k
	}
	if _, k, err := box.OpenKID(v); err == nil {
		return k
	}
	return ""
}

// importDB loads an export from path ("-" = stdin), then applies retention
// once (results and records past their term on this server's settings).
func importDB(ctx context.Context, st *store.Store, box *secret.Box, cfg *config.Config, path string, opt store.ImportOptions, log *slog.Logger) error {
	if path == "" {
		return errors.New("import: -i FILE or -i - is required")
	}
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
	}
	opt.Check = func(h store.Header) error { return checkImportHeader(h, box, cfg.BaseURL, log) }
	is, err := st.Import(ctx, r, opt)
	if err != nil {
		return err
	}
	log.Info("imported", "rows", is.Rows, "from_version", is.Header.AppVersion, "dropped_runs", is.Dropped)
	cs, err := st.Cleanup(ctx, Retention(cfg))
	if err != nil {
		return fmt.Errorf("imported, but cleanup failed (it runs again on start): %w", err)
	}
	if cs != (store.CleanupStats{}) {
		log.Info("cleanup", "runs_cancelled", cs.RunsExpired, "results_expired", cs.ResultsExpired, "runs_deleted", cs.RunsDeleted, "passive_users", cs.PassiveUsers, "orphans", cs.Orphans)
	}
	return nil
}

// checkImportHeader refuses a file whose secrets this server cannot open
// (every key id must be FEDISUM_SECRET or in FEDISUM_SECRET_PREVIOUS) and
// warns when base_url differs (links in DMs already sent would break).
func checkImportHeader(h store.Header, box *secret.Box, baseURL string, log *slog.Logger) error {
	var missing []string
	for _, k := range h.KIDs {
		if !box.Has(k) {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("import: the file's secrets use key ids %s, which are neither FEDISUM_SECRET (%s) nor in FEDISUM_SECRET_PREVIOUS; put the old server's key in FEDISUM_SECRET_PREVIOUS and run fedisum rekey after the import",
			strings.Join(missing, ","), box.KID())
	}
	if h.BaseURL != "" && strings.TrimRight(h.BaseURL, "/") != strings.TrimRight(baseURL, "/") {
		log.Warn("import: base_url differs from the old server's; summary links in DMs already sent will not open here", "old", h.BaseURL, "new", baseURL)
	}
	return nil
}

// freeze sets (or clears) the maintenance flag, spec §22.2, and waits up to
// wait for the run steps and mentions in progress to end. message, when not
// nil (-message given), replaces the administrator's message shown on every
// page ("" deletes it); without it a message set earlier stays. unfreeze
// deletes the flag and the message.
func freeze(ctx context.Context, st *store.Store, on bool, wait time.Duration, message *string, log *slog.Logger) error {
	if on && message != nil {
		// checked before the flag is set, so a bad message changes nothing
		if err := store.CheckMaintenanceMessage(*message); err != nil {
			return err
		}
		if err := st.SetMaintenanceMessage(ctx, *message); err != nil {
			return err
		}
	}
	if err := st.SetMaintenance(ctx, on); err != nil {
		return err
	}
	if !on {
		log.Info("unfrozen: workers, bot and web changes resume")
		return nil
	}
	log.Info("frozen: no new steps, mentions or web changes; waiting for work in progress", "max", wait.String())
	runs, mentions, err := st.WaitIdle(ctx, wait, 2*time.Second)
	if err != nil {
		return err
	}
	if runs+mentions > 0 {
		return fmt.Errorf("still frozen, but %d run steps and %d mentions are in progress after %s (their leases end on their own; run freeze again to wait more)", runs, mentions, wait)
	}
	log.Info("frozen and idle: ready to export")
	return nil
}
