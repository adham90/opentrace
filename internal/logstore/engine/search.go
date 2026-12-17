package engine

import (
	"container/heap"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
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

	// Collect results from sealed segments + active WAL
	var allMatches []chunk.Entry
	total := 0

	// The final page needs at most offset+limit rows, so each segment can
	// contribute at most that many candidates to the global top-N. Capping per
	// segment bounds the merge set instead of materializing every matching row.
	perSegLimit := params.Offset + params.Limit

	// Query sealed segments with bounded concurrency. A wide time range can match
	// hundreds of hourly segments; spawning one decompressing goroutine each was
	// an OOM/CPU vector. Each goroutine is panic-isolated so one corrupt segment
	// can't crash the server.
	segs, walPaths := s.queryView(*params.Start, *params.End)
	if len(segs) > 0 {
		results := make([][]chunk.Entry, len(segs))
		counts := make([]int, len(segs))
		sem := make(chan struct{}, s.opts.SearchConcurrency)
		var wg sync.WaitGroup
		for i, seg := range segs {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, seg *LoadedSegment) {
				defer wg.Done()
				defer func() { <-sem }()
				defer func() {
					if r := recover(); r != nil {
						slog.Error("search: recovered from segment panic", "segment", seg.DirName, "panic", r)
					}
				}()
				entries, err := s.searchSegment(seg, params)
				if err != nil {
					slog.Warn("search: segment error", "segment", seg.DirName, "error", err)
					return
				}
				counts[idx] = len(entries)
				results[idx] = capEntriesByTs(entries, params.SortAsc, perSegLimit)
			}(i, seg)
		}
		wg.Wait()

		for i := range results {
			total += counts[i]
			allMatches = append(allMatches, results[i]...)
		}
	}

	// Query unsealed WALs (live hour + any seal in progress).
	activeMatches, activeTotal := searchWALsTop(s.walCache, walPaths, params, perSegLimit)
	total += activeTotal
	allMatches = append(allMatches, activeMatches...)

	// Sort by timestamp with a stable ID tiebreak so pagination is deterministic.
	sortEntriesByTs(allMatches, params.SortAsc)

	// Apply offset and limit.
	if params.Offset > 0 && params.Offset < len(allMatches) {
		allMatches = allMatches[params.Offset:]
	} else if params.Offset >= len(allMatches) {
		allMatches = nil
	}
	if len(allMatches) > params.Limit {
		allMatches = allMatches[:params.Limit]
	}

	return &SearchResult{Entries: allMatches, Total: total}, nil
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

// capEntriesByTs returns at most max entries — the most relevant by timestamp
// order — so a single segment can't contribute an unbounded slice to the merge.
func capEntriesByTs(entries []chunk.Entry, asc bool, max int) []chunk.Entry {
	if max <= 0 || len(entries) <= max {
		return entries
	}
	sortEntriesByTs(entries, asc)
	return entries[:max]
}

func (s *Store) searchSegment(seg *LoadedSegment, params SearchParams) ([]chunk.Entry, error) {
	var allResults []chunk.Entry

	for _, cm := range seg.Meta.Chunks {
		chunkPath := filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.col", cm.Index))
		idxPath := filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.idx", cm.Index))

		entries, err := s.searchChunk(chunkPath, idxPath, cm.EntryCount, params)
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
	for _, cm := range seg.Meta.Chunks {
		chunkPath := filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.col", cm.Index))
		idxPath := filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.idx", cm.Index))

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

func (s *Store) searchChunk(chunkPath, idxPath string, entryCount int, params SearchParams) ([]chunk.Entry, error) {
	r, cols, matchingRows, err := openChunkRows(s.columns, s.indexes, chunkPath, idxPath, params)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil // no full-text matches
	}
	defer r.Close()

	if len(matchingRows) == 0 {
		return nil, nil
	}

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
			return nil, err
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
			return nil, err
		}
		return materializeUntil(cols, matchingRows, filterParams, limit, chunkPath, true), nil
	}

	// Fill each entry in place at the tail of the result slice: chunk.Entry is
	// 600 bytes, so allocating one per row and copying it in cost an allocation
	// and a copy per matching row.
	entries := make([]chunk.Entry, 0, len(matchingRows))
	skipped := 0
	var firstErr error
	defer func() {
		if skipped > 0 {
			// Never silent: a chunk that can't be decoded is missing data, and
			// the caller is reading the result as the whole answer.
			slog.Warn("search: skipped unreadable rows", "chunk", filepath.Base(chunkPath), "rows", skipped, "error", firstErr)
		}
	}()
	for _, row := range matchingRows {
		entries = entries[:len(entries)+1]
		e := &entries[len(entries)-1]
		if err := fillEntryFromChunkProjected(cols, row, e, !params.OmitBody); err != nil {
			skipped++
			if firstErr == nil {
				firstErr = err
			}
			entries = entries[:len(entries)-1]
			continue
		}
		if !matchesParams(e, filterParams) {
			entries = entries[:len(entries)-1]
		}
	}

	return entries, nil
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
func materializeUntil(cols *chunkColumns, rows []int, params SearchParams, n int, chunkPath string, includeBody bool) []chunk.Entry {
	entries := make([]chunk.Entry, 0, n)
	skipped := 0
	var firstErr error
	for _, row := range rows {
		if len(entries) == n {
			break
		}
		entries = entries[:len(entries)+1]
		e := &entries[len(entries)-1]
		if err := fillEntryFromChunkProjected(cols, row, e, includeBody); err != nil {
			skipped++
			if firstErr == nil {
				firstErr = err
			}
			entries = entries[:len(entries)-1]
			continue
		}
		if !matchesParams(e, params) {
			entries = entries[:len(entries)-1]
		}
	}
	if skipped > 0 {
		slog.Warn("search: skipped unreadable rows", "chunk", filepath.Base(chunkPath), "rows", skipped, "error", firstErr)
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
