package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// gatewayReply runs a stub tool that returns body through the gateway with
// the given extra arguments and returns the text the agent receives.
func gatewayReply(t *testing.T, body string, extra map[string]any) *mcpsdk.CallToolResult {
	t.Helper()
	gw := NewGateway()
	gw.Register("stub", func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return NewToolResultText(body), nil
	}, GatewayEntry{})
	args := map[string]any{"tool": "stub"}
	for k, v := range extra {
		args[k] = v
	}
	res, err := gw.Handler()(context.Background(), MakeCallToolRequest("opentrace", args))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func replyText(res *mcpsdk.CallToolResult) string {
	return res.Content[0].(*mcpsdk.TextContent).Text
}

func TestCompact_DefaultShrinksResponse(t *testing.T) {
	rows := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		rows = append(rows, fmt.Sprintf(`{"line":%d,"env":"production","flag":false,"count":0}`, i))
	}
	body := `{
		"total": 0, "empty": "", "nothing": null, "none": [], "obj": {},
		"entries": [{"id": 9007199254740993, "env": "production", "msg": "a"},
		            {"id": 2, "env": "production", "msg": "b"},
		            {"id": 3, "env": "production", "msg": "c"}],
		"text_summary": "a\nb\nc",
		"detail": {"frames": [` + strings.Join(rows, ",") + `], "blank": ""},
		"suggested_tools": [{"tool": "logs", "args": {"action": "search"}, "ranking_source": "static"},
		                    {"tool": "logs", "args": {"action": "trace"}, "ranking_source": "static"},
		                    {"tool": "logs", "args": {"action": "context"}, "ranking_source": "static"}]
	}`
	res := gatewayReply(t, body, nil)
	text := replyText(res)

	for _, gone := range []string{"ranking_source", `"empty"`, `"nothing"`, `"obj"`, "text_summary", `"flag"`, `"count"`, `"blank"`} {
		if strings.Contains(text, gone) {
			t.Errorf("compact output still contains %s: %s", gone, text)
		}
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if out["total"] == nil {
		t.Error("a top-level 0 is an answer and must stay")
	}
	if _, ok := out["none"]; !ok {
		t.Error("an empty top-level list must stay so 'no results' is explicit")
	}
	if common, _ := out["entries_common"].(map[string]any); common["env"] != "production" {
		t.Errorf("identical field not hoisted: %v", out["entries_common"])
	}
	if !strings.Contains(text, "9007199254740993") {
		t.Error("int64 IDs must survive without float64 rounding")
	}
	detail := out["detail"].(map[string]any)
	if n := len(detail["frames"].([]any)); n != compactArrayCap {
		t.Errorf("nested list has %d items, want cap %d", n, compactArrayCap)
	}
	if detail["frames_total"] != json.Number("25") {
		t.Errorf("frames_total = %v, want 25", detail["frames_total"])
	}
	if res.StructuredContent == nil {
		t.Error("JSON-object results should carry structuredContent")
	}
}

func TestCompact_ParentScopedFieldNotRepeated(t *testing.T) {
	body := `{"environment":"production","top":[{"environment":"production","n":"a"},{"environment":"production","n":"b"},{"environment":"production","n":"c"}]}`
	text := replyText(gatewayReply(t, body, nil))
	if strings.Count(text, "production") != 1 || strings.Contains(text, "top_common") {
		t.Errorf("environment the response is scoped to should appear once: %s", text)
	}
}

func TestCompact_TopLevelListsNeverCut(t *testing.T) {
	items := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d}`, i))
	}
	text := replyText(gatewayReply(t, `{"entries":[`+strings.Join(items, ",")+`],"next_offset":60}`, nil))
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if n := len(out["entries"].([]any)); n != 60 {
		t.Errorf("top-level page cut to %d items; pagination would skip results", n)
	}
}

func TestCompact_FullKeepsVerboseOutput(t *testing.T) {
	body := `{"suggested_tools":[{"tool":"logs","ranking_source":"static"}],"empty":"","text_summary":"x","entries":[]}`
	res := gatewayReply(t, body, map[string]any{"detail": "full"})
	if replyText(res) != body {
		t.Errorf("detail=full changed the output: %s", replyText(res))
	}
	if string(res.StructuredContent.(json.RawMessage)) != body {
		t.Error("structuredContent should mirror the text")
	}
}

func TestCompact_NonObjectUntouched(t *testing.T) {
	res := gatewayReply(t, "No logs found", nil)
	if replyText(res) != "No logs found" || res.StructuredContent != nil {
		t.Errorf("plain-text results must pass through: %q", replyText(res))
	}
}

func TestShortDescription(t *testing.T) {
	actions := []string{"search", "stats"}
	if got := shortDescription("Log tools: search, stats", actions); got != "Log tools" {
		t.Errorf("got %q", got)
	}
	if got := shortDescription("Note: something else", actions); got != "Note: something else" {
		t.Errorf("non-action suffix must stay, got %q", got)
	}
}
