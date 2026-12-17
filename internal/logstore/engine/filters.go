package engine

import (
	"fmt"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// applyColumnFilters narrows a row set using the column-indexed predicates and
// the time range, without materializing any entry.
func applyColumnFilters(c *chunkColumns, params SearchParams, rows []int) ([]int, error) {
	dictFilters := []struct{ col, value string }{
		{"level", params.Level},
		{"service", params.Service},
		{"env", params.Env},
	}
	var err error
	for _, f := range dictFilters {
		if rows, err = filterByColumn(c, f.col, f.value, rows); err != nil {
			return nil, err
		}
	}

	sparseFilters := []struct{ col, value string }{
		{"trace_id", params.TraceID},
		{"request_id", params.RequestID},
		{"user_id", params.UserID},
		{"event_type", params.EventType},
		{"error_class", params.ErrorClass},
		{"error_fingerprint", params.ErrorFingerprint},
	}
	for _, f := range sparseFilters {
		if rows, err = filterBySparseColumn(c, f.col, f.value, rows); err != nil {
			return nil, err
		}
	}

	if params.Start != nil || params.End != nil {
		if rows, err = filterByTimeRange(c, params.Start, params.End, rows); err != nil {
			return nil, err
		}
	}
	return applyScalarColumnFilters(c, params, rows)
}

// applyScalarColumnFilters applies the remaining per-row predicates that can be
// decided from a column, without materializing an entry.
//
// These used to run only after a row had been read, which forced every
// request-shaped query — the slowest-endpoints scan, the performance summary,
// any search filtered by path or handler — to build a 600-byte entry and decode
// ~45 columns for every candidate row, and blocked the top-N narrowing that
// keeps an unfiltered page cheap. Only MetadataFilter and Exclude are left for
// after the read; both need the entry body.
func applyScalarColumnFilters(c *chunkColumns, p SearchParams, rows []int) ([]int, error) {
	strFilters := []struct {
		col   string
		value string
		match func(stored, want string) bool
	}{
		{"tenant_id", p.TenantID, strings.EqualFold},
		{"source_file", p.SourceFile, strings.EqualFold},
		// The commit is stored in the entry's version column (see the adapter's
		// CommitHash <-> Version mapping).
		{"version", p.CommitHash, strings.EqualFold},
		{"method", p.Method, strings.EqualFold},
		{"path", p.Path, containsFold},
		{"handler", p.Handler, handlerMatches},
	}
	for _, f := range strFilters {
		if f.value == "" {
			continue
		}
		if !c.hasColumn(f.col) {
			return nil, nil
		}
		values, err := c.sparseStringsFor(f.col, rows)
		if err != nil {
			return nil, fmt.Errorf("read sparse column %s: %w", f.col, err)
		}
		rows = keepRowsBy(rows, func(k, row int) bool {
			v, ok := values.at(k, row)
			return ok && f.match(v, f.value)
		})
		if len(rows) == 0 {
			return nil, nil
		}
	}

	intFilters := []struct {
		col string
		min int
	}{
		{"duration_ms", p.MinDurationMs},
		{"db_count", p.MinSQLCount},
	}
	if p.PositiveDurationOnly && p.MinDurationMs <= 0 {
		intFilters[0].min = 1
	}
	for _, f := range intFilters {
		if f.min <= 0 {
			continue
		}
		values, err := c.sparseInt64For(f.col, rows)
		if err != nil {
			return nil, fmt.Errorf("read sparse column %s: %w", f.col, err)
		}
		rows = keepRowsBy(rows, func(k, row int) bool {
			v, ok := values.at(k, row)
			return ok && v != nil && *v >= int64(f.min)
		})
		if len(rows) == 0 {
			return nil, nil
		}
	}

	if p.NPlusOneOnly {
		values, err := c.sparseBoolFor("n_plus_one", rows)
		if err != nil {
			return nil, fmt.Errorf("read sparse column n_plus_one: %w", err)
		}
		rows = keepRowsBy(rows, func(k, row int) bool {
			v, ok := values.at(k, row)
			return ok && v != nil && *v
		})
		if len(rows) == 0 {
			return nil, nil
		}
	}

	if p.SinceID > 0 {
		ids, err := c.idsFor(rows)
		if err != nil {
			return nil, fmt.Errorf("read id column: %w", err)
		}
		rows = keepRowsBy(rows, func(k, row int) bool {
			id, ok := ids.at(k, row)
			return ok && id > p.SinceID
		})
		if len(rows) == 0 {
			return nil, nil
		}
	}

	if p.RequestsOnly {
		var err error
		if rows, err = filterRequestRows(c, rows); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// filterRequestRows keeps the rows that describe an HTTP request, mirroring
// isRequestEntry against the columns it reads.
func filterRequestRows(c *chunkColumns, rows []int) ([]int, error) {
	kinds, err := c.dictStringsFor("kind", rows)
	if err != nil {
		return nil, fmt.Errorf("read kind column: %w", err)
	}
	strs := map[string]colValues[string]{}
	for _, col := range []string{"event_type", "method", "path", "handler"} {
		if strs[col], err = c.sparseStringsFor(col, rows); err != nil {
			return nil, fmt.Errorf("read %s column: %w", col, err)
		}
	}
	durations, err := c.sparseInt64For("duration_ms", rows)
	if err != nil {
		return nil, fmt.Errorf("read duration_ms column: %w", err)
	}
	at := func(v colValues[string], k, row int) string {
		s, _ := v.at(k, row)
		return s
	}
	return keepRowsBy(rows, func(k, row int) bool {
		if strings.EqualFold(at(kinds, k, row), "request") || strings.EqualFold(at(strs["event_type"], k, row), "http.request") {
			return true
		}
		if d, _ := durations.at(k, row); d == nil || *d <= 0 {
			return false
		}
		return at(strs["method"], k, row) != "" || at(strs["path"], k, row) != "" || at(strs["handler"], k, row) != ""
	}), nil
}

// containsFold is the case-insensitive substring test the Path filter uses.
func containsFold(stored, want string) bool {
	return strings.Contains(strings.ToLower(stored), strings.ToLower(want))
}

// needsPostReadFilter reports whether matchesParams can still reject a row after
// it is read. The column-indexed filters (level/service/env/trace/request/user/
// event_type/error_class/error_fingerprint) and the time range have already been
// applied to the row set by this point; these are the ones that have not.
func needsPostReadFilter(p SearchParams) bool {
	// Everything else is now decided by applyScalarColumnFilters. These two need
	// the entry body, which only exists once the row is materialized.
	return len(p.MetadataFilter) > 0 || len(p.Exclude) > 0
}

func filterByColumn(c *chunkColumns, colName, value string, rows []int) ([]int, error) {
	if value == "" {
		return rows, nil
	}

	switch getColumnType(colName) {
	case chunk.ColDictBitpack, chunk.ColDictZstd:
	default:
		return rows, nil
	}
	values, err := c.dictStringsFor(colName, rows)
	if err != nil {
		return nil, fmt.Errorf("read column %s: %w", colName, err)
	}

	// For the env column, rows stored with an empty value predate multi-env
	// enforcement and should match any env filter (see matchesParams comment).
	// No other dict-encoded column has this semantics today.
	legacyWildcard := colName == "env"

	filtered := make([]int, 0, len(rows))
	for k, row := range rows {
		v, ok := values.at(k, row)
		if !ok {
			continue
		}
		if legacyWildcard && v == "" {
			filtered = append(filtered, row)
			continue
		}
		if strings.EqualFold(v, value) {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

func filterBySparseColumn(c *chunkColumns, colName, value string, rows []int) ([]int, error) {
	if value == "" {
		return rows, nil
	}

	if !c.hasColumn(colName) {
		return nil, nil // column doesn't exist → no matches
	}

	values, err := c.sparseStringsFor(colName, rows)
	if err != nil {
		return nil, fmt.Errorf("read sparse column %s: %w", colName, err)
	}

	filtered := make([]int, 0, len(rows))
	for k, row := range rows {
		if v, ok := values.at(k, row); ok && strings.EqualFold(v, value) {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

// filterByTimeRange narrows rows to those whose ts falls inside [start, end].
//
// A failed ts read is fatal, not "return everything": silently skipping the
// filter answers a bounded question with out-of-range rows, and the caller
// cannot tell that from a genuine result.
func filterByTimeRange(c *chunkColumns, start, end *time.Time, rows []int) ([]int, error) {
	tsValues, err := c.tsFor(rows)
	if err != nil {
		return nil, fmt.Errorf("read ts column for time filter: %w", err)
	}

	var startMs, endMs int64
	if start != nil {
		startMs = start.UnixMilli()
	}
	if end != nil {
		endMs = end.UnixMilli()
	} else {
		endMs = time.Now().UnixMilli()
	}

	filtered := make([]int, 0, len(rows))
	for k, row := range rows {
		if ts, ok := tsValues.at(k, row); ok && ts >= startMs && ts <= endMs {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

func getColumnType(name string) chunk.ColumnType {
	if idx, ok := chunk.ColumnIndex[name]; ok {
		return chunk.Schema[idx].Type
	}
	return 0
}

// matchesParams checks if an entry matches search parameters (used for WAL scan).
func matchesParams(e *chunk.Entry, p SearchParams) bool {
	if p.Service != "" && !strings.EqualFold(e.Service, p.Service) {
		return false
	}
	if p.Level != "" && !strings.EqualFold(e.Level, p.Level) {
		return false
	}
	// Legacy fallback: treat entries with env="" as matching any env filter.
	// Rows ingested before multi-env enforcement don't carry a scope; the
	// SQL backfill rewrites them in bulk, but chunks on disk aren't
	// rewritten until the admin runs the rebuild-logs tool, so we leak
	// them through for now to preserve visibility.
	if p.Env != "" && e.Env != "" && !strings.EqualFold(e.Env, p.Env) {
		return false
	}
	if p.TraceID != "" && e.TraceID != p.TraceID {
		return false
	}
	if p.RequestID != "" && e.RequestID != p.RequestID {
		return false
	}
	if p.UserID != "" && e.UserID != p.UserID {
		return false
	}
	if p.EventType != "" && !strings.EqualFold(e.EventType, p.EventType) {
		return false
	}
	if p.ErrorClass != "" && !strings.EqualFold(e.ErrorClass, p.ErrorClass) {
		return false
	}
	if p.ErrorFingerprint != "" && e.ErrorFingerprint != p.ErrorFingerprint {
		return false
	}
	if p.TenantID != "" && e.TenantID != p.TenantID {
		return false
	}
	// SourceFile, CommitHash and SinceID reach the engine but had no clause here,
	// so they were accepted and ignored. A dropped filter is worse than an
	// unsupported one: the caller gets a full result set and reads it as the
	// answer to the narrower question it asked.
	if p.SourceFile != "" && !strings.EqualFold(e.SourceFile, p.SourceFile) {
		return false
	}
	// The commit is stored in the columnar entry's Version field (see the
	// adapter's CommitHash <-> Version mapping).
	if p.CommitHash != "" && !strings.EqualFold(e.Version, p.CommitHash) {
		return false
	}
	// Cursor pagination: strictly greater, so a poller that passes back the last
	// id it saw doesn't receive that row again on every tick.
	if p.SinceID > 0 && e.ID <= p.SinceID {
		return false
	}
	if p.Method != "" && !strings.EqualFold(e.Method, p.Method) {
		return false
	}
	if p.Path != "" && !strings.Contains(strings.ToLower(e.Path), strings.ToLower(p.Path)) {
		return false
	}
	if p.RequestsOnly && !isRequestEntry(e) {
		return false
	}
	if p.Handler != "" && !handlerMatches(e.Handler, p.Handler) {
		return false
	}
	if p.MinDurationMs > 0 && e.DurationMs < p.MinDurationMs {
		return false
	}
	if p.PositiveDurationOnly && e.DurationMs <= 0 {
		return false
	}
	if p.MinSQLCount > 0 && e.DbCount < p.MinSQLCount {
		return false
	}
	if p.NPlusOneOnly && (e.NPlusOne == nil || !*e.NPlusOne) {
		return false
	}
	// Full-text uses the same token-AND semantics as the inverted index used for
	// sealed chunks. A raw substring match here made one query return different
	// rows for the live hour than for the sealed hours, and results changed
	// under the caller at the seal boundary.
	if p.Query != "" && !p.messageMatches(e.Message) {
		return false
	}
	if !matchesMetadata(e, p.MetadataFilter) {
		return false
	}
	if !matchesExclude(e, p.Exclude) {
		return false
	}
	if p.Start != nil && e.Ts < p.Start.UnixMilli() {
		return false
	}
	if p.End != nil && e.Ts > p.End.UnixMilli() {
		return false
	}
	return true
}
