package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/adham90/opentrace/internal/connector"
	"github.com/adham90/opentrace/internal/testutil/mocks"
	"github.com/adham90/opentrace/pkg/store"
)

// fullGatewayDeps returns deps under which every gateway tool registers.
func fullGatewayDeps() Deps {
	return Deps{
		Registry: connector.NewRegistry(),
		DB:       new(sql.DB),
		Stores: store.Stores{
			DSStore:          mocks.NewDataSourceStore(),
			LogStore:         mocks.NewLogStore(),
			ServerStore:      mocks.NewServerStore(),
			MetricStore:      mocks.NewMetricStore(),
			UserStore:        mocks.NewUserStore(),
			SettingsStore:    mocks.NewSettingsStore(),
			WatchStore:       mocks.NewWatchStore(),
			ErrorGroupStore:  mocks.NewErrorGroupStore(),
			HealthCheckStore: mocks.NewHealthCheckStore(),
			AgentNoteStore:   mocks.NewAgentNoteStore(),
			ErrorImpactStore: mocks.NewErrorImpactStore(),
			CodeEntityStore:  mocks.NewCodeEntityStore(),
			DeployStore:      mocks.NewDeployStore(),
		},
	}
}

// TestActionParams_CoverEveryAction keeps the parameter table and the
// registered actions in lockstep: an action added without documenting its
// parameters, or a documented action that no longer exists, fails here.
func TestActionParams_CoverEveryAction(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), true, nil)
	registered := map[string]bool{}
	for _, e := range gw.entries {
		registered[e.Name] = true
		for _, a := range e.Actions {
			if _, ok := paramsFor(e.Name, a); !ok {
				t.Errorf("%s(action: %q) has no actionParams entry", e.Name, a)
			}
		}
		for a := range actionParams[e.Name] {
			if !containsString(e.Actions, a) {
				t.Errorf("actionParams documents %s.%s, which is not an advertised action", e.Name, a)
			}
		}
	}
	for tool := range actionParams {
		if !registered[tool] {
			t.Errorf("actionParams documents tool %q, which the admin gateway does not register", tool)
		}
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestActionParams_WellFormed rejects duplicate or untyped parameters.
func TestActionParams_WellFormed(t *testing.T) {
	validTypes := map[string]bool{"string": true, "integer": true, "number": true, "boolean": true, "object": true, "array": true}
	for tool, actions := range actionParams {
		for action, specs := range actions {
			seen := map[string]bool{}
			for _, p := range specs {
				if seen[p.Name] {
					t.Errorf("%s.%s lists %q twice", tool, action, p.Name)
				}
				seen[p.Name] = true
				if !validTypes[p.Type] {
					t.Errorf("%s.%s param %q has type %q", tool, action, p.Name, p.Type)
				}
			}
		}
	}
}

// TestGatewayTool_TypedSharedParams checks the shared parameters are typed
// top-level properties of both gateway tools.
func TestGatewayTool_TypedSharedParams(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), false, nil)
	for _, tool := range []*mcpsdk.Tool{gw.Tool(), gw.ReadTool()} {
		props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
		for _, p := range sharedParams {
			prop, ok := props[p.Name].(map[string]any)
			if !ok {
				t.Errorf("%s: missing typed property %q", tool.Name, p.Name)
				continue
			}
			if prop["type"] != p.Type {
				t.Errorf("%s: %q type = %v, want %s", tool.Name, p.Name, prop["type"], p.Type)
			}
		}
		if _, ok := props["params"]; !ok {
			t.Errorf("%s: params must stay for action-specific arguments", tool.Name)
		}
	}
}

// TestGateway_TopLevelParamsMerge — typed top-level arguments reach the
// handler, and an explicit value in params wins over the top-level one.
func TestGateway_TopLevelParamsMerge(t *testing.T) {
	gw := NewGateway()
	var got map[string]any
	gw.Register("logs", func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		got = GetArguments(req)
		return NewToolResultText(`{}`), nil
	}, GatewayEntry{Actions: []string{"search"}})

	_, err := gw.Handler()(context.Background(), MakeCallToolRequest("opentrace", map[string]any{
		"tool": "logs", "action": "search",
		"since": "24h", "limit": 5, "service": "top-level",
		"params": map[string]any{"service": "from-params", "offset": 10},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got["since"] != "24h" || got["limit"] != float64(5) {
		t.Errorf("top-level since/limit not merged: %v", got)
	}
	if got["service"] != "from-params" {
		t.Errorf("service = %v, want the params value to win", got["service"])
	}
	if got["offset"] != float64(10) || got["action"] != "search" {
		t.Errorf("params/action lost: %v", got)
	}
}

func describeJSON(t *testing.T, gw *Gateway, args map[string]any) map[string]any {
	t.Helper()
	args["tool"] = "describe"
	res, err := gw.Handler()(context.Background(), MakeCallToolRequest("opentrace", args))
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcpsdk.TextContent).Text
	if res.IsError {
		t.Fatalf("describe failed: %s", text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("describe returned invalid JSON: %v", err)
	}
	return out
}

// TestDescribe_PerActionParams checks describe lists each action's parameters
// with type and requiredness, and speaks "since" (not time_range).
func TestDescribe_PerActionParams(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), false, nil)

	logs := describeJSON(t, gw, map[string]any{"action": "logs"})
	raw, _ := json.Marshal(logs)
	if strings.Contains(string(raw), "time_range") {
		t.Errorf("describe logs still advertises time_range: %s", raw)
	}
	perAction := logs["action_params"].(map[string]any)
	if len(perAction) != len(actionParams["logs"]) {
		t.Errorf("describe logs covers %d actions, want %d", len(perAction), len(actionParams["logs"]))
	}
	trace := perAction["trace"].(map[string]any)
	if trace["trace_id"] != "string, required" {
		t.Errorf("trace.trace_id = %v, want \"string, required\"", trace["trace_id"])
	}
	shared := logs["shared_params"].(map[string]any)
	if shared["since"] != sinceDoc {
		t.Errorf("shared since doc = %v", shared["since"])
	}

	one := describeJSON(t, gw, map[string]any{"action": "errors.resolve", "detail": "full"})
	specs := one["action_params"].(map[string]any)
	if len(specs) != 1 {
		t.Fatalf("errors.resolve should describe one action, got %v", specs)
	}
	var required []string
	for _, s := range specs["resolve"].([]any) {
		spec := s.(map[string]any)
		if spec["required"] == true {
			required = append(required, spec["name"].(string))
		}
	}
	if strings.Join(required, ",") != "fingerprint,reason" {
		t.Errorf("errors.resolve required = %v, want fingerprint,reason", required)
	}
	if w := one["mutating_actions"].([]any); len(w) != 1 || w[0] != "resolve" {
		t.Errorf("mutating_actions = %v", w)
	}
}

// TestDescribe_WatchConditionGrammar — the condition grammar moved out of the
// server instructions and must be reachable from describe.
func TestDescribe_WatchConditionGrammar(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), true, nil)
	for _, target := range []string{"watches", "watches.create"} {
		out := describeJSON(t, gw, map[string]any{"action": target})
		notes, _ := out["notes"].(map[string]any)
		if text, _ := notes["create"].(string); !strings.Contains(text, "baseline_multiple") {
			t.Errorf("describe %s lacks the condition grammar: %v", target, out["notes"])
		}
	}
	if out := describeJSON(t, gw, map[string]any{"action": "watches.status"}); out["notes"] != nil {
		t.Error("notes for create should not ride along on other actions")
	}
	if strings.Contains(mcpInstructions, "baseline_multiple") {
		t.Error("the condition grammar belongs in describe, not the instructions")
	}
}

// TestDescribe_MemberHidesAdminActions — the member server must not document
// actions it refuses.
func TestDescribe_MemberHidesAdminActions(t *testing.T) {
	gw := buildGateway(fullGatewayDeps(), false, nil)
	out := describeJSON(t, gw, map[string]any{"action": "connectors"})
	if _, ok := out["action_params"].(map[string]any)["create"]; ok {
		t.Error("member describe documents connectors.create")
	}
}
