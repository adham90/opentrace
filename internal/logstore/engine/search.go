package engine

import (
	"container/heap"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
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
	segs, walPaths, err := s.queryView(*params.Start, *params.End)
	if err != nil {
		return nil, err
	}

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
// inverted index, narrows to the column blocks the chunk's per-block ID filters
// admit, and applies every column-indexed filter — everything up to the point
// where a caller decides what to do with the surviving rows.
//
// The returned reader is the caller's to close; it is nil when the full-text
// query has no match in the chunk.
func (s *Store) openChunkRows(seg *LoadedSegment, cm *ChunkMeta, params SearchParams) (*chunk.Reader, *chunkColumns, []int, error) {
	chunkPath, idxPath := chunkFilePaths(seg, cm)

	// Step 1: If full-text query, use inverted index to get candidate rows
	var candidates []int
	if params.Query != "" {
		idx, err := s.indexes.Open(idxPath)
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
		candidates = make([]int, len(rowIDs))
		for i, id := range rowIDs {
			candidates[i] = int(id)
		}
		sort.Ints(candidates)
		candidates = slices.Compact(candidates)
	}

	// Step 2: Open chunk and filter by column values
	r, err := s.openChunk(chunkPath)
	if err != nil {
		return nil, nil, nil, err
	}

	// Decode each column at most once for this scan, and reuse decodings of this
	// immutable chunk across queries through the shared cache.
	cols := newCachedChunkColumns(r, s.columns, chunkPath)

	// Start with all rows (or FTS candidates) of the blocks that may match.
	blocks, narrowed := s.candidateBlocks(seg, cm, params, r)
	var matchingRows []int
	switch {
	case candidates != nil && narrowed:
		matchingRows = rowsInBlocks(candidates, blocks, r.BlockRows())
	case candidates != nil:
		matchingRows = candidates
	case narrowed:
		matchingRows = blockRowRange(blocks, r.BlockRows(), r.EntryCount)
	default:
		matchingRows = make([]int, r.EntryCount)
		for i := range matchingRows {
			matchingRows[i] = i
		}
	}
	if len(matchingRows) == 0 {
		return r, cols, nil, nil
	}

	matchingRows, err = applyColumnFilters(cols, chunkFilterParams(cm, params), matchingRows)
	if err != nil {
		r.Close()
		return nil, nil, nil, err
	}
	return r, cols, matchingRows, nil
}

// openChunk opens a sealed chunk file, refusing any format but the
// block-granular one this build writes: an older file would be read through
// code paths that no longer exist for it, so it is an error, not a fallback.
//
// The parsed header and directory are kept in the column cache: a sealed
// chunk never changes, and re-reading them cost every chunk scan two reads
// and a directory parse.
func (s *Store) openChunk(path string) (*chunk.Reader, error) {
	key := columnKey{chunkPath: path, column: layoutCacheColumn}
	var layout *chunk.Layout
	if v, ok := s.columns.get(key); ok {
		layout, _ = v.(*chunk.Layout)
	}
	r, err := chunk.OpenReaderLayout(path, layout)
	if err != nil {
		return nil, fmt.Errorf("open chunk: %w", err)
	}
	if layout == nil && r.Version == chunk.Version {
		s.columns.put(key, r.Layout, r.Layout.Bytes())
	}
	if r.Version != chunk.Version {
		r.Close()
		return nil, fmt.Errorf("chunk %s is in chunk format v%d; this build reads only v%d: "+
			"the log data dir predates the block format, move it aside and restart", path, r.Version, chunk.Version)
	}
	return r, nil
}

// chunkFilterParams drops the time range from params when the chunk's
// recorded event-time range lies wholly inside it: every row passes, so
// reading the ts column to check would be wasted.
func chunkFilterParams(cm *ChunkMeta, params SearchParams) SearchParams {
	if cm == nil || cm.TsRange == nil {
		return params
	}
	if (params.Start == nil || cm.TsRange[0] >= params.Start.UnixMilli()) &&
		(params.End != nil && cm.TsRange[1] <= params.End.UnixMilli()) {
		params.Start, params.End = nil, nil
	}
	return params
}

// candidateBlocks returns the column blocks of a chunk that may hold rows
// matching params' ID filters, judged from the chunk's per-block Bloom
// filters, and whether that narrowed anything. Without usable per-block
// filters every block is a candidate.
func (s *Store) candidateBlocks(seg *LoadedSegment, cm *ChunkMeta, p SearchParams, r *chunk.Reader) ([]int, bool) {
	if len(cm.Filters) == 0 || (p.TraceID == "" && p.RequestID == "") {
		return nil, false
	}
	var filters map[string]*bloomFilter
	var blocks []int
	narrowed := false
	for _, f := range []struct{ col, want string }{{"trace_id", p.TraceID}, {"request_id", p.RequestID}} {
		if f.want == "" || !slices.Contains(cm.Filters, f.col) {
			continue
		}
		if filters == nil {
			var err error
			if filters, err = s.loadChunkFilters(chunkFilterPath(seg.DirPath, cm.Index)); err != nil {
				slog.Warn("search: unreadable chunk filters; scanning", "segment", seg.DirName, "chunk", cm.Index, "error", err)
				return nil, false
			}
		}
		bf, ok := filters[f.col]
		if !ok || bf.blockRows != r.BlockRows() || len(bf.blocks) != r.Blocks() {
			continue
		}
		got, ok := bf.blocksFor(f.want)
		if !ok {
			continue
		}
		if narrowed {
			got = intersectSorted(blocks, got)
		}
		blocks, narrowed = got, true
	}
	return blocks, narrowed
}

// intersectSorted returns the values present in both ascending slices.
func intersectSorted(a, b []int) []int {
	var out []int
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// blockRowRange lists every row of the given ascending blocks.
func blockRowRange(blocks []int, blockRows, entries int) []int {
	var rows []int
	for _, b := range blocks {
		for row := b * blockRows; row < min((b+1)*blockRows, entries); row++ {
			rows = append(rows, row)
		}
	}
	return rows
}

// rowsInBlocks keeps the ascending rows that fall in the ascending blocks.
func rowsInBlocks(rows, blocks []int, blockRows int) []int {
	out := make([]int, 0, len(rows))
	j := 0
	for _, row := range rows {
		b := row / blockRows
		for j < len(blocks) && blocks[j] < b {
			j++
		}
		if j == len(blocks) {
			break
		}
		if blocks[j] == b {
			out = append(out, row)
		}
	}
	return out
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
		r, cols, rows, err := s.openChunkRows(seg, cm, params)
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
	chunkPath, _ := chunkFilePaths(seg, cm)
	r, cols, matchingRows, err := s.openChunkRows(seg, cm, params)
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
	tsValues, err := c.tsFor(rows)
	if err != nil {
		return nil, fmt.Errorf("read ts column for ordering: %w", err)
	}
	tsOf := make(map[int]int64, len(rows))
	for k, row := range rows {
		tsOf[row], _ = tsValues.at(k, row)
	}
	ordered := make([]int, len(rows))
	copy(ordered, rows)
	sort.Slice(ordered, func(i, j int) bool {
		ti, tj := tsOf[ordered[i]], tsOf[ordered[j]]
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
	tsValues, err := c.tsFor(rows)
	if err != nil {
		return nil, fmt.Errorf("read ts column for ordering: %w", err)
	}
	return selectTopRowsBy(rows, asc, n, func(k, row int) int64 {
		ts, _ := tsValues.at(k, row)
		return ts
	}), nil
}

// selectTopRows picks the n rows that sort first by timestamp and returns them
// in ascending row order, so the caller's sequential read stays in order.
func selectTopRows(tsValues []int64, rows []int, asc bool, n int) []int {
	return selectTopRowsBy(rows, asc, n, func(_, row int) int64 { return tsAt(tsValues, row) })
}

// selectTopRowsBy is selectTopRows with each row's timestamp given by tsOf,
// called with the row's position in rows and its number.
func selectTopRowsBy(rows []int, asc bool, n int, tsOf func(k, row int) int64) []int {
	if n <= 0 || len(rows) <= n {
		return rows
	}

	// Keep only the page-sized winner set. Sorting every candidate allocated a
	// second full row slice and cost O(rows log rows) for a 50-row answer.
	h := &rowTopHeap{asc: asc, rows: make([]rowCandidate, 0, n)}
	for k, row := range rows {
		candidate := rowCandidate{row: row, ts: tsOf(k, row)}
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
