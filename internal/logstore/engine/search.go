package engine

import (
	"container/heap"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/index"
)

// SearchParams defines filters for log search.
type SearchParams struct {
	Query            string // full-text search on message
	Service          string // exact match
	Level            string // exact match
	Env              string // exact match
	TraceID          string // exact match
	RequestID        string // exact match
	UserID           string // exact match
	TenantID         string // exact match
	EventType        string // exact match
	ErrorClass       string // exact match
	ErrorFingerprint string // exact match
	SourceFile       string // exact match
	CommitHash       string // exact match
	Method           string // exact match
	Path             string // substring match
	Handler          string // controller/handler; matches "X" against a stored "X#action" too
	MinDurationMs    int    // minimum duration_ms
	// PositiveDurationOnly keeps only rows that carry a real duration
	// (duration_ms > 0). Callers that render request timings used to drop these
	// rows after the engine had already applied the limit, so a full page could
	// come back short while more qualifying rows existed.
	PositiveDurationOnly bool
	MinSQLCount          int  // minimum db_count
	NPlusOneOnly         bool // only n_plus_one entries
	// RequestsOnly restricts results to HTTP request rows. Matching on the
	// event_type string alone dropped request rows whose SDK sent its own
	// event_type, so identity is taken from kind/event_type/request shape.
	RequestsOnly bool
	// MetadataFilter requires every key to be present in the entry body's
	// metadata object with the given (stringified) value.
	MetadataFilter map[string]string
	// Exclude maps a field name to a comma-separated list of values to reject.
	Exclude map[string]string
	Start   *time.Time // event time range start
	End     *time.Time // event time range end
	SinceID int64      // cursor: only entries with a strictly greater id
	Limit   int
	Offset  int
	SortAsc bool // true = oldest first
	// OmitBody skips the opaque body column when the caller only needs indexed
	// summary fields. Body-dependent filters override it for correctness.
	OmitBody bool

	// queryTokens caches Query's tokens for row-by-row matching (see
	// prepared); nil means "tokenize on use".
	queryTokens []string
}

// prepared returns p with its full-text query tokenized once, so matching it
// against every live row does not re-tokenize the query per row.
func (p SearchParams) prepared() SearchParams {
	if p.Query != "" && p.queryTokens == nil {
		p.queryTokens = index.TokenizeUnique(p.Query)
	}
	return p
}

// messageMatches applies the full-text query to a raw message.
func (p *SearchParams) messageMatches(message string) bool {
	if p.queryTokens != nil {
		return messageMatchesTokens(message, p.queryTokens)
	}
	return messageMatchesQuery(message, p.Query)
}

// SearchResult holds search results.
type SearchResult struct {
	Entries []chunk.Entry
	// Total is the number of matching rows (may be > len(Entries) if limited).
	// When a body-dependent filter (MetadataFilter / Exclude) is in play the
	// scan stops as soon as it has a full page, so Total is a lower bound
	// rather than an exact count — an exact one would mean materializing every
	// matching row of every hour in range, which is what that bound exists to
	// prevent.
	Total int
	// TotalIsEstimate reports that Total is a lower bound: the search stopped
	// before scanning every chunk in range (the page was already final because
	// no remaining chunk could hold a row that sorts ahead of it), or a
	// body-dependent filter stopped a chunk's scan at a full page.
	TotalIsEstimate bool
}

// Search finds log entries matching the given parameters.
func (s *Store) Search(params SearchParams) (*SearchResult, error) {
	if s.querySem != nil {
		s.querySem <- struct{}{}
		defer func() { <-s.querySem }()
	}
	if params.Limit <= 0 {
		params.Limit = 50
	}
	if params.Limit > 500 {
		params.Limit = 500
	}

	// Default time range: last 1 hour
	now := time.Now().UTC()
	if params.Start == nil {
		start := now.Add(-time.Hour)
		params.Start = &start
	}
	if params.End == nil {
		params.End = &now
	}

	// The final page needs at most offset+limit rows, so every source — each
	// sealed chunk and the unsealed WALs — contributes at most that many
	// candidates to one bounded top-N.
	need := params.Offset + params.Limit
	params = params.prepared()
	segs, walPaths := s.queryView(*params.Start, *params.End)

	// Unsealed WALs first (live hour + any seal in progress): they hold the
	// newest rows, so for the usual newest-first query they fill most of the
	// page before any sealed chunk is opened.
	walMatches, total := searchWALsTop(s.walCache, walPaths, params, need)
	top := &entryTopHeap{asc: params.SortAsc, entries: make([]chunk.Entry, 0, need)}
	for i := range walMatches {
		top.offer(walMatches[i], need)
	}

	sealedTotal, estimate := s.searchSealed(s.planChunks(segs, params), params, need, top)
	total += sealedTotal

	page := top.entries
	sortEntriesByTs(page, params.SortAsc)
	if params.Offset >= len(page) {
		page = nil
	} else {
		page = page[params.Offset:]
	}
	if len(page) > params.Limit {
		page = page[:params.Limit]
	}
	return &SearchResult{Entries: page, Total: total, TotalIsEstimate: estimate}, nil
}

// sortEntriesByTs sorts by timestamp (asc/desc per asc), breaking ties by ID so
// results are deterministic across pages (equal-timestamp rows don't reorder).
func sortEntriesByTs(entries []chunk.Entry, asc bool) {
	sort.Slice(entries, func(i, j int) bool {
		return entryComesBefore(&entries[i], &entries[j], asc)
	})
}

func entryComesBefore(a, b *chunk.Entry, asc bool) bool {
	if a.Ts != b.Ts {
		if asc {
			return a.Ts < b.Ts
		}
		return a.Ts > b.Ts
	}
	return a.ID < b.ID
}

// searchSegment returns every row of a sealed segment matching params, at most
// offset+limit per chunk when a limit is set.
func (s *Store) searchSegment(seg *LoadedSegment, params SearchParams) ([]chunk.Entry, error) {
	var allResults []chunk.Entry
	for i := range seg.Meta.Chunks {
		cm := &seg.Meta.Chunks[i]
		if !s.chunkMayMatch(seg, cm, params) {
			continue
		}
		entries, _, _, err := s.searchChunk(seg, cm, params)
		if err != nil {
			return nil, fmt.Errorf("search chunk %d: %w", cm.Index, err)
		}
		allResults = append(allResults, entries...)
	}
	return allResults, nil
}

// openChunkRows opens a chunk, resolves the full-text query through the
// inverted index, and applies every column-indexed filter — everything up to
// the point where a caller decides what to do with the surviving rows.
//
// The returned reader is the caller's to close.
func openChunkRows(cache *columnCache, indexes *index.Cache, chunkPath, idxPath string, params SearchParams) (*chunk.Reader, *chunkColumns, []int, error) {
	// Step 1: If full-text query, use inverted index to get candidate rows
	var candidates map[uint32]bool
	if params.Query != "" {
		idx, err := indexes.Open(idxPath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("open index: %w", err)
		}
		rowIDs, err := idx.Search(params.Query)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("index search: %w", err)
		}
		if len(rowIDs) == 0 {
			return nil, nil, nil, nil // no FTS matches
		}
		candidates = make(map[uint32]bool, len(rowIDs))
		for _, id := range rowIDs {
			candidates[id] = true
		}
	}

	// Step 2: Open chunk and filter by column values
	r, err := chunk.OpenReader(chunkPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open chunk: %w", err)
	}

	// Decode each column at most once for this scan, and reuse decodings of this
	// immutable chunk across queries through the shared cache.
	cols := newCachedChunkColumns(r, cache, chunkPath)

	// Start with all rows (or FTS candidates)
	var matchingRows []int
	if candidates != nil {
		matchingRows = make([]int, 0, len(candidates))
		for row := range candidates {
			matchingRows = append(matchingRows, int(row))
		}
		sort.Ints(matchingRows)
	} else {
		matchingRows = make([]int, r.EntryCount)
		for i := range matchingRows {
			matchingRows[i] = i
		}
	}

	matchingRows, err = applyColumnFilters(cols, params, matchingRows)
	if err != nil {
		r.Close()
		return nil, nil, nil, err
	}
	return r, cols, matchingRows, nil
}

// scanSegment applies params to a sealed segment and hands each chunk's decoded
// columns and surviving row numbers to visit, without materializing any entry.
//
// This is the path for aggregates — counts, histograms, distinct values — which
// need one or two fields per row. Materializing a full entry decodes ~45
// columns and costs a 600-byte struct per row, so a count of a busy hour used
// to allocate tens of megabytes to read a single string column.
//
// params must not carry a filter that only a materialized row can decide
// (needsPostReadFilter); callers that need one must use searchSegment.
func (s *Store) scanSegment(seg *LoadedSegment, params SearchParams, visit func(cols *chunkColumns, rows []int) error) error {
	for i := range seg.Meta.Chunks {
		cm := &seg.Meta.Chunks[i]
		if !s.chunkMayMatch(seg, cm, params) {
			continue
		}
		chunkPath, idxPath := chunkFilePaths(seg, cm)
		r, cols, rows, err := openChunkRows(s.columns, s.indexes, chunkPath, idxPath, params)
		if err != nil {
			return fmt.Errorf("scan chunk %d: %w", cm.Index, err)
		}
		if r == nil {
			continue // no full-text matches in this chunk
		}
		err = visit(cols, rows)
		r.Close()
		if err != nil {
			return fmt.Errorf("scan chunk %d: %w", cm.Index, err)
		}
	}
	return nil
}

// searchChunk returns the rows of one sealed chunk matching params — at most
// offset+limit of them, the first in the caller's sort order, when a limit is
// set — and how many rows matched before that cap. exact is false when a
// post-read filter stopped the scan at a full page, making matched a lower
// bound.
func (s *Store) searchChunk(seg *LoadedSegment, cm *ChunkMeta, params SearchParams) (entries []chunk.Entry, matched int, exact bool, err error) {
	chunkPath, idxPath := chunkFilePaths(seg, cm)
	r, cols, matchingRows, err := openChunkRows(s.columns, s.indexes, chunkPath, idxPath, params)
	if err != nil {
		return nil, 0, false, err
	}
	if r == nil {
		return nil, 0, true, nil // no full-text matches
	}
	defer r.Close()
	s.rememberTsRange(cm, chunkPath, cols)

	if len(matchingRows) == 0 {
		return nil, 0, true, nil
	}
	matched = len(matchingRows)

	// Read full entries for matching rows, then apply the structured filters that
	// aren't column-indexed (method/path/tenant_id/min_duration/n_plus_one). The
	// FTS Query was already resolved via the inverted index above, so clear it.
	filterParams := params
	filterParams.Query = ""

	// Narrow to the rows that can actually survive into the caller's page before
	// materializing anything. Every row here becomes a full entry — a dozen-odd
	// column reads each — and the caller then throws all but offset+limit of them
	// away. On an unfiltered query that meant materializing every row of every
	// hour in range: a 24h summary over a normal day's volume ran for minutes and
	// timed out, on a query whose answer is 2000 rows.
	limit := params.Offset + params.Limit
	postFilter := needsPostReadFilter(filterParams)
	if limit > 0 && len(matchingRows) > limit && !postFilter {
		matchingRows, err = topRowsByTs(cols, matchingRows, params.SortAsc, limit)
		if err != nil {
			return nil, 0, false, err
		}
	}

	// A post-read filter (metadata / exclude) can only be judged once a row is
	// materialized, so the shortcut above cannot pick winners up front. Walking
	// the candidates in the caller's sort order and stopping at the first
	// `limit` survivors gets the same page with the same memory bound: without
	// it, one such query materialized every matching row of every hour in
	// range — and Search scans up to searchConcurrency segments at once, so a
	// busy day's worth was several gigabytes of live entries at peak.
	if limit > 0 && postFilter && len(matchingRows) > limit {
		matchingRows, err = rowsInTsOrder(cols, matchingRows, params.SortAsc)
		if err != nil {
			return nil, 0, false, err
		}
		entries = materializeUntil(cols, matchingRows, filterParams, limit, chunkPath, true)
		return entries, len(entries), len(entries) < limit, nil
	}

	entries, err = projectRows(cols, matchingRows, !params.OmitBody)
	if err != nil {
		// Never silent: a chunk that can't be decoded is missing data, and the
		// caller is reading the result as the whole answer.
		slog.Warn("search: skipped unreadable rows", "chunk", filepath.Base(chunkPath), "rows", len(matchingRows), "error", err)
		return nil, 0, true, nil
	}
	kept := entries[:0]
	for i := range entries {
		if matchesParams(&entries[i], filterParams) {
			kept = append(kept, entries[i])
		}
	}
	if postFilter {
		matched = len(kept)
	}
	return kept, matched, true, nil
}

// rowsInTsOrder returns rows sorted by timestamp in the caller's direction, so
// a scan that has to materialize rows to filter them still meets the newest
// (or oldest) candidates first and can stop early.
func rowsInTsOrder(c *chunkColumns, rows []int, asc bool) ([]int, error) {
	tsValues, err := c.zstdInt64("ts")
	if err != nil {
		return nil, fmt.Errorf("read ts column for ordering: %w", err)
	}
	ordered := make([]int, len(rows))
	copy(ordered, rows)
	sort.Slice(ordered, func(i, j int) bool {
		ti, tj := tsAt(tsValues, ordered[i]), tsAt(tsValues, ordered[j])
		if ti != tj {
			if asc {
				return ti < tj
			}
			return ti > tj
		}
		if asc {
			return ordered[i] < ordered[j]
		}
		return ordered[i] > ordered[j]
	})
	return ordered, nil
}

// materializeUntil reads rows in the given order, keeping those that survive the
// post-read filters, and stops as soon as it has n of them. rows must already be
// in the caller's sort order for the result to be the right page.
//
// Rows are projected in batches that start at n and double: one batch per
// survivor would re-run each column's decompression per row, and projecting
// every candidate up front would build entries the filter then discards.
func materializeUntil(cols *chunkColumns, rows []int, params SearchParams, n int, chunkPath string, includeBody bool) []chunk.Entry {
	entries := make([]chunk.Entry, 0, n)
	batch := max(n, 1)
	for len(rows) > 0 && len(entries) < n {
		take := rows[:min(batch, len(rows))]
		rows = rows[len(take):]
		batch *= 2

		sorted := append([]int(nil), take...)
		sort.Ints(sorted)
		projected, err := projectRows(cols, sorted, includeBody)
		if err != nil {
			slog.Warn("search: skipped unreadable rows", "chunk", filepath.Base(chunkPath), "rows", len(take), "error", err)
			continue
		}
		at := make(map[int]int, len(sorted))
		for i, row := range sorted {
			at[row] = i
		}
		for _, row := range take {
			e := &projected[at[row]]
			if matchesParams(e, params) {
				entries = append(entries, *e)
				if len(entries) == n {
					break
				}
			}
		}
	}
	return entries
}

// topRowsByTs picks the n rows that sort first by timestamp, reading only the ts
// column rather than materializing entries. Returns rows in ascending row order
// so the caller's sequential read stays cache-friendly; final ordering is applied
// by the caller once segments are merged.
// A failed ts read is reported rather than silently answered with an unordered
// row set: the caller would present the wrong rows as "the newest N".
func topRowsByTs(c *chunkColumns, rows []int, asc bool, n int) ([]int, error) {
	tsValues, err := c.zstdInt64("ts")
	if err != nil {
		return nil, fmt.Errorf("read ts column for ordering: %w", err)
	}
	return selectTopRows(tsValues, rows, asc, n), nil
}

// selectTopRows picks the n rows that sort first by timestamp and returns them
// in ascending row order, so the caller's sequential read stays in order.
func selectTopRows(tsValues []int64, rows []int, asc bool, n int) []int {
	if n <= 0 || len(rows) <= n {
		return rows
	}

	// Keep only the page-sized winner set. Sorting every candidate allocated a
	// second full row slice and cost O(rows log rows) for a 50-row answer.
	h := &rowTopHeap{asc: asc, rows: make([]rowCandidate, 0, n)}
	for _, row := range rows {
		candidate := rowCandidate{row: row, ts: tsAt(tsValues, row)}
		if h.Len() < n {
			heap.Push(h, candidate)
			continue
		}
		if rowComesBefore(candidate, h.rows[0], asc) {
			h.rows[0] = candidate
			heap.Fix(h, 0)
		}
	}
	selected := make([]int, len(h.rows))
	for i := range h.rows {
		selected[i] = h.rows[i].row
	}
	sort.Ints(selected)
	return selected
}

type rowCandidate struct {
	row int
	ts  int64
}

func rowComesBefore(a, b rowCandidate, asc bool) bool {
	if a.ts != b.ts {
		if asc {
			return a.ts < b.ts
		}
		return a.ts > b.ts
	}
	return a.row < b.row
}

// rowTopHeap keeps the worst selected row at index zero.
type rowTopHeap struct {
	rows []rowCandidate
	asc  bool
}

func (h rowTopHeap) Len() int { return len(h.rows) }

func (h rowTopHeap) Less(i, j int) bool {
	return rowComesBefore(h.rows[j], h.rows[i], h.asc)
}

func (h rowTopHeap) Swap(i, j int) { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }

func (h *rowTopHeap) Push(v any) { h.rows = append(h.rows, v.(rowCandidate)) }

func (h *rowTopHeap) Pop() any {
	old := h.rows
	n := len(old)
	v := old[n-1]
	h.rows = old[:n-1]
	return v
}

// tsAt reads a row's timestamp, treating a short column as "no timestamp" rather
// than panicking on a truncated chunk.
func tsAt(tsValues []int64, row int) int64 {
	if row < 0 || row >= len(tsValues) {
		return 0
	}
	return tsValues[row]
}
