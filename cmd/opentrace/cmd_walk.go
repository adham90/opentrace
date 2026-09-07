package main

import (
	"context"
	"fmt"
	"os"

	"github.com/adham90/opentrace/internal/codewalk"
)

// runWalk implements `opentrace walk` — record every source file in a repo at a
// commit as a code entity. Entities land unobserved; traces and errors flip
// that flag as the code runs, so what stays unobserved is code that exists and
// has never executed.
func runWalk() error {
	ctx := context.Background()

	repo := flagValue("--repo")
	if repo == "" {
		repo = "."
	}
	rev := flagValue("--commit")
	service := flagValue("--service")

	res, err := codewalk.Walk(ctx, repo, rev, service)
	if err != nil {
		return err
	}
	if len(res.Entities) == 0 {
		return fmt.Errorf("no source files found in %s at %s", repo, res.Commit)
	}

	deps, logEngine, err := initApp(ctx)
	if err != nil {
		return err
	}
	defer teardownApp(deps, logEngine, false)

	n, err := deps.CodeEntityStore.UpsertMany(ctx, res.Entities)
	if err != nil {
		return fmt.Errorf("recording code entities: %w", err)
	}

	cov, err := deps.CodeEntityStore.Coverage(ctx, service)
	if err != nil {
		return fmt.Errorf("reading coverage: %w", err)
	}

	fmt.Fprintf(os.Stdout, "Walked %s at %s\n", res.Repo, short(res.Commit))
	fmt.Fprintf(os.Stdout, "  %d paths scanned, %d source files recorded (%d rows written)\n",
		res.Scanned, len(res.Entities), n)
	fmt.Fprintf(os.Stdout, "  services: %v\n", res.Services)
	fmt.Fprintf(os.Stdout, "  in code: %d   observed running: %d   never run: %d\n",
		cov.Total, cov.Observed, cov.Unobserved)
	if cov.Unobserved > 0 {
		fmt.Fprintf(os.Stdout, "\nSee the list with: opentrace brief --incident <fingerprint>\n")
	}
	return nil
}

// short renders a commit sha the way git log --oneline does.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
