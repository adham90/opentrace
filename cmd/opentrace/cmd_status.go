package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/adham90/opentrace/internal/apiclient"
	"github.com/adham90/opentrace/internal/cliconfig"
)

// runStatus implements `opentrace status` — a one-shot health check that prints
// server status and exits. Exit code 0 = healthy, 1 = unhealthy/unreachable.
func runStatus() error {
	return statusCmd(os.Args[2:], os.Stdout, os.Stderr)
}

// statusCmd is runStatus with its arguments and output streams injected.
func statusCmd(args []string, stdout, stderr io.Writer) error {
	cfg, err := cliconfig.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Apply flag overrides
	applyFlagOverrides(cfg, args)

	jsonOutput := hasFlag(args, "--json")

	client := apiclient.New(cfg.Endpoint, cfg.APIKey)
	status, err := client.Status()
	if err != nil {
		if jsonOutput {
			out, _ := json.Marshal(map[string]string{"error": err.Error()})
			fmt.Fprintln(stderr, string(out))
		} else {
			fmt.Fprintf(stderr, "error: cannot connect to %s: %v\n", cfg.Endpoint, err)
		}
		return errReported
	}

	if jsonOutput {
		if err := writeJSON(stdout, status); err != nil {
			return fmt.Errorf("encoding status: %w", err)
		}
	} else {
		printStatusText(stdout, cfg.Endpoint, status)
	}

	// The documented contract is "exit 0 = healthy, 1 = unhealthy/unreachable",
	// and monitoring scripts rely on it. The server answers HTTP 200 with
	// Database.Healthy=false when its DB ping fails, so an unhealthy server used
	// to exit 0 and never fire the alert.
	if !statusHealthy(status) {
		return errUnhealthy
	}
	return nil
}

// errReported is returned by a CLI command that already wrote its own error
// message (e.g. as JSON for --json); main exits non-zero without repeating it.
var errReported = errors.New("error already reported")

// writeJSON writes v as indented JSON, the shape every --json command emits
// for a single document.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// errUnhealthy is returned by `opentrace status` when the server responded but
// reported itself unhealthy. The message is already on stdout, so it stays terse.
var errUnhealthy = errors.New("server reported unhealthy state")

// statusHealthy reports whether the server's self-reported state is healthy.
func statusHealthy(s *apiclient.StatusResponse) bool {
	if s == nil {
		return false
	}
	if s.Database != nil && !s.Database.Healthy {
		return false
	}
	return true
}

func printStatusText(w io.Writer, endpoint string, s *apiclient.StatusResponse) {
	fmt.Fprintf(w, "\nOpenTrace Status (%s)\n", endpoint)
	fmt.Fprintf(w, "  Version:     %s\n", s.Version)
	fmt.Fprintf(w, "  Uptime:      %s\n", formatUptime(s.UptimeSeconds))

	if s.Database != nil {
		health := "healthy"
		if !s.Database.Healthy {
			health = "unhealthy"
		}
		fmt.Fprintf(w, "  Database:    %s (%s)\n", health, formatBytes(s.Database.SizeBytes))
	}

	fmt.Fprintln(w)

	if s.Logs != nil {
		fmt.Fprintf(w, "  Ingestion:   %s logs (last 1h)\n", formatNumber(s.Logs.LastHour))
		fmt.Fprintf(w, "  Errors:      %d (last 1h)", s.Logs.ErrorsLastHour)
		if s.ErrorGroups != nil && s.ErrorGroups.Unresolved > 0 {
			fmt.Fprintf(w, ", %d unresolved groups", s.ErrorGroups.Unresolved)
		}
		fmt.Fprintln(w)
	}

	if s.Servers != nil && s.Servers.Total > 0 {
		fmt.Fprintf(w, "  Servers:     %d online, %d offline\n", s.Servers.Online, s.Servers.Offline)
	}

	if len(s.Services) > 0 {
		names := make([]string, 0, len(s.Services))
		for _, svc := range s.Services {
			names = append(names, svc.Name)
		}
		fmt.Fprintf(w, "  Services:    %d (%s)\n", len(s.Services), strings.Join(names, ", "))
	}

	fmt.Fprintln(w)

	if s.Watches != nil {
		parts := []string{fmt.Sprintf("%d active", s.Watches.Active)}
		if s.Watches.Triggered > 0 {
			parts = append(parts, fmt.Sprintf("%d triggered", s.Watches.Triggered))
		}
		fmt.Fprintf(w, "  Watches:     %s\n", strings.Join(parts, ", "))
	}

	if s.WatchAlerts != nil && s.WatchAlerts.Pending > 0 {
		fmt.Fprintf(w, "  Alerts:      %d pending\n", s.WatchAlerts.Pending)
	}

	if s.Connectors != nil && s.Connectors.Total > 0 {
		fmt.Fprintf(w, "  Connectors:  %d connected, %d errored\n", s.Connectors.Connected, s.Connectors.Error)
	}

	if s.HealthChecks != nil && s.HealthChecks.Total > 0 {
		if s.HealthChecks.Down == 0 && s.HealthChecks.Degraded == 0 {
			fmt.Fprintf(w, "  Health:      %d checks, all up\n", s.HealthChecks.Total)
		} else {
			fmt.Fprintf(w, "  Health:      %d checks, %d down, %d degraded\n",
				s.HealthChecks.Total, s.HealthChecks.Down, s.HealthChecks.Degraded)
		}
	}

	fmt.Fprintln(w)
}

func formatUptime(seconds int64) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	minutes := (seconds % 3600) / 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

func formatBytes(b int64) string {
	const (
		kb = 1024
		mb = kb * 1024
		gb = mb * 1024
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.1fGB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.0fMB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.0fKB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func formatNumber(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%s,%03d", formatNumber(n/1000), n%1000)
	}
	return fmt.Sprintf("%s,%03d,%03d", formatNumber(n/1_000_000), (n/1000)%1000, n%1000)
}

// applyFlagOverrides applies --endpoint and --api-key flags to the config.
func applyFlagOverrides(cfg *cliconfig.ProjectConfig, args []string) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--endpoint":
			if i+1 < len(args) {
				cfg.Endpoint = args[i+1]
				i++
			}
		case "--api-key":
			if i+1 < len(args) {
				cfg.APIKey = args[i+1]
				i++
			}
		}
	}
}

// hasFlag checks if a flag is present in args.
func hasFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}

// flagValue returns the value of a flag in args, or empty string if not present.
func flagValue(args []string, flag string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
