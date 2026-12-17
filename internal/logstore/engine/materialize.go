package engine

import (
	"fmt"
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

// projectRows materializes the given rows of a chunk — late materialization.
//
// Filters and the per-chunk top-N already ran against the filter columns only,
// so by the time a row is built the caller knows it is part of the answer.
// Building it used to go through the whole-column decoders: every one of ~45
// columns was decoded for every row in the chunk, cached or not, to fill fifty
// entries. A 50-row search over a sealed 120k-row hour allocated ~118MB that
// way. Here a column already decoded in full — by this scan's filters or by an
// earlier query, through the shared column cache — is read from that decoding;
// any other column is decoded for exactly these rows and not cached, since a
// handful of rows is not worth pinning a whole column for.
//
// rows must be sorted ascending and unique. Any read failure other than an
// absent column (a chunk written before that column existed, which reads as
// zero values) fails the whole call, so a corrupt chunk can never masquerade as
// entries full of empty fields.
func projectRows(c *chunkColumns, rows []int, includeBody bool) ([]chunk.Entry, error) {
	p := &rowProjector{c: c, rows: rows, entries: make([]chunk.Entry, len(rows))}
	r := c.r
	p.ints("id", r.ReadDeltaInt64At, func(e *chunk.Entry) *int64 { return &e.ID })
	p.ints("ts", r.ReadZstdInt64At, func(e *chunk.Entry) *int64 { return &e.Ts })
	p.ints("received_at", r.ReadDeltaInt64At, func(e *chunk.Entry) *int64 { return &e.ReceivedAt })
	p.strs("level", r.ReadDictBitpackAt, func(e *chunk.Entry) *string { return &e.Level })
	p.strs("service", r.ReadDictZstdAt, func(e *chunk.Entry) *string { return &e.Service })
	p.strs("env", r.ReadDictZstdAt, func(e *chunk.Entry) *string { return &e.Env })
	p.strs("message", r.ReadZstdBlockStringsAt, func(e *chunk.Entry) *string { return &e.Message })
	// kind is a dict column (schema.go) and must be read with the dict reader.
	p.strs("kind", r.ReadDictZstdAt, func(e *chunk.Entry) *string { return &e.Kind })
	for _, f := range entrySparseStrings {
		p.strs(f.col, r.ReadSparseStringsAt, f.get)
	}
	p.status()
	for _, f := range entrySparseInts {
		p.sparseInts(f.col, f.get)
	}
	p.nPlusOne()
	if includeBody {
		p.body()
	}
	if p.err != nil {
		return nil, p.err
	}
	return p.entries, nil
}

// rowProjector fills a page of entries one column at a time, keeping the first
// error.
type rowProjector struct {
	c       *chunkColumns
	rows    []int
	entries []chunk.Entry
	err     error
}

// projectColumn returns name's values at rows: picked out of a full decoding
// when this scan or the shared cache already holds one, otherwise decoded for
// just those rows. Values from a full decoding are shared with the cache and
// must not be written through.
func projectColumn[T any](c *chunkColumns, memo map[string][]T, name string, rows []int, at func(string, []int) ([]T, error)) ([]T, error) {
	if full, ok, err := fullColumn(c, memo, name); err != nil {
		return nil, err
	} else if ok {
		return pickRows(full, rows), nil
	}
	return at(name, rows)
}

// fullColumn reports a full decoding of name already held by this scan or by
// the shared cache, without decoding anything.
func fullColumn[T any](c *chunkColumns, memo map[string][]T, name string) ([]T, bool, error) {
	if err, ok := c.errs[name]; ok {
		return nil, false, err
	}
	if v, ok := memo[name]; ok {
		return v, true, nil
	}
	if c.shared == nil || c.path == "" {
		return nil, false, nil
	}
	if v, ok := c.shared.get(columnKey{chunkPath: c.path, column: name}); ok {
		if typed, ok := v.([]T); ok {
			return typed, true, nil
		}
	}
	return nil, false, nil
}

// pickRows returns full's values at rows; a row past the end reads as zero.
func pickRows[T any](full []T, rows []int) []T {
	out := make([]T, len(rows))
	for k, row := range rows {
		if row >= 0 && row < len(full) {
			out[k] = full[row]
		}
	}
	return out
}

func (p *rowProjector) fail(name string, err error) {
	if p.err == nil {
		p.err = fmt.Errorf("read column %q: %w", name, err)
	}
}

func (p *rowProjector) ints(name string, at func(string, []int) ([]int64, error), dst func(*chunk.Entry) *int64) {
	if p.err != nil {
		return
	}
	vals, err := projectColumn(p.c, p.c.ints, name, p.rows, at)
	if err != nil {
		p.fail(name, err)
		return
	}
	for k := range p.entries {
		*dst(&p.entries[k]) = vals[k]
	}
}

func (p *rowProjector) strs(name string, at func(string, []int) ([]string, error), dst func(*chunk.Entry) *string) {
	if p.err != nil {
		return
	}
	vals, err := projectColumn(p.c, p.c.strs, name, p.rows, at)
	if err != nil {
		p.fail(name, err)
		return
	}
	for k := range p.entries {
		*dst(&p.entries[k]) = vals[k]
	}
}

// status is stored as a sparse dict string and converted to an int.
func (p *rowProjector) status() {
	var raw []string
	p.strsInto("status", &raw)
	for k, v := range raw {
		if v == "" {
			continue
		}
		if n, err := strconv.Atoi(v); err == nil {
			p.entries[k].Status = n
		}
	}
}

func (p *rowProjector) strsInto(name string, out *[]string) {
	if p.err != nil {
		return
	}
	vals, err := projectColumn(p.c, p.c.strs, name, p.rows, p.c.r.ReadSparseStringsAt)
	if err != nil {
		p.fail(name, err)
		return
	}
	*out = vals
}

// sparseInts reads a nullable int64 column into an int field.
func (p *rowProjector) sparseInts(name string, dst func(*chunk.Entry) *int) {
	if p.err != nil {
		return
	}
	full, ok, err := fullColumn(p.c, p.c.optInts, name)
	if err != nil {
		p.fail(name, err)
		return
	}
	if ok {
		for k, v := range pickRows(full, p.rows) {
			if v != nil {
				*dst(&p.entries[k]) = int(*v)
			}
		}
		return
	}
	got, err := p.c.r.ReadSparseInt64At(name, p.rows)
	if err != nil {
		p.fail(name, err)
		return
	}
	for k, present := range got.Present {
		if present {
			*dst(&p.entries[k]) = int(got.Values[k])
		}
	}
}

// nPlusOne copies each value rather than storing the column's pointer: a full
// decoding is shared across queries through the column cache, so handing its
// pointer out in an Entry would let a caller mutating the field rewrite the
// chunk's value for everyone else.
func (p *rowProjector) nPlusOne() {
	if p.err != nil {
		return
	}
	vals, err := projectColumn(p.c, p.c.bools, "n_plus_one", p.rows, p.c.r.ReadSparseBoolAt)
	if err != nil {
		p.fail("n_plus_one", err)
		return
	}
	for k, v := range vals {
		if v != nil {
			b := *v
			p.entries[k].NPlusOne = &b
		}
	}
}

// body copies each blob for the same reason: Entry.Body is handed to callers,
// and aliasing a cached column would let a caller's write corrupt the chunk for
// every later reader. Row-selective decodes already return copies.
func (p *rowProjector) body() {
	if p.err != nil {
		return
	}
	full, ok, err := fullColumn(p.c, p.c.blobs, "body")
	if err != nil {
		p.fail("body", err)
		return
	}
	if ok {
		for k, v := range pickRows(full, p.rows) {
			if v != nil {
				p.entries[k].Body = append([]byte(nil), v...)
			}
		}
		return
	}
	vals, err := p.c.r.ReadSparseBytesAt("body", p.rows)
	if err != nil {
		p.fail("body", err)
		return
	}
	for k, v := range vals {
		if v != nil {
			p.entries[k].Body = v
		}
	}
}
