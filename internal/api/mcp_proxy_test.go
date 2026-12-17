package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/adham90/opentrace/internal/connector"
	"github.com/adham90/opentrace/internal/mcpproxy"
	"github.com/adham90/opentrace/pkg/store"
)

// swappableHandler lets a test replace the server behind a fixed URL, which
// is what a restart looks like to a client.
type swappableHandler struct{ h atomic.Pointer[http.Handler] }

func (s *swappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.h.Load()).ServeHTTP(w, r)
}

func (s *swappableHandler) swap(h http.Handler) { s.h.Store(&h) }

// mcpChain builds the /mcp handler chain on a fresh Server.
func mcpChain(us *mockUserStore) http.Handler {
	s := newTestServer(withUserStore(us), withRegistry(connector.NewRegistry()))
	h := prepareSSE(s.setupMCPStreamableHTTP())
	h = mcpActivitySession(h)
	h = mcpTokenInfoBridge(h)
	return s.MCPTokenAuth(h)
}

// TestMCPProxy_EndToEnd drives `opentrace mcp`'s proxy with the real go-sdk
// client over stdio pipes, against the real /mcp handler, and keeps the same
// client session across a server restart.
func TestMCPProxy_EndToEnd(t *testing.T) {
	us := newMockUserStore()
	_, token := newMCPTestUser(t, us, store.RoleMember)

	backend := &swappableHandler{}
	backend.swap(mcpChain(us))
	srv := httptest.NewServer(backend)
	defer srv.Close()

	clientToProxy, proxyIn := io.Pipe()
	proxyOut, proxyToClient := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		err := mcpproxy.Run(ctx, mcpproxy.Config{Endpoint: mcpproxy.EndpointFor(srv.URL), Token: token}, clientToProxy, proxyToClient)
		proxyToClient.Close()
		done <- err
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: proxyOut, Writer: proxyIn}, nil)
	if err != nil {
		t.Fatalf("initialize through the proxy: %v", err)
	}
	if !strings.Contains(session.InitializeResult().Instructions, "opentrace_read") {
		t.Error("server instructions did not come through the proxy")
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(tools.Tools) != 2 {
		t.Errorf("tools/list returned %d tools, want opentrace and opentrace_read", len(tools.Tools))
	}

	call := func() string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "opentrace_read",
			Arguments: map[string]any{"tool": "describe", "action": "overview.diagnose", "since": "1h"},
		})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError {
			t.Fatalf("tools/call failed: %s", text)
		}
		return text
	}
	if text := call(); !strings.Contains(text, `"diagnose"`) {
		t.Errorf("describe overview.diagnose through the proxy: %s", text)
	}

	backend.swap(mcpChain(us))
	if text := call(); !strings.Contains(text, `"diagnose"`) {
		t.Errorf("tools/call after restart without re-initializing: %s", text)
	}

	_ = session.Close()
	if err := <-done; err != nil {
		t.Errorf("proxy exited with %v", err)
	}
}
