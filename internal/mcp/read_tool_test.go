package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// auditedActions classifies every action of every tool the admin gateway
// registers, from reading each handler: true changes state (writes OpenTrace's
// stores or the user's database, or sends a message out), false does not.
// It is kept apart from mutatingActions on purpose, so the read tool's gate is
// checked against an independent audit; a new action fails the walk below
// until it is classified here.
//
// overview "notes" and "catchup" write only the caller's own state (agent
// memory, catch-up cursor) and are read-only by decision. admin
// "notifications" lists channels in its plain form; its configuring forms are
// covered by notificationWriteForms.
var auditedActions = map[string]map[string]bool{
	"admin": {
		"settings": false, "update_retention": true, "users": false, "update_role": true,
		"toggle_active": true, "delete_user": true, "audit": false, "activity": false,
		"notifications": false,
	},
	"code":       {"risk": false, "fragile": false},
	"connectors": {"list": false, "get": false, "create": true, "test": true, "update": true, "delete": true},
	"database": {
		"queries": false, "explain": false, "tables": false, "activity": false, "locks": false,
		"connections": false, "indexes": false, "schema": false, "storage": false,
		"kill_query": true, "long_transactions": false,
	},
	"deep_capture": {
		"request_capture": false, "sql_captures": false, "http_captures": false, "email_captures": false,
		"audit_trail": false, "search_audit": false, "search_sql": false, "file_captures": false,
		"get_pii_config": false, "update_pii_config": true, "get_retention": false, "update_retention": true,
	},
	"errors": {
		"list": false, "detail": false, "investigate": false, "impact": false, "user_errors": false,
		"ranking": false, "resolve": true, "ignore": true, "reopen": true, "new": false,
	},
	"healthchecks": {"list": false, "uptime": false, "create": true, "delete": true},
	"logs": {
		"search": false, "context": false, "attributes": false, "stats": false, "summary": false,
		"performance": false, "trace": false, "compare": false,
	},
	"overview": {
		"status": false, "triage": false, "catchup": false, "diagnose": false, "timeline": false,
		"investigate": false, "changes": false, "settings": false, "notes": false, "delete_note": true,
	},
	"servers": {"list": false, "query": false, "health": false},
	"setup":   {"status": false, "detect": false, "guide": false, "db_guide": false, "verify": false},
	"users":   {"timeline": false, "errors": false, "impact": false},
	"watches": {
		"status": false, "create": true, "delete": true, "alerts": false, "dismiss": true,
		"acknowledge": true, "investigate": false,
	},
}

// notificationWriteForms are the admin notifications calls that configure,
// enable, disable or test a channel.
var notificationWriteForms = []map[string]any{
	{"provider": "telegram", "bot_token": "123:abc", "chat_id": "42"},
	{"provider": "telegram", "chat_id": "42"},
	{"provider": "slack", "webhook_url": "https://hooks.slack.com/services/T/B/X"},
	{"provider": "telegram", "enabled": false},
	{"provider": "slack", "enabled": true},
	{"provider": "slack", "test": true},
	{"provider": "telegram", "test": false},
}

// readGatewayWithSpies builds the admin gateway with every inner handler
// replaced by a spy, so a test sees exactly which calls the read tool lets
// through without running any real handler.
func readGatewayWithSpies(t *testing.T) (*Gateway, *[]string) {
	t.Helper()
	gw := buildGateway(fullGatewayDeps(), true, nil)
	var dispatched []string
	for name := range gw.handlers {
		gw.handlers[name] = func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			action, _ := GetArguments(req)["action"].(string)
			dispatched = append(dispatched, name+"."+action)
			return NewToolResultText(`{"ok":true}`), nil
		}
	}
	return gw, &dispatched
}

func callRead(t *testing.T, gw *Gateway, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := gw.ReadHandler()(context.Background(), MakeCallToolRequest(ReadToolName, args))
	if err != nil {
		t.Fatalf("read tool returned a Go error: %v", err)
	}
	return res
}

func refusedByReadTool(res *mcp.CallToolResult) bool {
	if res == nil || !res.IsError || len(res.Content) == 0 {
		return false
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	return ok && strings.Contains(tc.Text, "changes state, so "+ReadToolName+" does not run it")
}

// TestReadTool_RefusesEveryStateChange walks every registered tool and action
// and fails if a state-changing action is reachable through opentrace_read,
// whether the action is passed top-level or inside params.
func TestReadTool_RefusesEveryStateChange(t *testing.T) {
	gw, dispatched := readGatewayWithSpies(t)

	registered := map[string][]string{}
	for _, e := range gw.entries {
		registered[e.Name] = e.Actions
		for _, action := range e.Actions {
			writes, ok := auditedActions[e.Name][action]
			if !ok {
				t.Errorf("%s(action: %q) is not classified in auditedActions; audit it for state changes", e.Name, action)
				continue
			}
			forms := []map[string]any{
				{"tool": e.Name, "action": action},
				{"tool": e.Name, "params": map[string]any{"action": action}},
			}
			for _, args := range forms {
				*dispatched = nil
				res := callRead(t, gw, args)
				if writes {
					if !refusedByReadTool(res) || len(*dispatched) != 0 {
						t.Errorf("%s(action: %q) changes state but %s ran it (args %v)", e.Name, action, ReadToolName, args)
					}
					continue
				}
				if refusedByReadTool(res) || !slices.Equal(*dispatched, []string{e.Name + "." + action}) {
					t.Errorf("%s(action: %q) is read-only but %s did not run it (args %v)", e.Name, action, ReadToolName, args)
				}
			}
		}
	}

	for tool, actions := range auditedActions {
		if _, ok := registered[tool]; !ok {
			t.Errorf("auditedActions classifies tool %q, which the admin gateway does not register", tool)
			continue
		}
		for action := range actions {
			if !slices.Contains(registered[tool], action) {
				t.Errorf("auditedActions classifies %s.%s, which is not an advertised action", tool, action)
			}
		}
	}
}

// TestReadTool_NotificationsOnlyLists proves admin notifications runs through
// opentrace_read only in its listing and status forms; every form that
// configures, enables, disables or tests a channel is refused before dispatch.
func TestReadTool_NotificationsOnlyLists(t *testing.T) {
	gw, dispatched := readGatewayWithSpies(t)

	for _, params := range []map[string]any{{}, {"provider": "slack"}, {"provider": "telegram"}} {
		*dispatched = nil
		res := callRead(t, gw, map[string]any{"tool": "admin", "action": "notifications", "params": params})
		if refusedByReadTool(res) || len(*dispatched) != 1 {
			t.Errorf("listing form %v was refused", params)
		}
	}

	for _, params := range notificationWriteForms {
		*dispatched = nil
		res := callRead(t, gw, map[string]any{"tool": "admin", "action": "notifications", "params": params})
		if !refusedByReadTool(res) || len(*dispatched) != 0 {
			t.Errorf("notifications %v changes a channel but %s ran it", params, ReadToolName)
		}
		if !IsMutating("admin", "notifications", params) {
			t.Errorf("IsMutating(admin, notifications, %v) = false", params)
		}
	}
}

// TestDiscover_ListsMixedActionsAsMutating keeps discover honest about
// actions that change state in some of their forms.
func TestDiscover_ListsMixedActionsAsMutating(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), true, nil)
	for _, e := range gw.entries {
		if e.Name != "admin" {
			continue
		}
		entry := compactDiscoverEntry(e)
		for _, want := range []string{"settings", "notifications", "activity"} {
			if !slices.Contains(entry.Actions, want) {
				t.Errorf("admin discover actions %v lack %q", entry.Actions, want)
			}
		}
		if !slices.Contains(entry.Mutating, "notifications") {
			t.Errorf("admin mutating_actions %v lack notifications", entry.Mutating)
		}
		return
	}
	t.Fatal("admin tool not registered")
}
