package engine

import (
	"strconv"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// entrySparseStrings/entrySparseInts map a sparse column to its field offset in
// chunk.Entry. They are package-level tables rather than map literals built
// inside readEntryFromChunk: that function runs once per matching row, so the
// literals allocated two maps and hashed 36 strings for every row scanned —
// the single largest allocation source in every whole-range query.
var entrySparseStrings = [...]struct {
	col string
	get func(*chunk.Entry) *string
}{
	{"version", func(e *chunk.Entry) *string { return &e.Version }},
	{"host", func(e *chunk.Entry) *string { return &e.Host }},
	{"event_type", func(e *chunk.Entry) *string { return &e.EventType }},
	{"trace_id", func(e *chunk.Entry) *string { return &e.TraceID }},
	{"span_id", func(e *chunk.Entry) *string { return &e.SpanID }},
	{"parent_span_id", func(e *chunk.Entry) *string { return &e.ParentSpanID }},
	{"request_id", func(e *chunk.Entry) *string { return &e.RequestID }},
	{"user_id", func(e *chunk.Entry) *string { return &e.UserID }},
	{"tenant_id", func(e *chunk.Entry) *string { return &e.TenantID }},
	{"session_id", func(e *chunk.Entry) *string { return &e.SessionID }},
	{"method", func(e *chunk.Entry) *string { return &e.Method }},
	{"path", func(e *chunk.Entry) *string { return &e.Path }},
	{"route", func(e *chunk.Entry) *string { return &e.Route }},
	{"handler", func(e *chunk.Entry) *string { return &e.Handler }},
	{"error_class", func(e *chunk.Entry) *string { return &e.ErrorClass }},
	{"error_message", func(e *chunk.Entry) *string { return &e.ErrorMessage }},
	{"source_file", func(e *chunk.Entry) *string { return &e.SourceFile }},
	{"error_fingerprint", func(e *chunk.Entry) *string { return &e.ErrorFingerprint }},
	{"job_class", func(e *chunk.Entry) *string { return &e.JobClass }},
	{"job_queue", func(e *chunk.Entry) *string { return &e.JobQueue }},
	{"job_id", func(e *chunk.Entry) *string { return &e.JobID }},
}

var entrySparseInts = [...]struct {
	col string
	get func(*chunk.Entry) *int
}{
	{"duration_ms", func(e *chunk.Entry) *int { return &e.DurationMs }},
	{"db_ms", func(e *chunk.Entry) *int { return &e.DbMs }},
	{"db_count", func(e *chunk.Entry) *int { return &e.DbCount }},
	{"cache_ms", func(e *chunk.Entry) *int { return &e.CacheMs }},
	{"cache_hits", func(e *chunk.Entry) *int { return &e.CacheHits }},
	{"cache_misses", func(e *chunk.Entry) *int { return &e.CacheMisses }},
	{"ext_ms", func(e *chunk.Entry) *int { return &e.ExtMs }},
	{"ext_count", func(e *chunk.Entry) *int { return &e.ExtCount }},
	{"render_ms", func(e *chunk.Entry) *int { return &e.RenderMs }},
	{"alloc_count", func(e *chunk.Entry) *int { return &e.AllocCount }},
	{"mem_delta_mb", func(e *chunk.Entry) *int { return &e.MemDeltaMb }},
	{"slow_queries", func(e *chunk.Entry) *int { return &e.SlowQueries }},
	{"dup_queries", func(e *chunk.Entry) *int { return &e.DupQueries }},
	{"source_line", func(e *chunk.Entry) *int { return &e.SourceLine }},
	{"queue_ms", func(e *chunk.Entry) *int { return &e.QueueMs }},
}

// readEntryFromChunk reads all columns for a single row and assembles an Entry.
// Any read error (other than an absent column) aborts and is returned, so a
// corrupt chunk can never masquerade as an entry full of empty fields.
func readEntryFromChunk(cols *chunkColumns, row int) (*chunk.Entry, error) {
	e := &chunk.Entry{}
	if err := fillEntryFromChunk(cols, row, e); err != nil {
		return nil, err
	}
	return e, nil
}

// fillEntryFromChunk is readEntryFromChunk writing into an existing Entry.
// chunk.Entry is 600 bytes, and the scan loop used to allocate one per row and
// then copy it into the result slice; filling the slice element in place drops
// both the allocation and the copy.
func fillEntryFromChunk(cols *chunkColumns, row int, e *chunk.Entry) error {
	return fillEntryFromChunkProjected(cols, row, e, true)
}

func fillEntryFromChunkProjected(cols *chunkColumns, row int, e *chunk.Entry, includeBody bool) error {
	*e = chunk.Entry{}
	c := &chunkRow{c: cols, row: row}

	c.i64("id", cols.deltaInt64, &e.ID)
	c.i64("ts", cols.zstdInt64, &e.Ts)
	c.i64("received_at", cols.deltaInt64, &e.ReceivedAt)
	c.str("level", cols.dictBitpack, &e.Level)
	c.str("service", cols.dictZstd, &e.Service)
	c.str("env", cols.dictZstd, &e.Env)
	c.str("message", cols.zstdBlockStrings, &e.Message)
	// kind is a dict column (schema.go) and must be read with the dict reader.
	// It was listed among the sparse-string columns, so the dict bytes were
	// parsed with the wrong decoder and Kind came back empty from every chunk.
	c.str("kind", cols.dictZstd, &e.Kind)

	for _, f := range entrySparseStrings {
		c.str(f.col, cols.sparseStrings, f.get(e))
	}

	// Status (stored as sparse dict string, needs int conversion)
	var status string
	c.str("status", cols.sparseStrings, &status)
	if status != "" {
		if v, err := strconv.Atoi(status); err == nil {
			e.Status = v
		}
	}

	for _, f := range entrySparseInts {
		c.sparseInt(f.col, f.get(e))
	}

	c.sparseBool("n_plus_one", &e.NPlusOne)

	if includeBody {
		var body []byte
		c.sparseBytes("body", &body)
		if body != nil {
			e.Body = body
		}
	}

	return c.err
}
