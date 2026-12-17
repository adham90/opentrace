# OpenTrace for Go

Ship logs, request timings, SQL queries, outbound calls and panics from a Go
service to your OpenTrace server, so your coding agent can see what happened in
production. Standard library only; nothing here can block or crash your app.

```sh
go get github.com/adham90/opentrace/sdk/go
```

## Setup

```go
import "github.com/adham90/opentrace/sdk/go/opentrace"

func main() {
	ot := opentrace.New(opentrace.Config{Service: "api"})
	defer ot.Close()
	slog.SetDefault(ot.Logger()) // logs still print locally, and ship

	mux := http.NewServeMux()
	// ... your routes ...
	http.ListenAndServe(":8080", ot.Middleware(mux))
}
```

Set two environment variables on every instance:

```sh
OPENTRACE_URL=https://trace.example.com
OPENTRACE_API_KEY=...
```

Without `OPENTRACE_URL` the client does nothing, so local development needs no
server. Optional: `OPENTRACE_SERVICE`, `OPENTRACE_ENV` (defaults to production
on the server), `OPENTRACE_VERSION` (defaults to the git commit the binary was
built from).

Running several web servers is fine: point them all at the same OpenTrace
server. Every entry carries its host name.

## What gets recorded

| Source | How | What the agent sees |
| --- | --- | --- |
| Every HTTP request | `ot.Middleware(mux)` | method, route pattern, status, duration, user, request and trace ids |
| Panics | `ot.Middleware` | 500 response, error class and message, file and line, full stack |
| Log lines | `slog` with `ot.Logger()` or `ot.Handler(yours)` | level, message, attributes; errors get class and source location |
| SQL queries | `opentrace.OpenDB(driver, dsn)` instead of `sql.Open` | each query (literals stripped), duration, table, N+1 detection |
| Outbound HTTP | `&http.Client{Transport: ot.Transport(nil)}` | method, host, status, duration, vendor; trace header propagated |
| Background jobs | `ctx, done := ot.StartJob(ctx, "Name", id)` | duration, outcome, queries and calls made by the job |

Log lines, queries and outbound calls are tied to the request they happened in
when you pass the request context: `slog.InfoContext(r.Context(), ...)`,
`db.QueryContext(r.Context(), ...)`, `http.NewRequestWithContext(r.Context(), ...)`.

### Who is the user?

```go
opentrace.SetUser(r.Context(), user.ID)     // opaque id, not an email
opentrace.SetTenant(r.Context(), account.ID)
```

### Other routers

The route pattern is read from `net/http`'s ServeMux. With chi, gin or echo,
set it from a middleware after routing:

```go
opentrace.SetRoute(r.Context(), chi.RouteContext(r.Context()).RoutePattern())
```

### Other database libraries

Call `opentrace.RecordQuery(ctx, sql, duration, err)` from your library's hook,
for example a pgx `QueryTracer` or a GORM callback.

## Behaviour under load

Entries go into an in-memory buffer (10,000 by default) and are sent from one
goroutine in gzip-compressed batches of up to 500, at least once a second.
Failed sends are retried twice with the same batch id, so the server drops
duplicates. When the buffer is full, new entries are dropped and counted
(`ot.Dropped()`) rather than slowing your requests down. `ot.Close()` flushes
for up to five seconds on shutdown.
