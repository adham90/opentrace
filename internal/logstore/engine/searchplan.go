package engine

import (
	"container/heap"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// chunkTask is one sealed chunk a search may have to scan, with the best
// timestamp any of its rows can have in the query's sort direction (its max
// event time newest-first, its min oldest-first) when that is known.
type chunkTask struct {
	seg   *LoadedSegment
	chunk *ChunkMeta
	bound int64
	known bool
}

// chunkFilePaths returns a chunk's column file and inverted-index paths.
func chunkFilePaths(seg *LoadedSegment, cm *ChunkMeta) (chunkPath, idxPath string) {
	return filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.col", cm.Index)),
		filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.idx", cm.Index))
}

// planChunks lists the chunks a search must consider, dropping those whose
// recorded stats rule them out, ordered so the chunks most likely to hold the
// page come first: newest-first for a descending query, oldest-first for an
// ascending one. Chunks with no recorded range lead, since nothing bounds what
// they hold.
func (s *Store) planChunks(segs []*LoadedSegment, params SearchParams) []chunkTask {
	var tasks []chunkTask
	for _, seg := range segs {
		for i := range seg.Meta.Chunks {
			cm := &seg.Meta.Chunks[i]
			if !s.chunkMayMatchStats(seg, cm, params) {
				continue
			}
			t := chunkTask{seg: seg, chunk: cm}
			if lo, hi, ok := s.chunkTsRange(seg, cm); ok {
				t.known = true
				t.bound = hi
				if params.SortAsc {
					t.bound = lo
				}
			}
			tasks = append(tasks, t)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		if a.known != b.known {
			return !a.known
		}
		if a.bound != b.bound {
			if params.SortAsc {
				return a.bound < b.bound
			}
			return a.bound > b.bound
		}
		return a.chunk.IDRange[0] < b.chunk.IDRange[0]
	})
	return tasks
}

// cannotBeat reports whether no row of a chunk bounded by t can sort ahead of
// worst. Equal timestamps are not ruled out: the ID tiebreak could still
// favour the chunk's row.
func (t chunkTask) cannotBeat(worst int64, asc bool) bool {
	if !t.known {
		return false
	}
	if asc {
		return t.bound > worst
	}
	return t.bound < worst
}

// searchSealed scans planned chunks into top, in waves that start with one
// chunk and double up to the store's search concurrency. Between waves it
// stops as soon as top holds a full page that no remaining chunk can beat:
// the "latest 50" over a week used to decode every chunk of the week to keep
// fifty rows from the newest hour.
//
// When params can be judged from the chunks' filter sidecars (an ID filter or
// full-text terms), waves are formed only from chunks the sidecars admit,
// checked ahead of the waves in parallel batches. A selective query used to
// spend a wave on every run of chunks it could not match, and its few real
// matches — each spread into its own wave — were scanned one after another.
//
// It returns the number of matching rows counted in the chunks it scanned,
// and whether that count is a lower bound: chunks were left unscanned, or a
// body-dependent filter stopped a chunk at a full page.
func (s *Store) searchSealed(tasks []chunkTask, params SearchParams, need int, top *entryTopHeap) (total int, estimate bool) {
	conc := max(s.opts.SearchConcurrency, 1)
	ready, next := tasks, len(tasks)
	if sidecarSelective(params) {
		ready, next = nil, 0
	}
	window := 1
	for {
		if top.Len() >= need {
			var head *chunkTask
			if len(ready) > 0 {
				head = &ready[0]
			} else if next < len(tasks) {
				head = &tasks[next]
			}
			if head == nil {
				break
			}
			if head.cannotBeat(top.entries[0].Ts, params.SortAsc) {
				return total, true
			}
		}
		for len(ready) < window && next < len(tasks) {
			batch := tasks[next:min(next+prefilterBatch*conc, len(tasks))]
			next += len(batch)
			admitted := s.prefilterChunks(batch, params, conc)
			if len(admitted)*selectiveShare < len(batch) {
				// The sidecars rule out most chunks, so the ones left are
				// likely matches rather than a run to stop early in: scan
				// them all at once instead of ramping up one wave at a time.
				window = conc
			}
			ready = append(ready, admitted...)
		}
		if len(ready) == 0 {
			break
		}
		wave := ready[:min(window, len(ready))]
		ready = ready[len(wave):]
		window = min(window*2, conc)

		results := s.runChunkWave(wave, params)
		for _, r := range results {
			total += r.matched
			estimate = estimate || r.inexact
			for j := range r.entries {
				top.offer(r.entries[j], need)
			}
		}
	}
	return total, estimate
}

// selectiveShare: when sidecars admit fewer than 1/selectiveShare of a batch,
// waves go straight to full concurrency.
const selectiveShare = 4

// prefilterBatch is how many chunks per unit of search concurrency are
// checked against their sidecars at a time when forming waves.
const prefilterBatch = 2

// sidecarSelective reports whether params carries a filter the chunk
// sidecars can rule chunks out on.
func sidecarSelective(p SearchParams) bool {
	return p.TraceID != "" || p.RequestID != "" || p.UserID != "" || p.ErrorFingerprint != "" || len(p.queryTokens) > 0
}

// prefilterChunks returns, in order, the tasks whose sidecars admit params,
// checking up to conc of them at once. A check that panics admits its chunk:
// the scan that follows reports the failure.
func (s *Store) prefilterChunks(batch []chunkTask, params SearchParams, conc int) []chunkTask {
	keep := make([]bool, len(batch))
	var wg sync.WaitGroup
	workers := min(conc, len(batch))
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < len(batch); i += workers {
				keep[i] = s.chunkAdmits(batch[i], params)
			}
		}(w)
	}
	wg.Wait()
	out := batch[:0:0]
	for i, t := range batch {
		if keep[i] {
			out = append(out, t)
		}
	}
	return out
}

func (s *Store) chunkAdmits(t chunkTask, params SearchParams) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("search: recovered from chunk filter panic", "segment", t.seg.DirName, "chunk", t.chunk.Index, "panic", r)
			ok = true
		}
	}()
	return s.chunkMayMatchFilters(t.seg, t.chunk, params)
}

type chunkResult struct {
	entries []chunk.Entry
	matched int
	inexact bool
}

// runChunkWave scans a wave of chunks with bounded concurrency. Each scan is
// panic-isolated so one corrupt chunk cannot crash the server; a failing chunk
// is logged and contributes nothing.
func (s *Store) runChunkWave(wave []chunkTask, params SearchParams) []chunkResult {
	results := make([]chunkResult, len(wave))
	sem := make(chan struct{}, max(s.opts.SearchConcurrency, 1))
	var wg sync.WaitGroup
	for i, t := range wave {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, t chunkTask) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("search: recovered from chunk panic", "segment", t.seg.DirName, "chunk", t.chunk.Index, "panic", r)
				}
			}()
			if !s.chunkMayMatchFilters(t.seg, t.chunk, params) {
				return
			}
			entries, matched, exact, err := s.searchChunk(t.seg, t.chunk, params)
			if err != nil {
				slog.Warn("search: chunk error", "segment", t.seg.DirName, "chunk", t.chunk.Index, "error", err)
				return
			}
			results[i] = chunkResult{entries: entries, matched: matched, inexact: !exact}
		}(i, t)
	}
	wg.Wait()
	return results
}

// offer adds e to a bounded top-n heap whose root is the worst entry kept.
func (h *entryTopHeap) offer(e chunk.Entry, n int) {
	if h.Len() < n {
		heap.Push(h, e)
		return
	}
	if n > 0 && entryComesBefore(&e, &h.entries[0], h.asc) {
		h.entries[0] = e
		heap.Fix(h, 0)
	}
}

// chunkMayMatch reports whether a chunk can hold a row matching params, judged
// from its recorded stats and Bloom filters alone. false is definitive; true
// means the chunk must be scanned.
func (s *Store) chunkMayMatch(seg *LoadedSegment, cm *ChunkMeta, params SearchParams) bool {
	return s.chunkMayMatchStats(seg, cm, params) && s.chunkMayMatchFilters(seg, cm, params)
}

// chunkMayMatchStats applies the in-memory checks: time range, ID cursor and
// low-cardinality value sets.
func (s *Store) chunkMayMatchStats(seg *LoadedSegment, cm *ChunkMeta, p SearchParams) bool {
	if p.SinceID > 0 && cm.IDRange[1] <= p.SinceID {
		return false
	}
	if lo, hi, ok := s.chunkTsRange(seg, cm); ok {
		if p.Start != nil && hi < p.Start.UnixMilli() {
			return false
		}
		if p.End != nil && lo > p.End.UnixMilli() {
			return false
		}
	}
	for _, f := range []struct{ col, want string }{
		{"level", p.Level}, {"service", p.Service}, {"event_type", p.EventType}, {"error_class", p.ErrorClass},
	} {
		if f.want != "" && !valueSetMayHold(cm.Values, f.col, f.want, false) {
			return false
		}
	}
	// Rows with no env predate multi-env enforcement and match any env filter.
	return p.Env == "" || valueSetMayHold(cm.Values, "env", p.Env, true)
}

// valueSetMayHold reports whether a recorded value set may contain want
// (case-insensitively). An unrecorded set may hold anything.
func valueSetMayHold(values map[string][]string, col, want string, emptyMatches bool) bool {
	set, ok := values[col]
	if !ok {
		return true
	}
	for _, v := range set {
		if strings.EqualFold(v, want) || (emptyMatches && v == "") {
			return true
		}
	}
	return false
}

// chunkMayMatchFilters consults the chunk's Bloom filters for the exact-match
// filters in params. It reads the sidecar (through the column cache), so it
// runs on the scan workers rather than while planning.
func (s *Store) chunkMayMatchFilters(seg *LoadedSegment, cm *ChunkMeta, p SearchParams) bool {
	if len(cm.Filters) == 0 {
		return true
	}
	wants := map[string]string{
		"trace_id": p.TraceID, "request_id": p.RequestID, "user_id": p.UserID, "error_fingerprint": p.ErrorFingerprint,
	}
	var filters map[string]*bloomFilter
	for _, col := range cm.Filters {
		want := wants[col]
		if want == "" && (col != messageTermsFilter || len(p.queryTokens) == 0) {
			continue
		}
		if filters == nil {
			var err error
			if filters, err = s.loadChunkFilters(chunkFilterPath(seg.DirPath, cm.Index)); err != nil {
				slog.Warn("search: unreadable chunk filters; scanning", "segment", seg.DirName, "chunk", cm.Index, "error", err)
				return true
			}
		}
		f, ok := filters[col]
		if !ok {
			continue
		}
		if col == messageTermsFilter {
			if !termsMayMatch(f, p.queryTokens) {
				return false
			}
		} else if !f.mayContain(want) {
			return false
		}
	}
	return true
}

// chunkTsRange returns a chunk's event-time range: from meta.json, or for a
// chunk sealed before it was recorded, from an earlier scan of its ts column.
func (s *Store) chunkTsRange(seg *LoadedSegment, cm *ChunkMeta) (lo, hi int64, ok bool) {
	if cm.TsRange != nil {
		return cm.TsRange[0], cm.TsRange[1], true
	}
	chunkPath, _ := chunkFilePaths(seg, cm)
	if v, found := s.tsRanges.Load(chunkPath); found {
		r := v.([2]int64)
		return r[0], r[1], true
	}
	return 0, 0, false
}

// rememberTsRange backfills, in memory, the time range of a chunk sealed
// before ranges were recorded, from a ts column this scan already decoded.
// Sealed chunks are immutable, so the range stays valid for the file's life.
func (s *Store) rememberTsRange(cm *ChunkMeta, chunkPath string, cols *chunkColumns) {
	if cm.TsRange != nil {
		return
	}
	ts, ok := cols.ints["ts"]
	if !ok || len(ts) == 0 {
		return
	}
	if _, found := s.tsRanges.Load(chunkPath); found {
		return
	}
	lo, hi := ts[0], ts[0]
	for _, v := range ts {
		lo, hi = min(lo, v), max(hi, v)
	}
	s.tsRanges.Store(chunkPath, [2]int64{lo, hi})
}
