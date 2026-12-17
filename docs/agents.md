# Using OpenTrace from a coding agent

`curl -s https://your-server/connect | bash` wires OpenTrace into your project
as an MCP server. The agent also needs to know *when* to reach for it. Paste
the snippet below into your project's `AGENTS.md`, `CLAUDE.md` or
`.cursor/rules` file and adjust the service names.

## Snippet

```markdown
## Production data: OpenTrace

This project ships its logs, errors and request traces to OpenTrace. Check it
before guessing about production behaviour, and after deploying a change.

- Use the `opentrace_read` MCP tool for every lookup. It is read-only and needs
  no approval. Use `opentrace` (same arguments) only to change state: resolve or
  ignore an error, create a watch.
- Call shape: `tool=<name> action=<action>`. The common filters (`since`,
  `service`, `environment`, `query`, `level`, `limit`, `fingerprint`,
  `user_id`, `trace_id`) are top-level arguments; anything else goes in
  `params={...}`. `since` takes "1h", "24h", "7d" or "last_deploy".
  `tool="discover"` lists tools, `tool="describe" action="<tool>"` documents
  parameters.
- Where to start:
  - something is broken → `overview` / `diagnose`
  - what needs attention → `overview` / `triage`
  - what happened while I was away → `overview` / `catchup`
  - a customer reports a problem → `users` / `timeline` with `user_id`
  - an error → `errors` / `list`, then `errors` / `investigate`
  - logs → `logs` / `search` with `query`, `service`, `level`
  - before editing a risky file → `code` / `risk` with `files`
- Follow the `suggested_tools` in each response; their arguments are already
  filled in.
- Responses are compact by default. Pass `detail="brief"` to cut every
  top-level list to three items (a `<list>_total` field keeps the real count),
  and `detail="full"` only when you need every field. `quiet=true` drops
  `suggested_tools` and `investigation_context`.

If the MCP tools are unavailable, the `opentrace` CLI returns the same data as
JSON (it reads `.opentrace.yml`, or `OPENTRACE_ENDPOINT` / `OPENTRACE_API_KEY`):

- `opentrace status --json` — health and last-hour volume (exit 1 if unhealthy)
- `opentrace errors --json [--since 24h] [--service S] [--env E] [--limit N]`
- `opentrace logs --json --since 1h [--level error] [--service S] [--env E]`
  — one JSON object per line
```

## Why both

MCP tools give the agent structured follow-ups (`suggested_tools`) and the full
tool set — database introspection, watches, code risk. The CLI covers the
common lookups with no tool schema in the agent's context at all, and works in
any agent that can run a shell command, including ones without MCP support.

## CLI setup

The CLI is the same `opentrace` binary as the server. Point it at your server
once per project:

```yaml
# .opentrace.yml — keep it out of git; the key grants read access
endpoint: https://trace.example.com
api_key: <OPENTRACE_API_KEY from the server>
```

Command-line `--endpoint` and `--api-key` override the file; environment
variables override it too. `--json` never changes what is fetched, only the
output format, and default (human) output is unchanged.
