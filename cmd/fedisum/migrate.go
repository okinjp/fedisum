package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// runMigrate implements `fedisum migrate [-dry-run]`: bring the SQLite
// database at dbPath to the schema version of this build (the same
// Migrate serve / work run at every start) and print what was done. With
// dryRun it prints the current and target versions and what would run,
// and writes nothing (a missing file is not created). Exit code 1 on
// error, including a database upgraded by a newer fedisum.
func runMigrate(ctx context.Context, dbPath string, excerptChars int, dryRun bool, out io.Writer) int {
	fmt.Fprintf(out, "database: %s (sqlite)\n", dbPath)
	if dryRun {
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(out, "no database yet: migrate would create it at schema version %d\n", store.SchemaVersion())
			fmt.Fprintln(out, "dry run: nothing written")
			return 0
		}
	}
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(out, "error: %v\n", err)
		return 1
	}
	defer st.DB.Close()
	plan, err := st.PlanMigration(ctx)
	if err != nil {
		fmt.Fprintf(out, "error: %v\n", err)
		return 1
	}
	printPlan(out, plan)
	if dryRun {
		fmt.Fprintln(out, "dry run: nothing written")
		return 0
	}
	if err := st.Migrate(ctx); err != nil {
		fmt.Fprintf(out, "error: %v\n", err)
		return 1
	}
	// results saved before 2026-11-28 kept note texts (what every start does)
	ms, err := pipeline.MigrateResults(ctx, st, excerptChars)
	if err != nil {
		fmt.Fprintf(out, "error: %v\n", err)
		return 1
	}
	if ms.Converted+ms.Deleted > 0 {
		fmt.Fprintf(out, "results rewritten as URL + excerpt: %d, deleted (unreadable): %d\n", ms.Converted, ms.Deleted)
	}
	v, err := st.DatabaseVersion(ctx)
	if err != nil {
		fmt.Fprintf(out, "error: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "migrate: ok, schema version %d\n", v)
	return 0
}

func printPlan(out io.Writer, p store.MigrationPlan) {
	cur := fmt.Sprint(p.Current)
	if p.Current == 0 {
		cur = "none recorded (empty, or from before schema versions)"
	}
	fmt.Fprintf(out, "schema version: %s\ntarget version: %d\n", cur, p.Target)
	if p.Baseline {
		fmt.Fprintf(out, "baseline: yes (create or upgrade the schema to version %d)\n", store.BaselineVersion)
	} else {
		fmt.Fprintln(out, "baseline: no (already done)")
	}
	if len(p.Steps) == 0 {
		fmt.Fprintln(out, "steps: none")
		return
	}
	names := make([]string, len(p.Steps))
	for i, s := range p.Steps {
		names[i] = fmt.Sprintf("%d %s", s.Version, s.Name)
	}
	fmt.Fprintf(out, "steps: %s\n", strings.Join(names, ", "))
}
