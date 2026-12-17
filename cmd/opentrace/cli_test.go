package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/apiclient"
)

const cliTestKey = "cli-test-key"

// fakeCLIServer answers the /api/cli routes the CLI commands call and records
// the query of each request.
type fakeCLIServer struct {
	*httptest.Server
	queries map[string]string
	healthy bool
}

func newFakeCLIServer(t *testing.T) *fakeCLIServer {
	t.Helper()
	t.Setenv("OPENTRACE_ENDPOINT", "")
	t.Setenv("OPENTRACE_API_KEY", "")
	f := &fakeCLIServer{queries: map[string]string{}, healthy: true}
	lastSeen := time.Now().Add(-5 * time.Minute).UTC()
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+cliTestKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		f.queries[r.URL.Path] = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/cli/status":
			json.NewEncoder(w).Encode(map[string]any{
				"version":        "1.2.3",
				"uptime_seconds": 3700,
				"database":       map[string]any{"healthy": f.healthy, "size_bytes": 2 << 20},
				"logs":           map[string]any{"last_hour": 1234, "errors_last_hour": 7},
			})
		case "/api/cli/errors/top":
			json.NewEncoder(w).Encode(map[string]any{"error_groups": []map[string]any{{
				"fingerprint": "fp1", "exception_class": "PG::ConnectionBad",
				"message": "could not connect", "service": "billing",
				"occurrence_count": 1204, "unique_users": 31,
				"first_seen_at": lastSeen.Add(-time.Hour), "last_seen_at": lastSeen,
				"impact_score": 9.5,
			}}})
		case "/api/cli/logs/tail":
			json.NewEncoder(w).Encode(map[string]any{
				"logs": []map[string]any{
					{"id": 1, "timestamp": lastSeen, "level": "error", "service": "billing", "message": "boom"},
					{"id": 2, "timestamp": lastSeen, "level": "info", "service": "web", "message": "ok"},
				},
				"cursor":   2,
				"has_more": false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCLIServer) args(extra ...string) []string {
	return append([]string{"--endpoint", f.URL, "--api-key", cliTestKey}, extra...)
}

func TestStatusJSONShape(t *testing.T) {
	srv := newFakeCLIServer(t)
	var out, errOut bytes.Buffer
	if err := statusCmd(srv.args("--json"), &out, &errOut); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var got apiclient.StatusResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out.String())
	}
	if got.Version != "1.2.3" || got.Logs == nil || got.Logs.LastHour != 1234 || got.Database == nil || !got.Database.Healthy {
		t.Errorf("decoded status = %+v", got)
	}
}

func TestStatusHumanOutputUnchanged(t *testing.T) {
	srv := newFakeCLIServer(t)
	var out, errOut bytes.Buffer
	if err := statusCmd(srv.args(), &out, &errOut); err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, want := range []string{
		"OpenTrace Status (" + srv.URL + ")",
		"  Version:     1.2.3",
		"  Uptime:      1h 1m",
		"  Database:    healthy (2MB)",
		"  Ingestion:   1,234 logs (last 1h)",
		"  Errors:      7 (last 1h)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("human output missing %q:\n%s", want, out.String())
		}
	}
	if json.Valid(out.Bytes()) {
		t.Error("default output should be text, not JSON")
	}
}

func TestStatusUnhealthyAndUnreachable(t *testing.T) {
	srv := newFakeCLIServer(t)
	srv.healthy = false
	var out, errOut bytes.Buffer
	if err := statusCmd(srv.args("--json"), &out, &errOut); !errors.Is(err, errUnhealthy) {
		t.Fatalf("unhealthy server: err = %v, want errUnhealthy", err)
	}

	out.Reset()
	err := statusCmd([]string{"--endpoint", "http://127.0.0.1:1", "--json"}, &out, &errOut)
	if !errors.Is(err, errReported) {
		t.Fatalf("unreachable server: err = %v, want errReported", err)
	}
	var payload map[string]string
	if err := json.Unmarshal(errOut.Bytes(), &payload); err != nil || payload["error"] == "" {
		t.Fatalf("--json error output = %q, want {\"error\": ...}", errOut.String())
	}
}

func TestErrorsJSONShape(t *testing.T) {
	srv := newFakeCLIServer(t)
	var out bytes.Buffer
	args := srv.args("--json", "--since", "6h", "--service", "billing", "--env", "staging", "--limit", "5")
	if err := errorsCmd(args, &out); err != nil {
		t.Fatalf("errors --json: %v", err)
	}
	var got struct {
		ErrorGroups []map[string]any `json:"error_groups"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out.String())
	}
	if len(got.ErrorGroups) != 1 {
		t.Fatalf("error_groups = %v", got.ErrorGroups)
	}
	for _, key := range []string{"fingerprint", "exception_class", "message", "service", "occurrence_count", "unique_users", "first_seen_at", "last_seen_at", "impact_score"} {
		if _, ok := got.ErrorGroups[0][key]; !ok {
			t.Errorf("error group missing %q", key)
		}
	}
	q := srv.queries["/api/cli/errors/top"]
	for _, want := range []string{"since=6h", "service=billing", "env=staging", "limit=5"} {
		if !strings.Contains(q, want) {
			t.Errorf("query %q missing %q", q, want)
		}
	}
}

func TestErrorsHumanOutput(t *testing.T) {
	srv := newFakeCLIServer(t)
	var out bytes.Buffer
	if err := errorsCmd(srv.args(), &out); err != nil {
		t.Fatalf("errors: %v", err)
	}
	text := out.String()
	for _, want := range []string{"Top errors (last 24h)", "COUNT", "1,204", "billing", "5m ago", "PG::ConnectionBad: could not connect"} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(srv.queries["/api/cli/errors/top"], "since=24h") {
		t.Errorf("default window not sent: %q", srv.queries["/api/cli/errors/top"])
	}
}

func TestParseErrorsFlags(t *testing.T) {
	opts, err := parseErrorsFlags(nil)
	if err != nil || opts.since != defaultErrorsSince || opts.limit != defaultErrorsLimit || opts.json {
		t.Fatalf("defaults = %+v, %v", opts, err)
	}
	opts, err = parseErrorsFlags([]string{"--json", "--limit", "100", "--since", "2026-12-01T00:00:00Z"})
	if err != nil || !opts.json || opts.limit != 100 || opts.since != "2026-12-01T00:00:00Z" {
		t.Fatalf("parsed = %+v, %v", opts, err)
	}
	for _, bad := range [][]string{
		{"--limit", "0"}, {"--limit", "101"}, {"--limit", "ten"}, {"--since", "yesterday"},
	} {
		if _, err := parseErrorsFlags(bad); err == nil {
			t.Errorf("parseErrorsFlags(%v) accepted", bad)
		}
	}
}

func TestLogsJSONIsNDJSON(t *testing.T) {
	srv := newFakeCLIServer(t)
	var out bytes.Buffer
	if err := logsCmd(srv.args("--json", "--since", "1h", "--level", "error"), &out); err != nil {
		t.Fatalf("logs --json: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%s", len(lines), out.String())
	}
	for _, line := range lines {
		var entry apiclient.LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("line is not a JSON object: %q", line)
		}
		if entry.ID == 0 || entry.Message == "" {
			t.Errorf("entry = %+v", entry)
		}
	}
	q := srv.queries["/api/cli/logs/tail"]
	if !strings.Contains(q, "level=error") || !strings.Contains(q, "since=1h") {
		t.Errorf("filters not sent: %q", q)
	}

	out.Reset()
	if err := logsCmd(srv.args("--no-color"), &out); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if !strings.Contains(out.String(), "ERROR billing      boom") {
		t.Errorf("human output = %q", out.String())
	}
}

func TestCLIFlagHelpers(t *testing.T) {
	args := []string{"--endpoint", "http://x", "--json", "--api-key", "k", "--since"}
	if !hasFlag(args, "--json") || hasFlag(args, "--no-color") {
		t.Error("hasFlag")
	}
	if flagValue(args, "--endpoint") != "http://x" || flagValue(args, "--since") != "" {
		t.Error("flagValue")
	}
}
