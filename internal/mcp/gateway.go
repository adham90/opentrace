package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// quiet and detail params are documented in the gateway tool description.

// Gateway is the lazy tool loading gateway. It exposes a single MCP tool
// ("opentrace") that dispatches to internal tool handlers based on the
// "tool" and "action" parameters. This dramatically reduces the context
// window usage for coding agents: instead of 14+ tool schemas, the agent
// sees just 1.
type Gateway struct {
	handlers map[string]ToolHandlerFunc
	entries  []GatewayEntry
}

// GatewayEntry describes a tool registered in the gateway (for discover).
type GatewayEntry struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Actions     []string          `json:"actions,omitempty"`
	Category    string            `json:"category"`
	Access      string            `json:"access"`
	ReadOnly    bool              `json:"read_only"`
	Destructive bool              `json:"destructive,omitempty"`
	Idempotent  bool              `json:"idempotent,omitempty"`
	Params      map[string]string `json:"params,omitempty"` // free-form docs for tools without an actionParams entry
}

// NewGateway creates a new Gateway.
func NewGateway() *Gateway {
	return &Gateway{
		handlers: make(map[string]ToolHandlerFunc),
	}
}

// Register adds an internal tool handler to the gateway.
func (g *Gateway) Register(name string, handler ToolHandlerFunc, entry GatewayEntry) {
	g.handlers[name] = handler
	entry.Name = name
	g.entries = append(g.entries, entry)
}

// Tool returns the single MCP tool definition for the gateway.
//
// The annotations describe what the gateway can actually reach: clients use
// destructiveHint to decide whether a call needs confirmation, so it must be
// true whenever any registered tool exposes a destructive action.
func (g *Gateway) Tool() *mcp.Tool {
	readOnly := g.allReadOnly()
	destructive := g.anyDestructive()
	openWorld := true
	return &mcp.Tool{
		Name: "opentrace",
		Description: `OpenTrace monitoring gateway, including actions that change state. ` +
			`Call: tool=<name> action=<action>; the common filters are top-level arguments, anything else goes in params={...}. ` +
			`tool="discover" lists tools; tool="describe" action="<tool>" (or "<tool>.<action>") lists each action's parameters. ` +
			`"since" sets the time window everywhere (e.g. "1h", "24h", "7d", "last_deploy").`,
		InputSchema: gatewayInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    readOnly,
			DestructiveHint: &destructive,
			IdempotentHint:  false,
			OpenWorldHint:   &openWorld,
		},
	}
}

// gatewayInputSchema is the input schema shared by both gateway tools: the
// dispatch fields, the typed shared parameters, and the free-form params
// object for everything action-specific.
func gatewayInputSchema() map[string]any {
	props := sharedParamProperties()
	props["tool"] = SchemaProperty{Type: "string", Description: "Tool name, 'discover', or 'describe'"}
	props["action"] = SchemaProperty{Type: "string", Description: "Action to perform (for describe: a tool name, or tool.action)"}
	props["params"] = SchemaProperty{Type: "object", Description: "Other action parameters (see describe); values here win over top-level ones"}
	props["quiet"] = SchemaProperty{Type: "boolean", Description: "Omit suggested_tools and investigation_context"}
	props["detail"] = SchemaProperty{Type: "string", Description: "'compact' (default), 'brief' (3 items per list) or 'full' (everything, verbose)"}
	return ToolSchema(props, []string{"tool"})
}

// ReadToolName is the read-only twin of the gateway tool. Clients can approve
// it once and let the agent investigate freely, because it refuses every
// action in mutatingActions.
const ReadToolName = "opentrace_read"

// mutatingActions lists, per tool, the actions that change state: they resolve
// or silence errors, create or delete monitoring, reconfigure the instance, or
// touch the user's database. The read tool refuses them.
//
// Two actions that write only the caller's own state are deliberately absent:
// overview "notes" saves the agent's memory, and overview "catchup" advances
// the caller's own catch-up cursor (peek=true reads without advancing).
var mutatingActions = map[string][]string{
	"admin":        {"update_retention", "update_role", "toggle_active", "delete_user"},
	"connectors":   {"create", "update", "delete", "test"},
	"database":     {"kill_query"},
	"deep_capture": {"update_pii_config", "update_retention"},
	"errors":       {"resolve", "ignore", "reopen"},
	"healthchecks": {"create", "delete"},
	"overview":     {"delete_note"},
	"watches":      {"create", "delete", "dismiss", "acknowledge"},
}

// mutatingParams lists, per tool and action, the parameters that turn an
// otherwise read-only action into a state change. admin "notifications" with
// none of them lists the channels; with any of them it configures, enables,
// disables or sends a test through a channel.
var mutatingParams = map[string]map[string][]string{
	"admin": {"notifications": {"bot_token", "chat_id", "webhook_url", "enabled", "test"}},
}

// IsMutating reports whether calling tool/action with args changes state.
// args are the arguments the inner tool receives (see innerArguments); a
// parameter in mutatingParams counts as soon as it is present, whatever its
// value.
func IsMutating(tool, action string, args map[string]any) bool {
	if slices.Contains(mutatingActions[tool], action) {
		return true
	}
	for _, p := range mutatingParams[tool][action] {
		if v, ok := args[p]; ok && v != nil {
			return true
		}
	}
	return false
}

// mayMutate reports whether some form of tool/action changes state, for the
// mutating_actions lists in discover and describe.
func mayMutate(tool, action string) bool {
	return slices.Contains(mutatingActions[tool], action) || len(mutatingParams[tool][action]) > 0
}

// innerArguments builds the arguments the gateway hands the inner tool: params,
// plus the shared top-level filters, plus the action (the top-level one wins
// over one inside params).
func innerArguments(args map[string]any) (action string, params map[string]any) {
	action, _ = args["action"].(string)
	params, _ = args["params"].(map[string]any)
	if params == nil {
		params = make(map[string]any)
	}
	mergeSharedParams(args, params)
	if action != "" {
		params["action"] = action
	} else {
		action, _ = params["action"].(string)
	}
	return action, params
}

// ReadTool returns the read-only gateway tool. It accepts the same arguments
// as Tool but only dispatches actions that do not change state.
func (g *Gateway) ReadTool() *mcp.Tool {
	closedWorld := false
	return &mcp.Tool{
		Name: ReadToolName,
		Description: `Read-only OpenTrace: logs, errors, requests, traces, users, deploys and database health from production. ` +
			`Safe to call without asking. Call: tool=<name> action=<action>; the common filters are top-level arguments, anything else goes in params={...}. ` +
			`tool="discover" lists tools; tool="describe" action="<tool>" (or "<tool>.<action>") lists each action's parameters. ` +
			`"since" sets the time window everywhere (e.g. "1h", "24h", "7d", "last_deploy"). ` +
			`Actions that change state (resolve an error, create a watch) are on the "opentrace" tool.`,
		InputSchema: gatewayInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: &closedWorld,
			IdempotentHint:  true,
			OpenWorldHint:   &closedWorld,
		},
	}
}

// ReadHandler dispatches like Handler but refuses mutating actions, pointing
// the agent at the full tool instead.
func (g *Gateway) ReadHandler() ToolHandlerFunc {
	full := g.Handler()
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := GetArguments(request)
		toolName, _ := args["tool"].(string)
		action, params := innerArguments(args)
		if IsMutating(toolName, action, params) {
			return NewToolResultError(fmt.Sprintf(
				"%s(action: %q) changes state, so %s does not run it. Call the \"opentrace\" tool with the same arguments.",
				toolName, action, ReadToolName)), nil
		}
		return full(ctx, request)
	}
}

// writesData reports whether a gateway call would write OpenTrace's own
// data: a mutating action, or overview notes with a note to save.
func writesData(args map[string]any) (toolName, action string, writes bool) {
	toolName, _ = args["tool"].(string)
	action, params := innerArguments(args)
	if IsMutating(toolName, action, params) {
		return toolName, action, true
	}
	if toolName == "overview" && action == "notes" {
		note, _ := args["note"].(string)
		if v, _ := params["note"].(string); v != "" {
			note = v
		}
		return toolName, action, note != ""
	}
	return toolName, action, false
}

// refuseDataWrites wraps a gateway handler for a server whose data directory
// is open read-only (a local `opentrace mcp` beside the server that owns it), so
// a write is refused up front with the way to run it instead of failing deep
// in the store.
func refuseDataWrites(handler ToolHandlerFunc) ToolHandlerFunc {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if toolName, action, writes := writesData(GetArguments(request)); writes {
			return NewToolResultError(fmt.Sprintf(
				"%s(action: %q) changes state, and this local opentrace mcp opens the data directory read-only. "+
					"Set OPENTRACE_URL and OPENTRACE_MCP_TOKEN to run it on the OpenTrace server.",
				toolName, action)), nil
		}
		return handler(ctx, request)
	}
}

// anyDestructive reports whether any registered tool exposes a destructive
// action. A gateway with nothing registered is not destructive.
func (g *Gateway) anyDestructive() bool {
	for _, e := range g.entries {
		if e.Destructive {
			return true
		}
	}
	return false
}

// allReadOnly reports whether every registered tool is read-only.
func (g *Gateway) allReadOnly() bool {
	for _, e := range g.entries {
		if !e.ReadOnly {
			return false
		}
	}
	return true
}

// Handler returns the MCP handler for the gateway tool.
func (g *Gateway) Handler() ToolHandlerFunc {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := GetArguments(request)
		toolName, _ := args["tool"].(string)

		switch toolName {
		case "", "discover":
			return g.handleDiscover(args)
		case "describe":
			return g.handleDescribe(args, requestedDetail(args) == detailFull)
		}

		handler, ok := g.handlers[toolName]
		if !ok {
			var valid []string
			for _, e := range g.entries {
				valid = append(valid, e.Name)
			}
			sort.Strings(valid)
			return NewToolResultError(fmt.Sprintf(
				"unknown tool %q. Available: %s. Use tool=\"discover\" for details.",
				toolName, strings.Join(valid, ", "))), nil
		}

		_, params := innerArguments(args)
		innerReq := MakeCallToolRequest(toolName, params)

		result, err := handler(ctx, innerReq)
		if err != nil {
			return result, err
		}

		// Post-processing: quiet mode and detail level.
		quiet, _ := args["quiet"].(bool)
		return g.postProcess(result, quiet, requestedDetail(args)), nil
	}
}

// Response detail levels accepted by the "detail" argument.
const (
	detailCompact = "compact"
	detailBrief   = "brief"
	detailFull    = "full"
)

// requestedDetail reads the detail level from the top-level arguments.
func requestedDetail(args map[string]any) string {
	d, _ := args["detail"].(string)
	return d
}

// postProcess shapes a successful tool result for the requested detail level
// and quiet flag. Any detail other than "full" or "brief" means compact (see
// compactResponse); brief additionally cuts top-level lists to three items;
// full leaves the handler's output as it was. A JSON-object result is also
// returned as structuredContent.
func (g *Gateway) postProcess(result *mcp.CallToolResult, quiet bool, detail string) *mcp.CallToolResult {
	if result == nil || result.IsError {
		return result
	}

	for i, content := range result.Content {
		tc, ok := content.(*mcp.TextContent)
		if !ok {
			continue
		}
		data, ok := decodeObject(tc.Text)
		if !ok {
			continue
		}

		if quiet || detail != detailFull {
			if quiet {
				delete(data, suggestionsKey)
				delete(data, "investigation_context")
			}
			if detail != detailFull {
				compactResponse(data)
			}
			if detail == detailBrief {
				truncateForBrief(data)
			}
			if out, err := encodeObject(data); err == nil {
				// TextContent is a pointer in go-sdk, so mutate in place.
				tc.Text = string(out)
			}
		}
		if i == 0 {
			result.StructuredContent = json.RawMessage(tc.Text)
		}
	}

	return result
}

// truncateForBrief truncates top-level arrays to briefArrayCap items, records
// how many there were, and reports whether anything was cut.
func truncateForBrief(data map[string]any) bool {
	modified := false
	for key, val := range data {
		if v, ok := val.([]any); ok && len(v) > briefArrayCap {
			data[key] = v[:briefArrayCap]
			data[key+"_total"] = len(v)
			data[key+"_truncated"] = true
			modified = true
		}
	}
	return modified
}

// discoverTool is a tool's compact discover entry: what it is for, what it
// can do, and which of those actions change state.
type discoverTool struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Actions     []string `json:"actions,omitempty"`
	Mutating    []string `json:"mutating_actions,omitempty"`
}

// compactDiscoverEntry trims a catalog entry to what an agent needs to pick a
// tool; describe has the rest.
func compactDiscoverEntry(e GatewayEntry) discoverTool {
	t := discoverTool{Name: e.Name, Description: shortDescription(e.Description, e.Actions), Actions: e.Actions}
	for _, a := range e.Actions {
		if mayMutate(e.Name, a) {
			t.Mutating = append(t.Mutating, a)
		}
	}
	return t
}

// handleDiscover returns a catalog of available tools, grouped by category.
func (g *Gateway) handleDiscover(args map[string]any) (*mcp.CallToolResult, error) {
	full := requestedDetail(args) == detailFull
	categoryFilter, _ := args["action"].(string)

	var filtered []GatewayEntry
	for _, e := range g.entries {
		if categoryFilter != "" && categoryFilter != "discover" &&
			!strings.EqualFold(e.Category, categoryFilter) {
			continue
		}
		filtered = append(filtered, e)
	}

	// Group by category.
	type categoryGroup struct {
		Category string `json:"category"`
		Tools    any    `json:"tools"`
	}

	categoryOrder := make([]string, 0)
	grouped := make(map[string][]GatewayEntry)
	for _, e := range filtered {
		cat := e.Category
		if cat == "" {
			cat = "Other"
		}
		if _, seen := grouped[cat]; !seen {
			categoryOrder = append(categoryOrder, cat)
		}
		grouped[cat] = append(grouped[cat], e)
	}

	groups := make([]categoryGroup, 0, len(categoryOrder))
	for _, cat := range categoryOrder {
		var catTools any = grouped[cat]
		if !full {
			compact := make([]discoverTool, 0, len(grouped[cat]))
			for _, e := range grouped[cat] {
				compact = append(compact, compactDiscoverEntry(e))
			}
			catTools = compact
		}
		groups = append(groups, categoryGroup{Category: cat, Tools: catTools})
	}

	resp := map[string]any{
		"total_tools": len(filtered),
		"categories":  groups,
		"usage":       `tool="<name>" action="<action>"; pass ` + sharedParamNames() + ` top-level, anything else in params={...}`,
		"tip":         `tool="describe" action="<tool>" (or "<tool>.<action>") lists each action's parameters.`,
	}

	data, err := json.Marshal(resp)
	if err != nil {
		return NewToolResultError(fmt.Sprintf("failed to marshal catalog: %v", err)), nil
	}
	return NewToolResultText(string(data)), nil
}

// handleDescribe returns parameter documentation for one tool, or for one
// action when asked for "<tool>.<action>". Parameter lists come from the
// actionParams table, so they always match what the handlers read.
func (g *Gateway) handleDescribe(args map[string]any, full bool) (*mcp.CallToolResult, error) {
	target, _ := args["action"].(string)
	if target == "" {
		return NewToolResultError("specify the tool name in the action parameter: tool=\"describe\" action=\"logs\""), nil
	}
	toolName, onlyAction, _ := strings.Cut(target, ".")

	var entry *GatewayEntry
	for i := range g.entries {
		if g.entries[i].Name == toolName {
			entry = &g.entries[i]
			break
		}
	}
	if entry == nil {
		return NewToolResultError(fmt.Sprintf("unknown tool %q. Use tool=\"discover\" to see available tools.", toolName)), nil
	}

	actions := entry.Actions
	if onlyAction != "" {
		if !slices.Contains(actions, onlyAction) {
			return NewToolResultError(fmt.Sprintf("unknown action %q for %s. Actions: %s",
				onlyAction, toolName, strings.Join(actions, ", "))), nil
		}
		actions = []string{onlyAction}
	}

	data, _ := json.Marshal(describeResponse(*entry, actions, full))
	return NewToolResultText(string(data)), nil
}

// describeResponse builds the describe payload for entry restricted to actions.
func describeResponse(e GatewayEntry, actions []string, full bool) map[string]any {
	resp := map[string]any{
		"name":        e.Name,
		"description": e.Description,
		"read_only":   e.ReadOnly,
	}
	if full || e.Destructive {
		resp["destructive"] = e.Destructive
	}
	if full || e.Idempotent {
		resp["idempotent"] = e.Idempotent
	}
	if full {
		resp["category"] = e.Category
		resp["access"] = e.Access
	}
	if len(actions) > 0 {
		resp["actions"] = actions
	}
	var writes []string
	for _, a := range actions {
		if mayMutate(e.Name, a) {
			writes = append(writes, a)
		}
	}
	if len(writes) > 0 {
		resp["mutating_actions"] = writes
	}
	perAction, shared := describeActionParams(e.Name, actions, full)
	if len(perAction) > 0 {
		resp["action_params"] = perAction
	}
	if len(shared) > 0 {
		resp["shared_params"] = shared
	}
	if len(e.Params) > 0 {
		resp["params"] = e.Params
	}
	if notes := notesFor(e.Name, actions); len(notes) > 0 {
		resp["notes"] = notes
	}
	return resp
}
