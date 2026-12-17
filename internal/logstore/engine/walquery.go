package engine

import (
	"fmt"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// searchWALs scans the given WAL files (live + sealing-in-progress) for entries
// matching params.
func searchWALsTop(c *walCache, paths []walSource, params SearchParams, limit int) ([]chunk.Entry, int) {
	if limit <= 0 {
		limit = params.Limit
	}
	h := &entryTopHeap{asc: params.SortAsc, entries: make([]chunk.Entry, 0, limit)}
	total := 0
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if !matchesParams(e, params) {
			return true
		}
		total++
		// Rule a row out against the current worst before copying it: the
		// entry is 600 bytes, and copying every match of a busy live hour to
		// keep fifty was most of the cost of a live-hour search.
		if h.Len() >= limit && !entryComesBefore(e, &h.entries[0], params.SortAsc) {
			return true
		}
		candidate := *e
		if params.OmitBody && !needsPostReadFilter(params) {
			candidate.Body = nil
		}
		h.offer(candidate, limit)
		return true
	})
	return h.entries, total
}

// initialCappedMatches is the starting capacity of searchWALsCapped's result.
const initialCappedMatches = 256

// searchWALsCapped returns matches for internal aggregate paths that walk every
// row, stopping once limit have been collected. Paginated Search uses
// searchWALsTop above.
//
// The limit is the point: the callers truncated to their row cap only after
// collecting the whole live hour, so the allocation the cap exists to refuse
// had already happened by the time it was applied.
func searchWALsCapped(c *walCache, paths []walSource, params SearchParams, limit int) []chunk.Entry {
	if limit <= 0 {
		return nil
	}
	// Start small and grow as matches arrive: preallocating for 4096
	// 600-byte rows cost 2.6MB on every call, almost always for a handful of
	// matches, and the watch evaluator makes these calls on every ingest batch.
	matches := make([]chunk.Entry, 0, min(limit, initialCappedMatches))
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if matchesParams(e, params) {
			matches = append(matches, *e)
		}
		return len(matches) < limit
	})
	return matches
}

// entryTopHeap keeps the worst selected entry at index zero.
type entryTopHeap struct {
	entries []chunk.Entry
	asc     bool
}

func (h entryTopHeap) Len() int { return len(h.entries) }

func (h entryTopHeap) Less(i, j int) bool {
	return entryComesBefore(&h.entries[j], &h.entries[i], h.asc)
}

func (h entryTopHeap) Swap(i, j int) { h.entries[i], h.entries[j] = h.entries[j], h.entries[i] }

func (h *entryTopHeap) Push(v any) { h.entries = append(h.entries, v.(chunk.Entry)) }

func (h *entryTopHeap) Pop() any {
	old := h.entries
	n := len(old)
	v := old[n-1]
	h.entries = old[:n-1]
	return v
}

func findInWALs(c *walCache, paths []walSource, id int64) (*chunk.Entry, error) {
	var found *chunk.Entry
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if e.ID == id {
			cp := *e
			found = &cp
			return false
		}
		return true
	})
	if found == nil {
		return nil, fmt.Errorf("%w: entry ID %d", ErrEntryNotFound, id)
	}
	return found, nil
}

// countWALsByLevel counts unsealed entries per level.
//
// Time filtering uses the event timestamp (ts), the same column Search and the
// sealed scans use. It used to filter on ReceivedAt here only, so a buffered
// SDK batch was counted while the hour was live and dropped from the same
// window once the hour sealed — counts silently changed hours after the fact
// and never reconciled with Search.
func countWALsByLevel(c *walCache, paths []walSource, start, end time.Time, service, environment string) map[string]int {
	counts := make(map[string]int)
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if !walEntryInScope(e, start, end, service, environment) {
			return true
		}
		counts[e.Level]++
		return true
	})
	return counts
}

func countWALsByService(c *walCache, paths []walSource, start, end time.Time, environment string) map[string]ServiceCount {
	counts := make(map[string]ServiceCount)
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if !walEntryInScope(e, start, end, "", environment) {
			return true
		}
		c := counts[e.Service]
		c.Total++
		if isErrorLevel(e.Level) {
			c.Errors++
		}
		counts[e.Service] = c
		return true
	})
	return counts
}

// walEntryInScope applies the shared time/service/env predicate used by the
// unsealed-count paths.
func walEntryInScope(e *chunk.Entry, start, end time.Time, service, environment string) bool {
	if e.Ts < start.UnixMilli() || e.Ts > end.UnixMilli() {
		return false
	}
	if service != "" && !strings.EqualFold(e.Service, service) {
		return false
	}
	return envMatches(environment, e.Env)
}

// envMatches applies the PR 2 legacy-wildcard rule: a filter is satisfied
// when it's empty, when the row's env exactly matches, or when the row's
// env is empty (pre-multi-env row, treated as wildcard).
func envMatches(filter, entryEnv string) bool {
	if filter == "" || entryEnv == "" {
		return true
	}
	return strings.EqualFold(filter, entryEnv)
}

// addWALHistogram folds unsealed entries into the minute buckets, honouring the
// service/level/env filters the caller asked for.
func addWALHistogram(c *walCache, minuteCounts map[string]HBucket, paths []walSource, start, end time.Time, f HistogramFilter) {
	startMs := start.UnixMilli()
	endMs := end.UnixMilli()
	forEachWALEntry(c, paths, func(e *chunk.Entry) bool {
		if e.ReceivedAt < startMs || e.ReceivedAt > endMs {
			return true
		}
		if !f.matches(e) {
			return true
		}
		key := time.UnixMilli(e.ReceivedAt).UTC().Format("2006-01-02T15:04")
		bucket := minuteCounts[key]
		bucket.Total++
		if isErrorLevel(e.Level) {
			bucket.Errors++
		}
		minuteCounts[key] = bucket
		return true
	})
}
