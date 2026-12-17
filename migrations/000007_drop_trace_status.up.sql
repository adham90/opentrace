-- trace_status was written once per ingested entry carrying a trace_id and read
-- by nothing: no MCP tool, route or job queried it. It cost more than half of
-- ingest CPU and was the largest table in the metadata database. Traces are
-- served from the log store, which stores trace_id on every entry.
DROP TABLE IF EXISTS trace_status;
