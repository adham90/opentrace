package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/adham90/opentrace/internal/apiclient"
	"github.com/adham90/opentrace/internal/cliconfig"
)

const (
	// defaultErrorsSince is the window `opentrace errors` ranks over.
	defaultErrorsSince = "24h"
	// defaultErrorsLimit and maxErrorsLimit mirror the server's bounds.
	defaultErrorsLimit = 10
	maxErrorsLimit     = 100
	// maxErrorMessageChars truncates a message in the human table only.
	maxErrorMessageChars = 80
)

// errorsOptions are the parsed flags of `opentrace errors`.
type errorsOptions struct {
	since   string
	service string
	env     string
	limit   int
	json    bool
}

// parseErrorsFlags validates the flags of `opentrace errors`, rejecting bad
// values up front rather than letting the server answer 400.
func parseErrorsFlags(args []string) (errorsOptions, error) {
	opts := errorsOptions{
		since:   defaultErrorsSince,
		service: flagValue(args, "--service"),
		env:     flagValue(args, "--env"),
		limit:   defaultErrorsLimit,
		json:    hasFlag(args, "--json"),
	}
	if v := flagValue(args, "--since"); v != "" {
		if !validSince(v) {
			return opts, fmt.Errorf("invalid --since value %q (use 15m, 6h, 7d or an RFC3339 timestamp)", v)
		}
		opts.since = v
	}
	if v := flagValue(args, "--limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxErrorsLimit {
			return opts, fmt.Errorf("invalid --limit value %q (use 1-%d)", v, maxErrorsLimit)
		}
		opts.limit = n
	}
	return opts, nil
}

// runErrors implements `opentrace errors` — the top unresolved error groups.
func runErrors() error {
	return errorsCmd(os.Args[2:], os.Stdout)
}

// errorsCmd is runErrors with its arguments and output stream injected.
func errorsCmd(args []string, stdout io.Writer) error {
	opts, err := parseErrorsFlags(args)
	if err != nil {
		return err
	}
	cfg, err := cliconfig.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	applyFlagOverrides(cfg, args)

	client := apiclient.New(cfg.Endpoint, cfg.APIKey)
	resp, err := client.ErrorsTop(opts.limit, opts.since, opts.service, opts.env)
	if err != nil {
		return fmt.Errorf("fetching errors from %s: %w", cfg.Endpoint, err)
	}
	if resp.ErrorGroups == nil {
		resp.ErrorGroups = []apiclient.ErrorGroupEntry{}
	}
	if opts.json {
		return writeJSON(stdout, resp)
	}
	printErrorsText(stdout, opts, resp, time.Now())
	return nil
}

// printErrorsText renders the error groups as a table, most frequent first.
func printErrorsText(w io.Writer, opts errorsOptions, resp *apiclient.ErrorGroupsResponse, now time.Time) {
	scope := "last " + opts.since
	if opts.service != "" {
		scope += ", service " + opts.service
	}
	if opts.env != "" {
		scope += ", env " + opts.env
	}
	fmt.Fprintf(w, "\nTop errors (%s)\n\n", scope)
	if len(resp.ErrorGroups) == 0 {
		fmt.Fprintln(w, "  No unresolved errors.")
		fmt.Fprintln(w)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  COUNT\tUSERS\tSERVICE\tLAST SEEN\tERROR")
	for _, g := range resp.ErrorGroups {
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%s\n",
			formatNumber(g.OccurrenceCount), g.UniqueUsers, g.Service,
			formatAgo(now.Sub(g.LastSeenAt)), errorTitle(g))
	}
	tw.Flush()
	fmt.Fprintln(w)
}

// errorTitle is "Class: message", truncated for the table.
func errorTitle(g apiclient.ErrorGroupEntry) string {
	title := g.Message
	if g.ExceptionClass != "" {
		title = g.ExceptionClass + ": " + g.Message
	}
	title = strings.Join(strings.Fields(title), " ")
	if r := []rune(title); len(r) > maxErrorMessageChars {
		title = string(r[:maxErrorMessageChars-1]) + "…"
	}
	return title
}

// formatAgo renders an elapsed duration as a short "5m ago" string.
func formatAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	}
}
