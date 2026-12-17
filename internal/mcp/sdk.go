package mcp

// sdk.go holds this package's thin helpers over the go-sdk tool types. The
// result and request helpers forward to internal/mcp/tools, which owns them:
// this package imports tools, so tools cannot import it back.

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/adham90/opentrace/internal/mcp/tools"
)

// ToolHandlerFunc is the handler signature for MCP tool handlers.
type ToolHandlerFunc = mcp.ToolHandler

// NewToolResultText creates a successful CallToolResult with a single text content.
func NewToolResultText(text string) *mcp.CallToolResult {
	return tools.NewToolResultText(text)
}

// NewToolResultError creates an error CallToolResult with a single text content.
func NewToolResultError(text string) *mcp.CallToolResult {
	return tools.NewToolResultError(text)
}

// GetArguments extracts arguments from a CallToolRequest as map[string]any.
// Returns an empty (non-nil) map if arguments are nil or invalid.
func GetArguments(req *mcp.CallToolRequest) map[string]any {
	return tools.GetArguments(req)
}

// MakeCallToolRequest creates a CallToolRequest with the given name and arguments.
// Used for internal dispatching (e.g., gateway → inner handler).
func MakeCallToolRequest(name string, args map[string]any) *mcp.CallToolRequest {
	return tools.MakeCallToolRequest(name, args)
}

// SchemaProperty describes a JSON schema property.
type SchemaProperty struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

// ToolSchema builds a JSON schema object for tool InputSchema from property
// definitions and required field names.
func ToolSchema(properties map[string]SchemaProperty, required []string) map[string]any {
	props := make(map[string]any, len(properties))
	for name, p := range properties {
		prop := map[string]any{"type": p.Type}
		if p.Description != "" {
			prop["description"] = p.Description
		}
		props[name] = prop
	}
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}
