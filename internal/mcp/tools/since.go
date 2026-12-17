package tools

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ParseSince parses a human-friendly relative time string like "1h", "24h", "7d"
// and returns the absolute time (now - duration). Returns zero time if parsing fails.
//
// Supported formats:
//
//	"15m"  → 15 minutes ago
//	"1h"   → 1 hour ago
//	"6h"   → 6 hours ago
//	"24h"  → 24 hours ago
//	"7d"   → 7 days ago
//	"30d"  → 30 days ago
//
// Also accepts ISO 8601 timestamps as passthrough.
func ParseSince(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("empty since value")
	}

	s = strings.TrimSpace(s)

	// Try ISO 8601 passthrough first.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	// Parse relative duration: number + unit suffix.
	if len(s) < 2 {
		return time.Time{}, fmt.Errorf("invalid since format: %q", s)
	}

	unit := s[len(s)-1]
	numStr := s[:len(s)-1]
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid since format: %q", s)
	}

	now := time.Now().UTC()
	switch unit {
	case 'm':
		return now.Add(-time.Duration(num) * time.Minute), nil
	case 'h':
		return now.Add(-time.Duration(num) * time.Hour), nil
	case 'd':
		return now.Add(-time.Duration(num) * 24 * time.Hour), nil
	default:
		return time.Time{}, fmt.Errorf("unknown unit %q in since %q (use m/h/d)", string(unit), s)
	}
}

// ParseSinceOr parses a since string, returning the fallback duration if parsing fails.
func ParseSinceOr(s string, fallback time.Duration) time.Time {
	if s == "" {
		return time.Now().UTC().Add(-fallback)
	}
	t, err := ParseSince(s)
	if err != nil {
		return time.Now().UTC().Add(-fallback)
	}
	return t
}

// sinceArg is the one argument name that carries a tool's time window.
const sinceArg = "since"

// GetSinceParam extracts and parses the "since" parameter from MCP tool args,
// returning the computed absolute time or falling back to now - defaultDuration.
//
// Tools read the window through this helper (or its siblings below) rather
// than reading the argument directly.
func GetSinceParam(args map[string]any, defaultDuration time.Duration) time.Time {
	if t, ok := OptionalSinceParam(args); ok {
		return t
	}
	return time.Now().UTC().Add(-defaultDuration)
}

// OptionalSinceParam reports whether the caller supplied a time window at all,
// alongside the parsed value. Tools that are unbounded by default — listings
// that should return everything unless asked otherwise — need to tell "no
// window given" apart from "a window that happens to equal the default", which
// GetSinceParam cannot express.
//
// An unparseable value counts as absent.
func OptionalSinceParam(args map[string]any) (time.Time, bool) {
	v, ok := args[sinceArg].(string)
	if !ok || v == "" {
		return time.Time{}, false
	}
	t, err := ParseSince(v)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// invalidSinceError reports a "since" value that is present but unparseable,
// or nil when it is absent or valid.
func invalidSinceError(args map[string]any) error {
	v, ok := args[sinceArg].(string)
	if !ok || v == "" {
		return nil
	}
	if _, err := ParseSince(v); err == nil {
		return nil
	}
	return fmt.Errorf(
		"invalid since %q: use formats like 15m, 6h, 24h, 7d, or an RFC3339 timestamp", v)
}

// OptionalSinceParamStrict is OptionalSinceParam for tools whose default window
// is narrower than "everything": it reports a malformed value as an error
// instead of treating it as absent.
//
// Silently falling back on a typo is how a caller ends up reading an unrelated
// window's numbers as the answer — since="1w" quietly became "the last hour",
// and the only hint was an echoed timestamp the caller had no reason to
// re-read. ResolveWindow has always rejected these; the listing/search paths
// that cannot use ResolveWindow (they must distinguish "no window given") use
// this instead.
func OptionalSinceParamStrict(args map[string]any) (time.Time, bool, error) {
	if t, ok := OptionalSinceParam(args); ok {
		return t, true, nil
	}
	return time.Time{}, false, invalidSinceError(args)
}

// ResolveWindow returns the start of the window a tool should query, plus a
// label describing it for the response.
//
// Every tool reads its window from "since" through this helper, so a caller
// never gets a substituted default window for a question about another one.
func ResolveWindow(args map[string]any, defaultWindow string) (since time.Time, label string, err error) {
	now := time.Now().UTC()

	if t, ok := OptionalSinceParam(args); ok {
		if !t.Before(now) {
			return time.Time{}, "", fmt.Errorf("time window must start in the past")
		}
		return t, now.Sub(t).Round(time.Second).String(), nil
	}

	// Nothing usable passed. Distinguish "absent" from "present but malformed":
	// silently falling back on a typo is how a caller ends up reading an
	// unrelated window's numbers as the answer.
	if err := invalidSinceError(args); err != nil {
		return time.Time{}, "", err
	}

	d, err := ParseTimeRange(defaultWindow)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid default window %q: %w", defaultWindow, err)
	}
	return now.Add(-d), defaultWindow, nil
}

// SinceLabel renders a window's start for a response body, or "all time" when
// no window was applied.
func SinceLabel(t time.Time, ok bool) string {
	if !ok {
		return "all time"
	}
	return t.Format(time.RFC3339)
}

// ParseTimeRange converts strings like "1h", "30m", "24h", "7d" to a duration.
// An empty string means one hour. It lived in the analytics tool until that
// tool was removed; logs, errors and ParseSince all depend on it.
func ParseTimeRange(s string) (time.Duration, error) {
	if s == "" {
		return time.Hour, nil
	}

	// Try standard Go duration first.
	d, err := time.ParseDuration(s)
	if err == nil {
		return d, nil
	}

	// Handle "d" suffix, which Go's parser does not accept.
	if strings.HasSuffix(s, "d") {
		var days int
		if _, err := fmt.Sscanf(strings.TrimSuffix(s, "d"), "%d", &days); err == nil {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}

	return 0, fmt.Errorf("invalid duration: %s", s)
}
