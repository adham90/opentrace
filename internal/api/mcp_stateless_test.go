package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/connector"
	"github.com/adham90/opentrace/pkg/store"
)

// mcpTestProtocolVersion is the MCP protocol version the stateless tests speak.
const mcpTestProtocolVersion = "2025-06-18"

// rpcReply is one JSON-RPC response read back from the /mcp endpoint.
type rpcReply struct {
	status    int
	sessionID string
	msg       map[string]any
}

// postRPC sends one JSON-RPC message to an /mcp handler and decodes the reply,
// whether the server answered with application/json or an SSE stream.
func postRPC(t *testing.T, url, token, sessionID string, body map[string]any) rpcReply {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
		req.Header.Set("MCP-Protocol-Version", mcpTestProtocolVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()

	out := rpcReply{status: resp.StatusCode, sessionID: resp.Header.Get("Mcp-Session-Id")}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		line = strings.TrimPrefix(line, "data:")
		if !strings.HasPrefix(strings.TrimSpace(line), "{") {
			continue
		}
		if err := json.Unmarshal([]byte(line), &out.msg); err == nil {
			break
		}
	}
	return out
}

// newMCPTestUser registers an MCP-enabled user and returns its token.
func newMCPTestUser(t *testing.T, us *mockUserStore, role store.UserRole) (*store.User, string) {
	t.Helper()
	token := "mcp_test_" + string(role)
	u, err := us.Create(t.Context(), store.CreateUserParams{
		Email: string(role) + "@example.com", Role: role, MCPToken: &token,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	u.MCPEnabled = true
	return u, token
}

// newMCPTestHandler builds the /mcp handler chain (as server.go mounts it,
// minus the rate limiter) on a fresh Server, the way a restarted process would.
func newMCPTestHandler(us *mockUserStore, activity store.MCPActivityStore) *httptest.Server {
	s := newTestServer(withUserStore(us), withRegistry(connector.NewRegistry()))
	s.mcpActivityStore = activity
	h := prepareSSE(s.setupMCPStreamableHTTP())
	h = mcpActivitySession(h)
	h = mcpTokenInfoBridge(h)
	return httptest.NewServer(s.MCPTokenAuth(h))
}

func toolCall(id int, name string, args map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	}
}

func toolText(t *testing.T, r rpcReply) (string, bool) {
	t.Helper()
	result, ok := r.msg["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in reply (status %d): %v", r.status, r.msg)
	}
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("empty content: %v", result)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	isErr, _ := result["isError"].(bool)
	return text, isErr
}

// TestMCPStreamableHTTP_SurvivesRestart pins the stateless transport: a client
// that initialized against one server process keeps working, without
// re-initializing, against a freshly constructed handler. The stateful handler
// answered that second request with 404 "session not found".
func TestMCPStreamableHTTP_SurvivesRestart(t *testing.T) {
	us := newMockUserStore()
	_, token := newMCPTestUser(t, us, store.RoleAdmin)

	before := newMCPTestHandler(us, nil)
	initReply := postRPC(t, before.URL, token, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": mcpTestProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	if initReply.status != http.StatusOK {
		t.Fatalf("initialize status = %d", initReply.status)
	}
	if initReply.sessionID == "" {
		t.Fatal("initialize should still issue an Mcp-Session-Id")
	}
	before.Close()

	after := newMCPTestHandler(us, nil)
	defer after.Close()
	reply := postRPC(t, after.URL, token, initReply.sessionID,
		toolCall(2, "opentrace_read", map[string]any{"tool": "discover"}))
	if reply.status != http.StatusOK {
		t.Fatalf("tools/call after restart: status = %d, want 200", reply.status)
	}
	text, isErr := toolText(t, reply)
	if isErr || !strings.Contains(text, "total_tools") {
		t.Fatalf("tools/call after restart returned isError=%v: %s", isErr, text)
	}
}

// TestMCPStreamableHTTP_RoleStillPerRequest checks that statelessness did not
// loosen authorization: each request picks the server from its own token.
func TestMCPStreamableHTTP_RoleStillPerRequest(t *testing.T) {
	us := newMockUserStore()
	_, memberToken := newMCPTestUser(t, us, store.RoleMember)
	_, adminToken := newMCPTestUser(t, us, store.RoleAdmin)
	srv := newMCPTestHandler(us, nil)
	defer srv.Close()

	adminCall := toolCall(1, "opentrace", map[string]any{"tool": "describe", "action": "admin"})
	if text, isErr := toolText(t, postRPC(t, srv.URL, adminToken, "s1", adminCall)); isErr {
		t.Fatalf("admin should see the admin tool: %s", text)
	}
	if text, isErr := toolText(t, postRPC(t, srv.URL, memberToken, "s1", adminCall)); !isErr {
		t.Fatalf("member must not see the admin tool, even reusing a session id: %s", text)
	}

	unauth := postRPC(t, srv.URL, "wrong-token", "", adminCall)
	if unauth.status != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", unauth.status)
	}
}

// TestMCPStreamableHTTP_ActivityAttribution checks activity rows keep a stable
// identity without server-side sessions: the client's Mcp-Session-Id when it
// sends one, otherwise the token's user.
func TestMCPStreamableHTTP_ActivityAttribution(t *testing.T) {
	us := newMockUserStore()
	user, token := newMCPTestUser(t, us, store.RoleAdmin)
	activity := newMockMCPActivityStore()
	srv := newMCPTestHandler(us, activity)
	defer srv.Close()

	call := toolCall(1, "opentrace_read", map[string]any{"tool": "setup", "action": "status"})
	postRPC(t, srv.URL, token, "client-session-1", call)
	postRPC(t, srv.URL, token, "", call)

	deadline := time.Now().Add(2 * time.Second)
	var events []store.MCPActivityEvent
	for time.Now().Before(deadline) {
		events, _ = activity.Recent(t.Context(), 10)
		if len(events) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(events) != 2 {
		t.Fatalf("logged %d activity rows, want 2", len(events))
	}
	got := map[string]bool{}
	for _, e := range events {
		if e.UserID != user.ID {
			t.Errorf("activity row user = %q, want %q", e.UserID, user.ID)
		}
		got[e.SessionID] = true
	}
	for _, want := range []string{"client-session-1", "user:" + user.ID} {
		if !got[want] {
			t.Errorf("missing activity session %q; got %v", want, got)
		}
	}
}
