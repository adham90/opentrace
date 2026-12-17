package mcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestEndpointFor(t *testing.T) {
	cases := map[string]string{
		"https://trace.example.com":      "https://trace.example.com/mcp",
		"https://trace.example.com/":     "https://trace.example.com/mcp",
		"https://trace.example.com/mcp":  "https://trace.example.com/mcp",
		"http://127.0.0.1:8080/base/mcp": "http://127.0.0.1:8080/base/mcp",
	}
	for in, want := range cases {
		if got := EndpointFor(in); got != want {
			t.Errorf("EndpointFor(%q) = %q, want %q", in, got, want)
		}
	}
}

// runLines feeds lines to the proxy and returns the messages it wrote.
func runLines(t *testing.T, endpoint string, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	in := strings.NewReader(strings.Join(lines, "\n") + "\n")
	if err := Run(context.Background(), Config{Endpoint: endpoint, Token: "tok"}, in, &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("proxy wrote a non-JSON line %q: %v", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

// TestRun_RelaysAndReplaysHeaders checks SSE and JSON replies are relayed,
// notifications get no reply, and the session id and negotiated protocol
// version from initialize are sent on later requests along with the token.
func TestRun_RelaysAndReplaysHeaders(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var env envelope
		_ = json.Unmarshal(body, &env)
		mu.Lock()
		seen[env.Method] = r.Header.Clone()
		mu.Unlock()
		switch env.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-06-18\"}}\n\n")
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\n \"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}\n}")
		}
	}))
	defer srv.Close()

	msgs := runLines(t, srv.URL,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	)
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2 (initialize and tools/list replies): %v", len(msgs), msgs)
	}
	h := seen["tools/list"]
	if h.Get("Mcp-Session-Id") != "sess-1" || h.Get("MCP-Protocol-Version") != "2025-06-18" {
		t.Errorf("later request headers = %v; want session and protocol replayed", h)
	}
	if h.Get("Authorization") != "Bearer tok" {
		t.Errorf("Authorization = %q", h.Get("Authorization"))
	}
}

// TestRun_HTTPErrorBecomesRPCError — a rejected token must fail the call, not
// leave the client waiting for a reply that never comes.
func TestRun_HTTPErrorBecomesRPCError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid or disabled MCP token", http.StatusUnauthorized)
	}))
	defer srv.Close()

	msgs := runLines(t, srv.URL,
		`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1: %v", len(msgs), msgs)
	}
	if msgs[0]["id"] != "a" {
		t.Errorf("error reply id = %v, want a", msgs[0]["id"])
	}
	errObj, _ := msgs[0]["error"].(map[string]any)
	if msg, _ := errObj["message"].(string); !strings.Contains(msg, "401") || !strings.Contains(msg, "invalid or disabled MCP token") {
		t.Errorf("error message = %q", msg)
	}
}

func TestRun_UnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	msgs := runLines(t, url, `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if len(msgs) != 1 || msgs[0]["error"] == nil {
		t.Fatalf("want one error reply, got %v", msgs)
	}
}

func TestRun_RequiresConfig(t *testing.T) {
	if err := Run(context.Background(), Config{Endpoint: "http://x"}, strings.NewReader(""), io.Discard); err == nil {
		t.Error("Run without a token should fail")
	}
}
