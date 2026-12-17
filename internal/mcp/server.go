package mcp

import (
	"context"
	"database/sql"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/adham90/opentrace/internal/config"
	"github.com/adham90/opentrace/internal/connector"
	"github.com/adham90/opentrace/internal/mcp/envscope"
	"github.com/adham90/opentrace/internal/watcher"
	"github.com/adham90/opentrace/pkg/store"
)

// mcpInstructions is sent to the client during the MCP initialize handshake.
// It stays short on purpose: it is paid for in every session, and discover and
// describe return the catalog and parameters on demand.
const mcpInstructions = `OpenTrace holds this project's production logs, errors, requests, traces, users and deploys.

Use opentrace_read for every lookup: it never changes anything, so it runs without approval. Use opentrace (same arguments) only to change state: resolve or ignore errors, create or delete watches and health checks, connectors, admin.

Where to start:
- overview action=diagnose (what is wrong), triage (what needs attention), catchup (what happened since you last looked)
- logs action=search query="..." since="1h"
- errors action=list, then errors action=detail fingerprint="..."
- users action=timeline user_id="..." when a customer reports a problem

since, service, environment, query, level, limit, fingerprint, user_id and trace_id are top-level arguments; other parameters go in params. tool=describe action=<tool> lists each action's parameters.

Follow suggested_tools in responses: their args are already filled in.

Memory: overview action=notes recalls notes from earlier sessions. Read them first, and save what you learn with entity_type, entity_id and note.
`

// Deps holds the dependencies for the MCP server.
type Deps struct {
	Ctx        context.Context // app lifecycle context for background workers
	Registry   *connector.Registry
	MCPToken   string // OPENTRACE_MCP_TOKEN from environment
	ServerName string // OPENTRACE_MCP_NAME — custom server name (default: "opentrace")
	Config     *config.Config

	// Stores — embedded so callers can access deps.LogStore directly.
	store.Stores

	// DB is the raw *sql.DB connection for deep capture queries
	// (tables without a formal store interface).
	DB *sql.DB

	// WatchMetrics is not a store — it's a runtime metrics collector.
	WatchMetrics *watcher.WatchMetrics

	// OnCallStatus reports the on-call agent's health for overview.status.
	// Nil when the agent is not configured.
	OnCallStatus func() (lastSuccess time.Time, lastError string, runsToday int)

	// ReadOnlyData marks a server whose data directory is open read-only (a
	// local stdio server beside the process that owns it): writes are refused
	// and no activity is logged.
	ReadOnlyData bool

	// Runtime services — created during Serve()/NewConfiguredServer(), not by callers.
	// Exported so tests can inject them directly.
	ActivityLogger *ActivityLogger
}

// NewConfiguredServer creates an MCPServer and registers tools based on the
// access level. When isAdmin is true, both read-only and write tools are
// registered; otherwise only read-only tools are registered.
// This is used by both the stdio transport (Serve) and the SSE transport
// (web server).
func NewConfiguredServer(deps Deps, isAdmin bool, serverOpts *mcp.ServerOptions) *mcp.Server {
	name := deps.ServerName
	if name == "" {
		name = "opentrace"
	}

	// Initialize the activity logger on deps if the caller did not supply one.
	//
	// deps is a value, so this assignment is invisible to the caller: a logger
	// created here can only be shut down by its own lifecycle ctx, which
	// closeOnDone wires up. Callers that need deterministic shutdown (Serve)
	// construct the logger themselves and pass it in.
	if deps.ActivityLogger == nil && deps.MCPActivityStore != nil && !deps.ReadOnlyData {
		alCtx := deps.Ctx
		if alCtx == nil {
			alCtx = context.Background()
		}
		al := NewActivityLogger(alCtx, deps.MCPActivityStore, activityLogBuffer, activityLogWorkers)
		al.closeOnDone(alCtx)
		deps.ActivityLogger = al
	}

	if serverOpts == nil {
		serverOpts = &mcp.ServerOptions{}
	}
	serverOpts.Instructions = mcpInstructions
	// Subscribe stays false: no SubscribeHandler is installed, and the SDK
	// honours an explicit Capabilities struct as-is, so advertising it would
	// promise a resources/subscribe that always fails with method-not-found.
	serverOpts.Capabilities = &mcp.ServerCapabilities{
		Tools:     &mcp.ToolCapabilities{ListChanged: false},
		Resources: &mcp.ResourceCapabilities{ListChanged: false, Subscribe: false},
	}
	// Send periodic JSON-RPC pings on every session. Two reasons:
	//   1. Keeps the underlying TCP/SSE stream warm so intermediaries
	//      (Caddy, NAT, Cloudflare, claude-code's own idle timers) don't
	//      treat a quiet session as dead and cut it.
	//   2. Detects and closes truly dead sessions (the SDK tears down when
	//      the peer misses pings), letting the client reconnect cleanly.
	// 25s sits comfortably under the common 60s idle-timeout bar.
	if serverOpts.KeepAlive == 0 {
		serverOpts.KeepAlive = 25 * time.Second
	}

	s := mcp.NewServer(
		&mcp.Implementation{Name: name, Version: "0.1.0"},
		serverOpts,
	)

	b := &CatalogBuilder{}

	// Build the gateway and register the single "opentrace" tool.
	gw := buildGateway(deps, isAdmin, b)
	gatewayTool := gw.Tool()
	gatewayHandler := gw.Handler()

	readHandler := gw.ReadHandler()
	if deps.ReadOnlyData {
		gatewayHandler = refuseDataWrites(gatewayHandler)
		readHandler = refuseDataWrites(readHandler)
	}

	// Wrap the gateway handler with metrics (tool name = "opentrace").
	gatewayHandler = wrapWithMetrics("opentrace", gatewayHandler)
	s.AddTool(gatewayTool, gatewayHandler)

	// The read-only twin, which clients can auto-approve.
	s.AddTool(gw.ReadTool(), wrapWithMetrics(ReadToolName, readHandler))

	// Register MCP resources
	addResources(s, deps)

	// Register MCP prompts
	addPrompts(s)

	return s
}

// Serve starts a stdio-based MCP server that exposes all tools from the
// given connector registry plus watcher/alert management tools.
// It blocks until the connection is closed.
//
// When UserStore and MCPToken are provided, the token is validated against the
// user database. Invalid/disabled tokens result in zero tools being registered
// (the server stays alive but is useless). Members get read-only tools; admins
// get all tools. When no UserStore is provided (backward compat), all tools
// are registered.
//
// The authenticated user's EnvScope is attached to the run context so tool
// handlers can honour multi-env authorization via ScopeFromContext. Stdio
// serves a single user for the life of the process, so the scope is fixed
// at startup — unlike the SSE path, there is no per-request middleware.
func Serve(deps Deps) error {
	// Determine access level.
	isAdmin := true // default: full access (backward compat)
	hasAccess := true
	var user *store.User

	if deps.UserStore != nil && deps.MCPToken != "" {
		parentCtx := deps.Ctx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		u, err := deps.UserStore.GetByMCPToken(ctx, deps.MCPToken)
		cancel()
		if err != nil || u == nil {
			// Invalid token — serve with zero tools.
			hasAccess = false
		} else {
			user = u
			isAdmin = u.Role == store.RoleAdmin
		}
	}

	if !hasAccess {
		// Start server with zero tools — stays alive but useless.
		name := deps.ServerName
		if name == "" {
			name = "opentrace"
		}
		s := mcp.NewServer(
			&mcp.Implementation{Name: name, Version: "0.1.0"},
			&mcp.ServerOptions{
				Capabilities: &mcp.ServerCapabilities{
					Tools: &mcp.ToolCapabilities{ListChanged: false},
				},
			},
		)
		return s.Run(context.Background(), &mcp.StdioTransport{})
	}

	// Create the activity logger here rather than letting NewConfiguredServer
	// do it: it takes deps by value, so a logger it creates would be invisible
	// to this function and could never be drained on exit.
	if deps.ActivityLogger == nil && deps.MCPActivityStore != nil && !deps.ReadOnlyData {
		alCtx := deps.Ctx
		if alCtx == nil {
			alCtx = context.Background()
		}
		deps.ActivityLogger = NewActivityLogger(alCtx, deps.MCPActivityStore, activityLogBuffer, activityLogWorkers)
	}

	s := NewConfiguredServer(deps, isAdmin, nil)

	// Build the run context with the user's env scope attached so tool
	// handlers can resolve authorization via ScopeFromContext. When no
	// user was loaded (e.g. missing UserStore — backward compat path),
	// the scope is empty and handlers fall back to their own defaults.
	runCtx := context.Background()
	if user != nil {
		runCtx = envscope.With(runCtx, envscope.FromUser(user))
	}

	err := s.Run(runCtx, &mcp.StdioTransport{})

	// Clean up on exit.
	if deps.ActivityLogger != nil {
		deps.ActivityLogger.Close()
	}

	return err
}
