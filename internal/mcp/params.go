package mcp

import (
	"fmt"
	"strings"
)

// ParamSpec documents one parameter of a gateway action. Every parameter list
// an agent sees — the typed top-level gateway properties and the per-action
// lists returned by describe — is generated from sharedParams and
// actionParams, so documentation and schema cannot disagree.
type ParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// sinceDoc is the one description of the time-window parameter.
const sinceDoc = `Time window: 15m, 1h, 24h, 7d, an RFC3339 timestamp, or "last_deploy"`

// sharedParams are the parameters most actions accept. They are exposed as
// typed top-level properties of the gateway tools and merged into params on
// every call, so agents can pass them without knowing the params nesting.
var sharedParams = []ParamSpec{
	{Name: "since", Type: "string", Description: sinceDoc},
	{Name: "service", Type: "string", Description: "Service name"},
	{Name: "environment", Type: "string", Description: "Environment; defaults to the token's own"},
	{Name: "query", Type: "string", Description: "Full-text search text"},
	{Name: "level", Type: "string", Description: "Log level: debug, info, warn, error, fatal"},
	{Name: "limit", Type: "integer", Description: "Max results"},
	{Name: "fingerprint", Type: "string", Description: "Error group fingerprint (from errors list)"},
	{Name: "user_id", Type: "string", Description: "End-user ID as sent in logs"},
	{Name: "trace_id", Type: "string", Description: "Trace / correlation ID"},
}

// sharedParam returns the shared spec for name. It panics on an unknown name:
// the tables below are static, and a typo there is a programming error that
// every test run catches.
func sharedParam(name string) ParamSpec {
	for _, p := range sharedParams {
		if p.Name == name {
			return p
		}
	}
	panic(fmt.Sprintf("mcp: %q is not a shared parameter", name))
}

// opt is an optional shared parameter.
func opt(name string) ParamSpec { return sharedParam(name) }

// must is a required shared parameter.
func must(name string) ParamSpec {
	p := sharedParam(name)
	p.Required = true
	return p
}

// arg is an optional action-specific parameter.
func arg(name, typ, desc string) ParamSpec {
	return ParamSpec{Name: name, Type: typ, Description: desc}
}

// req is a required action-specific parameter.
func req(name, typ, desc string) ParamSpec {
	return ParamSpec{Name: name, Type: typ, Required: true, Description: desc}
}

// windowed is the parameter set of a read action scoped by time, service and
// environment, followed by any extra parameters.
func windowed(extra ...ParamSpec) []ParamSpec {
	return append([]ParamSpec{opt("since"), opt("service"), opt("environment")}, extra...)
}

// actionParams lists, per tool and action, the parameters the handler reads.
// An action with no parameters maps to nil; every advertised action must have
// an entry (TestActionParams_CoverEveryAction enforces it).
var actionParams = map[string]map[string][]ParamSpec{
	"overview": {
		"status":      {opt("environment")},
		"triage":      {opt("environment")},
		"catchup":     {opt("environment"), arg("peek", "boolean", "Read without advancing your catch-up cursor")},
		"diagnose":    windowed(),
		"timeline":    {req("start", "string", "RFC3339 start"), req("end", "string", "RFC3339 end"), opt("service"), opt("environment")},
		"investigate": {must("service"), opt("since"), opt("environment")},
		"changes":     windowed(),
		"settings":    nil,
		"notes": {
			arg("entity_type", "string", "query, endpoint, service, healthcheck or error; with entity_id and note it saves a note"),
			arg("entity_id", "string", "What the note is about"),
			arg("note", "string", "Note text to save; omit to list notes"),
		},
		"delete_note": {req("entity_type", "string", "Entity type of the note"), req("entity_id", "string", "Entity ID of the note")},
	},
	"users": {
		"timeline": {
			opt("user_id"), arg("tenant_id", "string", "Tenant/account ID; user_id or tenant_id is required"),
			opt("since"), opt("service"), opt("level"), opt("limit"), opt("environment"),
		},
		"errors": {must("user_id"), opt("since"), opt("limit"), opt("environment")},
		"impact": {must("fingerprint"), opt("limit"), opt("environment")},
	},
	"logs": {
		"search": windowed(
			opt("query"), opt("level"), opt("limit"), opt("trace_id"),
			arg("offset", "integer", "Skip this many results (pagination)"),
			arg("request_id", "string", "Request ID"),
			arg("error_fingerprint", "string", "Error fingerprint on the log line"),
			arg("exception_class", "string", "Exception class"),
			arg("event_type", "string", "Event type, e.g. http.request"),
			arg("source_file", "string", "Source file"),
			arg("commit_hash", "string", "Commit hash"),
			arg("sort", "string", "asc or desc (default desc)"),
			arg("fields", "string", "Comma-separated fields to return"),
			arg("metadata_filter", "object", "Exact-match metadata key/values"),
		),
		"context": {
			req("log_id", "integer", "Log entry ID"),
			arg("before", "integer", "Lines before"), arg("after", "integer", "Lines after"),
			arg("same_service", "boolean", "Only lines from the same service"),
		},
		"attributes": windowed(req("field", "string", "Field whose distinct values to list, e.g. service, user_id, path")),
		"stats": windowed(
			opt("level"),
			arg("group_by", "string", "level, service or pattern (default level)"),
			arg("bucket_interval", "string", "Histogram bucket, e.g. 5m"),
		),
		"summary": windowed(arg("commit_hash", "string", "Commit hash")),
		"performance": windowed(
			opt("limit"),
			arg("path", "string", "Request path"), arg("controller", "string", "Controller/handler"),
			arg("sort_by", "string", "duration_ms (default), sql_count, ..."),
			arg("min_duration_ms", "number", "Slowest-request threshold"),
			arg("min_sql_count", "integer", "Minimum SQL queries per request"),
			arg("n_plus_one_only", "boolean", "Only requests with N+1 queries"),
		),
		"trace": {must("trace_id"), opt("since"), opt("environment"), arg("include_context", "boolean", "Include surrounding logs")},
		"compare": {
			req("metric", "string", "errors or log_volume"), opt("service"), opt("environment"),
			arg("current_period", "string", "last_1h (default), last_6h, last_24h, today"),
			arg("baseline_period", "string", "previous (default), yesterday_same_time, last_week_same_time"),
		},
	},
	"errors": {
		"list": windowed(
			opt("limit"),
			arg("status", "string", "unresolved, resolved or ignored"),
			arg("sort_by", "string", "Sort order, e.g. last_seen_at, occurrence_count"),
		),
		"detail":      {must("fingerprint"), opt("environment")},
		"investigate": {arg("log_id", "integer", "Log entry ID; log_id or trace_id is required"), opt("trace_id")},
		"impact":      {must("fingerprint"), opt("limit"), opt("environment")},
		"user_errors": {must("user_id"), opt("since"), opt("environment")},
		"ranking": windowed(
			opt("limit"),
			arg("status", "string", "unresolved, resolved or ignored"),
			arg("sort_by", "string", "Ranking order"),
		),
		"resolve": {must("fingerprint"), req("reason", "string", "Why, e.g. 'Fixed in PR #42'"), opt("environment")},
		"ignore":  {must("fingerprint"), req("reason", "string", "Why it is noise"), opt("environment")},
		"reopen":  {must("fingerprint"), req("reason", "string", "Why it is back"), opt("environment")},
		"new":     windowed(),
	},
	"database": {
		"queries": {
			arg("order_by", "string", "calls, total_exec_time (default) or mean_exec_time"),
			opt("limit"), arg("filter", "string", "Substring the query text must contain"),
		},
		"explain": {
			req("query", "string", "SQL statement to explain"),
			arg("analyze", "boolean", "Run EXPLAIN ANALYZE"), arg("format", "string", "text (default) or json"),
		},
		"tables":      {arg("table_name", "string", "One table")},
		"activity":    nil,
		"locks":       {arg("blocking_only", "boolean", "Only blocking chains")},
		"connections": nil,
		"indexes":     {arg("table_name", "string", "One table"), arg("include_suggestions", "boolean", "Suggest missing indexes")},
		"schema":      {arg("schema", "string", "Schema name"), arg("table", "string", "Table name")},
		"storage":     nil,
		"kill_query":  {req("pid", "integer", "Backend PID (from activity)"), arg("force", "boolean", "Terminate instead of cancel")},
		"long_transactions": {
			arg("min_duration_seconds", "number", "Minimum transaction age"),
		},
	},
	"watches": {
		"status": {opt("service"), opt("environment"), arg("status", "string", "active, triggered or expired"), arg("session_id", "string", "Watches created in this session")},
		"create": {
			arg("conditions", "object", "Condition tree (grammar in notes); or use metric/operator/threshold"),
			arg("metric", "string", "Simple form: metric to watch"),
			arg("operator", "string", "Simple form: gt, gte, lt, lte, eq, neq"),
			arg("threshold", "number", "Simple form: value to compare against"),
			opt("service"), opt("environment"),
			arg("endpoint", "string", "Endpoint to scope to"),
			arg("commit_hash", "string", "Commit to watch after a deploy"),
			arg("duration", "string", "How long the watch lives, e.g. 2h"),
			arg("urgency", "string", "low, normal, high or critical"),
			arg("check_interval", "string", "How often to evaluate, e.g. 1m"),
			arg("min_consecutive", "integer", "Breaches in a row before alerting"),
			arg("session_id", "string", "Tag the watch with your session"),
		},
		"delete":      {req("watch_id", "string", "Watch ID")},
		"alerts":      {opt("service"), opt("environment")},
		"dismiss":     {req("alert_id", "string", "Alert ID"), arg("reason", "string", "Why")},
		"acknowledge": {req("alert_id", "string", "Alert ID")},
		"investigate": {arg("alert_id", "string", "Alert ID"), opt("service"), opt("environment"), arg("window", "string", "Window around the alert (default 1h)")},
	},
	"code": {
		"risk":    {req("files", "array", "File paths to score"), opt("service")},
		"fragile": {opt("service"), opt("limit")},
	},
	"healthchecks": {
		"list":   {opt("environment")},
		"uptime": {arg("hours", "number", "Window in hours (default 24, max 720)")},
		"create": {
			req("name", "string", "Display name"), req("url", "string", "URL to probe"), opt("environment"),
			arg("method", "string", "HTTP method (default GET)"),
			arg("expected_status", "integer", "Expected status code"),
			arg("interval_secs", "integer", "Probe interval"), arg("timeout_secs", "integer", "Probe timeout"),
		},
		"delete": {req("id", "string", "Health check ID")},
	},
	"connectors": {
		"list": {arg("type", "string", "Filter by connector type")},
		"get":  {req("connector_id", "string", "Connector ID")},
		"create": {
			req("name", "string", "Display name"),
			req("connector_type", "string", "database, mysql, redis, turso or logs"),
			arg("connection_string", "string", "DSN (required for database connectors)"),
			arg("auth_token", "string", "Auth token (turso)"), opt("environment"),
		},
		"test":   {req("connector_id", "string", "Connector ID")},
		"update": {req("connector_id", "string", "Connector ID"), arg("name", "string", "New name"), arg("connection_string", "string", "New DSN")},
		"delete": {req("connector_id", "string", "Connector ID")},
	},
	"servers": {
		"list": nil,
		"query": {
			req("server_id", "string", "Server UUID"), arg("metric_name", "string", "e.g. cpu.usage_percent"),
			arg("start", "string", "RFC3339 start"), arg("end", "string", "RFC3339 end"), opt("limit"),
		},
		"health": {req("server_id", "string", "Server UUID")},
	},
	"setup": {
		"status":   nil,
		"detect":   {arg("files", "string", "Comma-separated project files, e.g. Gemfile,package.json")},
		"guide":    {req("framework", "string", "rails, node, express, nextjs, django, fastapi, python or go")},
		"db_guide": {req("database", "string", "postgres, mysql or redis")},
		"verify":   nil,
	},
	"deep_capture": {
		"request_capture": {req("log_id", "integer", "Log entry ID")},
		"sql_captures":    {req("log_id", "integer", "Log entry ID")},
		"http_captures":   {req("log_id", "integer", "Log entry ID")},
		"file_captures":   {req("log_id", "integer", "Log entry ID")},
		"email_captures":  {arg("log_id", "integer", "Log entry ID; or pass since for a window"), opt("since"), opt("environment")},
		"audit_trail":     {req("record_type", "string", "Record type, e.g. Order"), req("record_id", "string", "Record ID")},
		"search_audit": {
			arg("actor_id", "string", "Who acted"), arg("audit_action", "string", "Audit action"),
			opt("since"), opt("environment"),
		},
		"search_sql": {
			opt("fingerprint"), arg("table_name", "string", "Table name"),
			arg("min_duration_ms", "number", "Slow-query threshold"), opt("since"), opt("limit"), opt("environment"),
		},
		"get_pii_config":    nil,
		"update_pii_config": {req("config", "object", "PII scrubbing config")},
		"get_retention":     nil,
		"update_retention":  {req("config", "object", "Retention policy")},
	},
	"admin": {
		"settings": nil,
		"activity": nil,
		"notifications": {
			arg("provider", "string", "telegram or slack; omit to list channels"),
			arg("bot_token", "string", "Telegram bot token (configures the channel)"),
			arg("chat_id", "string", "Telegram chat ID (configures the channel)"),
			arg("webhook_url", "string", "Slack incoming webhook URL (configures the channel)"),
			arg("enabled", "boolean", "Enable or disable the channel"),
			arg("test", "boolean", "Send a test message"),
		},
		"update_retention": {req("retention_days", "integer", "Days to keep logs")},
		"users":            nil,
		"update_role":      {req("user_id", "string", "OpenTrace user ID (from users)"), req("role", "string", "admin or member")},
		"toggle_active":    {req("user_id", "string", "OpenTrace user ID (from users)"), req("is_active", "boolean", "Enable or disable")},
		"delete_user":      {req("user_id", "string", "OpenTrace user ID (from users)")},
		"audit":            {opt("limit")},
	},
}

// watchConditionGrammar documents the condition tree watches create accepts.
const watchConditionGrammar = `conditions is a JSON tree of conditions:
- threshold: {"type":"threshold","metric":"error_rate","op":"gt","value":0.05,"service":"api"}
- relative: {"type":"relative","metric":"error_rate","op":"gt","baseline_multiple":2.0} (vs the baseline)
- delta: {"type":"delta","metric":"error_rate","op":"gt","change_pct":50,"compare_window":"1h"} (rate of change)
- count: {"type":"count","field":"error_fingerprint","distinct":true,"op":"gt","value":10,"window":"1h"} (distinct values)
Combine with {"all":[...]} (AND), {"any":[...]} (OR) and {"not":condition}.
Metrics: error_rate, response_time, p95_response, log_count, error_count, heartbeat, sql_count, cache_hit_rate.
Operators: gt, gte, lt, lte, eq, neq.
Simple form: metric="error_rate" operator="gt" threshold=0.05 service="api".`

// actionNotes is per-action guidance describe returns next to the parameter
// list, for grammar too long for a parameter description.
var actionNotes = map[string]map[string]string{
	"watches": {"create": watchConditionGrammar},
}

// notesFor returns the notes for the given actions of tool, keyed by action.
func notesFor(tool string, actions []string) map[string]string {
	notes := map[string]string{}
	for _, a := range actions {
		if n := actionNotes[tool][a]; n != "" {
			notes[a] = n
		}
	}
	return notes
}

// paramsFor returns the documented parameters of tool/action, and whether the
// table documents that action at all.
func paramsFor(tool, action string) ([]ParamSpec, bool) {
	actions, ok := actionParams[tool]
	if !ok {
		return nil, false
	}
	specs, ok := actions[action]
	return specs, ok
}

// isShared reports whether spec is a shared parameter used unmodified, so its
// description can be printed once per describe response instead of per action.
func isShared(spec ParamSpec) bool {
	for _, p := range sharedParams {
		if p.Name == spec.Name && p.Description == spec.Description {
			return true
		}
	}
	return false
}

// compactParamDoc renders a parameter as one short string: its type, whether
// it is required, and — for non-shared parameters — its description.
func compactParamDoc(spec ParamSpec) string {
	doc := spec.Type
	if spec.Required {
		doc += ", required"
	}
	if !isShared(spec) && spec.Description != "" {
		doc += ": " + spec.Description
	}
	return doc
}

// describeActionParams builds describe's per-action parameter documentation
// for the given actions. In compact form each action maps parameter names to
// one-line docs and shared parameters are described once in the returned
// shared map; in full form each action lists complete ParamSpec objects.
func describeActionParams(tool string, actions []string, full bool) (perAction map[string]any, shared map[string]string) {
	perAction = make(map[string]any, len(actions))
	shared = make(map[string]string)
	for _, action := range actions {
		specs, ok := paramsFor(tool, action)
		if !ok {
			continue
		}
		if full {
			perAction[action] = append([]ParamSpec{}, specs...)
			continue
		}
		docs := make(map[string]string, len(specs))
		for _, spec := range specs {
			docs[spec.Name] = compactParamDoc(spec)
			if isShared(spec) {
				shared[spec.Name] = spec.Description
			}
		}
		perAction[action] = docs
	}
	return perAction, shared
}

// sharedParamProperties returns the typed gateway input-schema properties for
// the shared parameters.
func sharedParamProperties() map[string]SchemaProperty {
	props := make(map[string]SchemaProperty, len(sharedParams))
	for _, p := range sharedParams {
		props[p.Name] = SchemaProperty{Type: p.Type, Description: p.Description}
	}
	return props
}

// mergeSharedParams copies typed top-level shared parameters into params.
// A value already present in params wins: it is the more specific spelling
// and what every existing caller sends.
func mergeSharedParams(args, params map[string]any) {
	for _, p := range sharedParams {
		v, ok := args[p.Name]
		if !ok || v == nil {
			continue
		}
		if _, exists := params[p.Name]; exists {
			continue
		}
		params[p.Name] = v
	}
}

// sharedParamNames lists the shared parameter names, for tool descriptions.
func sharedParamNames() string {
	names := make([]string, 0, len(sharedParams))
	for _, p := range sharedParams {
		names = append(names, p.Name)
	}
	return strings.Join(names, ", ")
}
