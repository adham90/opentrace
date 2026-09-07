package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/adham90/opentrace/internal/mcp/tools"
	"github.com/adham90/opentrace/pkg/server"
	"github.com/adham90/opentrace/pkg/store"
)

const (
	// briefConnectTimeout bounds reconnecting database connectors: the brief is
	// worth printing without the lock section, not worth hanging for.
	briefConnectTimeout = 10 * time.Second
	// briefEnvScanLimit is how many recent error groups are scanned to find
	// which environment a fingerprint lives in when --env is omitted.
	briefEnvScanLimit = 500
	// briefUnobservedLimit caps the "in code, never run" list in the brief.
	briefUnobservedLimit = 15
	// briefWindow is how far back the system-state section looks.
	briefWindow = 24 * time.Hour
	// briefRiskLimit caps the riskiest-files list.
	briefRiskLimit = 5
)

// runBrief implements `opentrace brief --incident <fingerprint>`: the incident
// brief as markdown on stdout, assembled from the same tools an agent calls
// (errors impact, overview investigate, database locks, code entities).
func runBrief() error {
	fingerprint := flagValue("--incident")
	if fingerprint == "" {
		return fmt.Errorf("usage: opentrace brief --incident <fingerprint> [--env <name>] [--since 24h]")
	}
	env := flagValue("--env")
	window := briefWindow
	if s := flagValue("--since"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid --since %q: %w", s, err)
		}
		window = d
	}

	ctx := context.Background()
	deps, logEngine, err := initApp(ctx)
	if err != nil {
		return err
	}
	defer teardownApp(deps, logEngine, false)

	group, err := findErrorGroup(ctx, deps.ErrorGroupStore, fingerprint, env)
	if err != nil {
		return err
	}

	// The lock section needs a live database connector; without one it is
	// simply omitted.
	connectCtx, cancel := context.WithTimeout(ctx, briefConnectTimeout)
	reconnectConnectors(connectCtx, deps.DSStore, deps.LogStore, deps.Registry, deps.Cfg, deps.SettingsStore)
	cancel()

	var b strings.Builder
	writeBriefHeader(&b, group)
	writeImpactSection(ctx, &b, deps, group)
	writeSystemSection(ctx, &b, deps, group, window)
	writeDatabaseSection(ctx, &b, deps)
	writeCodeSection(ctx, &b, deps, group)

	fmt.Fprint(os.Stdout, b.String())
	return nil
}

// findErrorGroup resolves an incident. With no --env it scans recent groups so
// the caller can paste a fingerprint and nothing else.
func findErrorGroup(ctx context.Context, s store.ErrorGroupStore, fingerprint, env string) (*store.ErrorGroup, error) {
	if env != "" {
		g, err := s.Get(ctx, fingerprint, env)
		if err != nil {
			return nil, fmt.Errorf("incident %s in %s: %w", fingerprint, env, err)
		}
		return g, nil
	}

	groups, err := s.List(ctx, store.ListErrorGroupParams{Limit: briefEnvScanLimit, SortBy: "last_seen_at"})
	if err != nil {
		return nil, fmt.Errorf("listing error groups: %w", err)
	}

	// The same fingerprint can exist in several environments. Brief on the one
	// that hurt most, and say where else it fired rather than silently picking.
	var best *store.ErrorGroup
	var others []string
	for i := range groups {
		if groups[i].Fingerprint != fingerprint {
			continue
		}
		if best == nil || groups[i].OccurrenceCount > best.OccurrenceCount {
			if best != nil {
				others = append(others, envLabel(best.Environment))
			}
			best = &groups[i]
			continue
		}
		others = append(others, envLabel(groups[i].Environment))
	}
	if best == nil {
		return nil, fmt.Errorf("no incident %s in the %d most recent error groups (try --env <name>)",
			fingerprint, briefEnvScanLimit)
	}
	if len(others) > 0 {
		fmt.Fprintf(os.Stderr, "note: %s also fired in %s; briefing on %s (highest occurrence count)\n",
			fingerprint, strings.Join(others, ", "), envLabel(best.Environment))
	}
	return best, nil
}

func writeBriefHeader(b *strings.Builder, g *store.ErrorGroup) {
	fmt.Fprintf(b, "# Incident brief: %s\n\n", g.ExceptionClass)
	fmt.Fprintf(b, "%s\n\n", g.Message)
	fmt.Fprintf(b, "| | |\n|---|---|\n")
	fmt.Fprintf(b, "| Fingerprint | `%s` |\n", g.Fingerprint)
	fmt.Fprintf(b, "| Service | %s |\n", orNone(g.Service))
	fmt.Fprintf(b, "| Environment | %s |\n", orNone(g.Environment))
	fmt.Fprintf(b, "| Status | %s |\n", g.Status)
	fmt.Fprintf(b, "| First seen | %s |\n", g.FirstSeenAt.Format(time.RFC3339))
	fmt.Fprintf(b, "| Last seen | %s |\n", g.LastSeenAt.Format(time.RFC3339))
	fmt.Fprintf(b, "| Occurrences | %d |\n", g.OccurrenceCount)
	if g.SourceFile != "" {
		fmt.Fprintf(b, "| Origin | `%s:%d` |\n", g.SourceFile, g.SourceLine)
	}
	if g.IssueURL != "" {
		fmt.Fprintf(b, "| Issue | %s |\n", g.IssueURL)
	}
	b.WriteString("\n")
}

func writeImpactSection(ctx context.Context, b *strings.Builder, deps *server.Deps, g *store.ErrorGroup) {
	b.WriteString("## Blast radius\n\n")

	res, err := tools.ErrorsImpact(ctx, tools.ErrorsDeps{
		ErrorGroupStore:  deps.ErrorGroupStore,
		LogStore:         deps.LogStore,
		ErrorImpactStore: deps.ErrorImpactStore,
		CriticalPaths:    criticalPathsFor(deps.Cfg),
	}, map[string]any{"fingerprint": g.Fingerprint, "environment": g.Environment})

	data, ok := toolJSON(res, err)
	if !ok {
		fmt.Fprintf(b, "_No impact data recorded for this fingerprint._\n\n")
		return
	}

	fmt.Fprintf(b, "- Users affected: **%s**\n", numText(data, "unique_users"))
	fmt.Fprintf(b, "- Occurrences: %s\n", numText(data, "total_occurrences"))
	if score := numText(data, "impact_score"); score != "0" {
		fmt.Fprintf(b, "- Impact score: %s\n", score)
	}
	if users, ok := data["affected_users"].([]any); ok && len(users) > 0 {
		b.WriteString("- Most affected:\n")
		for i, u := range users {
			if i == 5 {
				break
			}
			m, _ := u.(map[string]any)
			fmt.Fprintf(b, "  - `%s` — %s\n", strText(m, "user_id"), plural(numText(m, "occurrence_count"), "occurrence"))
		}
	}
	if traits, ok := data["common_traits"].(map[string]any); ok && len(traits) > 0 {
		fmt.Fprintf(b, "- Shared by every affected user: %s\n", kvList(traits))
	}
	if note := strText(data, "scope_note"); note != "" {
		fmt.Fprintf(b, "- _%s_\n", note)
	}
	b.WriteString("\n")
}

func writeSystemSection(ctx context.Context, b *strings.Builder, deps *server.Deps, g *store.ErrorGroup, window time.Duration) {
	fmt.Fprintf(b, "## System state (last %s)\n\n", durationLabel(window))

	if g.Service == "" {
		b.WriteString("_This error group carries no service, so there is nothing to correlate against._\n\n")
		return
	}

	res, err := tools.HandleOverviewInvestigate(ctx, tools.OverviewDeps{
		LogStore:         deps.LogStore,
		DSStore:          deps.DSStore,
		ServerStore:      deps.ServerStore,
		ErrorGroupStore:  deps.ErrorGroupStore,
		WatchStore:       deps.WatchStore,
		HealthCheckStore: deps.HealthCheckStore,
		SettingsStore:    deps.SettingsStore,
		AgentNoteStore:   deps.AgentNoteStore,
		DeployStore:      deps.DeployStore,
		UserStore:        deps.UserStore,
		CriticalPaths:    criticalPathsFor(deps.Cfg),
	}, map[string]any{
		"service":     g.Service,
		"environment": g.Environment,
		"since":       fmt.Sprintf("%dh", int(window.Hours())),
	})

	data, ok := toolJSON(res, err)
	if !ok {
		b.WriteString("_Investigation returned nothing._\n\n")
		return
	}

	if summary := strText(data, "summary"); summary != "" {
		fmt.Fprintf(b, "%s\n\n", summary)
	}

	errs, _ := data["errors"].(map[string]any)
	writeList(b, errs, "top_errors", "Top errors in this service", func(m map[string]any) string {
		return fmt.Sprintf("`%s` — %s (%s occurrences, last seen %s)",
			strText(m, "exception_class"), strText(m, "message"),
			numText(m, "occurrence_count"), strText(m, "last_seen_at"))
	})
	writeList(b, data, "recent_logs", "Recent error logs", func(m map[string]any) string {
		return fmt.Sprintf("`%s` %s", strText(m, "timestamp"), strText(m, "message"))
	})
	writeList(b, data, "alerts", "Alerts firing", func(m map[string]any) string {
		return fmt.Sprintf("[%s] %s (%s %v vs threshold %v)",
			strText(m, "urgency"), strText(m, "summary"),
			strText(m, "trigger_metric"), m["trigger_value"], m["threshold_value"])
	})

	if vol, ok := data["log_volume"].(map[string]any); ok {
		fmt.Fprintf(b, "**Log volume**: %s total", numText(vol, "total"))
		if byLevel, ok := vol["by_level"].(map[string]any); ok && len(byLevel) > 0 {
			fmt.Fprintf(b, " (%s)", kvList(byLevel))
		}
		b.WriteString("\n\n")
	}
}

func writeDatabaseSection(ctx context.Context, b *strings.Builder, deps *server.Deps) {
	res, err := tools.HandleLocks(ctx, tools.DatabaseDeps{
		Registry: deps.Registry,
		LogStore: deps.LogStore,
	}, map[string]any{"blocking_only": true})

	data, ok := toolJSON(res, err)
	if !ok {
		return // no connector, or nothing to report — say nothing rather than pad
	}

	b.WriteString("## Database contention\n\n")
	chains, _ := data["blocking_chains"].([]any)
	if len(chains) == 0 {
		b.WriteString("No blocking locks at the time this brief was generated.\n\n")
		return
	}
	for i, c := range chains {
		if i == 5 {
			break
		}
		m, _ := c.(map[string]any)
		fmt.Fprintf(b, "- pid %s blocks pid %s on %s for %ss\n  - blocking: `%s`\n  - blocked: `%s`\n",
			numText(m, "blocking_pid"), numText(m, "blocked_pid"),
			strText(m, "relation"), numText(m, "blocking_duration_seconds"),
			tools.Truncate(strText(m, "blocking_query"), 160),
			tools.Truncate(strText(m, "blocked_query"), 160))
	}
	b.WriteString("\n")
}

// writeCodeSection is the part no incumbent has: what the incident touched,
// and what is in the code but has never run.
func writeCodeSection(ctx context.Context, b *strings.Builder, deps *server.Deps, g *store.ErrorGroup) {
	b.WriteString("## Code\n\n")

	// Risk scores are refreshed by a background job on the server; a brief run
	// from the CLI would otherwise report 0.00 for a file that just crashed.
	if err := deps.CodeEntityStore.BatchRecomputeRisk(ctx); err != nil {
		slog.Debug("brief: risk recompute failed", "error", err)
	}

	if g.SourceFile != "" {
		entities, err := deps.CodeEntityStore.BatchGetRisk(ctx, store.CodeEntityFile, []string{g.SourceFile}, g.Service)
		if err == nil && len(entities) > 0 {
			e := entities[0]
			fmt.Fprintf(b, "`%s` — risk %.2f, %d errors, %d investigations\n\n",
				e.EntityName, e.RiskScore, e.ErrorCount, e.InvestigationCount)
		}
	}

	// TopByRisk also returns walked-but-untouched files, which all score 0.
	// A "riskiest files" list of zeros is worse than no list.
	risky, err := deps.CodeEntityStore.TopByRisk(ctx, g.Service, briefRiskLimit)
	if err == nil {
		printed := false
		for _, e := range risky {
			if e.RiskScore <= 0 && e.ErrorCount == 0 {
				continue
			}
			if !printed {
				fmt.Fprintf(b, "**Riskiest files in `%s`**\n\n", orNone(g.Service))
				printed = true
			}
			fmt.Fprintf(b, "- `%s` — risk %.2f (%d errors, %d investigations)\n",
				e.EntityName, e.RiskScore, e.ErrorCount, e.InvestigationCount)
		}
		if printed {
			b.WriteString("\n")
		}
	}

	cov, err := deps.CodeEntityStore.Coverage(ctx, g.Service)
	if err != nil || cov.Total == 0 {
		b.WriteString("_No repo walk recorded yet — run `opentrace walk --repo <path>` to get the in-code/never-run diff._\n\n")
		return
	}

	fmt.Fprintf(b, "**Coverage**: %d entities known, %d observed running, %d never run.\n\n",
		cov.Total, cov.Observed, cov.Unobserved)

	unobserved, err := deps.CodeEntityStore.ListUnobserved(ctx, g.Service, briefUnobservedLimit)
	if err != nil || len(unobserved) == 0 {
		return
	}
	b.WriteString("**In code, never run** (no trace or error has touched these):\n\n")
	for _, e := range unobserved {
		fmt.Fprintf(b, "- `%s`\n", e.EntityName)
	}
	if cov.Unobserved > len(unobserved) {
		fmt.Fprintf(b, "- …and %d more\n", cov.Unobserved-len(unobserved))
	}
	b.WriteString("\n")
}

// --- small rendering helpers -----------------------------------------------

// toolJSON pulls the JSON body out of an MCP tool result. An error result, a
// transport error or a non-JSON body all mean "this section has no data".
func toolJSON(res *tools.CallToolResult, err error) (map[string]any, bool) {
	if err != nil || res == nil || res.IsError || len(res.Content) == 0 {
		return nil, false
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return nil, false
	}
	var data map[string]any
	if json.Unmarshal([]byte(text.Text), &data) != nil {
		return nil, false
	}
	return data, true
}

func writeList(b *strings.Builder, data map[string]any, key, title string, line func(map[string]any) string) {
	if data == nil {
		return
	}
	items, _ := data[key].([]any)
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "**%s**\n\n", title)
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		fmt.Fprintf(b, "- %s\n", line(m))
	}
	b.WriteString("\n")
}

func strText(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// numText renders a JSON number without a trailing ".0" for whole values.
func numText(m map[string]any, key string) string {
	if m == nil {
		return "0"
	}
	f, ok := m[key].(float64)
	if !ok {
		return "0"
	}
	if f == float64(int64(f)) {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprintf("%.2f", f)
}

func kvList(m map[string]any) string {
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, ", ")
}

// durationLabel renders 24h0m0s as 24h.
func durationLabel(d time.Duration) string {
	s := d.String()
	s = strings.TrimSuffix(s, "0s")
	s = strings.TrimSuffix(s, "0m")
	if s == "" {
		return d.String()
	}
	return s
}

// envLabel names an empty environment rather than printing nothing.
func envLabel(env string) string {
	if env == "" {
		return "(no environment)"
	}
	return env
}

// plural renders "1 occurrence" / "2 occurrences" from a rendered count.
func plural(count, noun string) string {
	if count == "1" {
		return count + " " + noun
	}
	return count + " " + noun + "s"
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
