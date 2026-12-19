package engine

import (
	"log/slog"
	"time"
)

// segmentFullyInRange reports whether an hourly segment's precomputed
// whole-segment totals are exact for [start, end].
//
// Segment membership is by arrival hour but every other count/search path
// filters on event time (ts), and the two differ for buffered SDK batches and
// skewed clocks. SegmentsInRange already assumes that skew stays within ±1
// hour, so the precomputed totals are only used when the range covers the
// segment's hour with that same one-hour margin on each side; otherwise the
// segment is scanned and counted row by row on ts, matching Search exactly.
func segmentFullyInRange(hour int64, start, end time.Time) bool {
	segStart := hour*3600 - skewMarginSeconds
	segEnd := (hour+1)*3600 + skewMarginSeconds
	return start.Unix() <= segStart && segEnd <= end.Unix()
}

// skewMarginSeconds mirrors the ±1 hour buffer SegmentsInRange applies.
const skewMarginSeconds = 3600

// ServiceCount holds per-service totals for a time range.
type ServiceCount struct {
	Total  int
	Errors int
}

// CountByLevel returns log counts grouped by level for the given time range.
//
// For segments fully inside the range (and with no service/env filter) the
// precomputed per-level totals are exact. Segments that only partially overlap
// the range — or when a service/env filter is set — are scanned and counted
// with per-row time filtering, so sub-hour and non-hour-aligned ranges are no
// longer over-counted by including whole neighbouring hours.
func (s *Store) CountByLevel(start, end time.Time, service, environment string) (map[string]int, error) {
	counts := make(map[string]int)

	segs, walPaths, err := s.queryView(start, end)
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		if service == "" && environment == "" && segmentFullyInRange(seg.Hour, start, end) {
			for level, count := range seg.Meta.Counts.ByLevel {
				counts[level] += count
			}
			continue
		}
		params := SearchParams{Start: &start, End: &end, Service: service, Env: environment}
		err := s.scanSegment(seg, params, func(cols *chunkColumns, rows []int) error {
			levels, err := cols.dictBitpack("level")
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row < len(levels) {
					counts[levels[row]]++
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("count: segment scan error", "segment", seg.DirName, "error", err)
		}
	}

	// Unsealed counts (service + env filters applied).
	walCounts := countWALsByLevel(s.walCache, walPaths, start, end, service, environment)
	for level, count := range walCounts {
		counts[level] += count
	}

	return counts, nil
}

// CountByService returns total log counts grouped by service.
func (s *Store) CountByService(start, end time.Time, environment string) (map[string]int, error) {
	detailed, err := s.CountByServiceDetailed(start, end, environment)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(detailed))
	for svc, c := range detailed {
		counts[svc] = c.Total
	}
	return counts, nil
}

// CountByServiceDetailed returns per-service totals and error counts for the
// range. The error counts come from the sealed segments' precomputed
// per-service error totals (or a scan for segments sealed before that field
// existed / when a filter applies), so callers no longer have to report every
// service as having zero errors.
// See CountByLevel for the fully-in-range vs boundary-scan strategy.
func (s *Store) CountByServiceDetailed(start, end time.Time, environment string) (map[string]ServiceCount, error) {
	counts := make(map[string]ServiceCount)
	add := func(svc string, total, errs int) {
		c := counts[svc]
		c.Total += total
		c.Errors += errs
		counts[svc] = c
	}

	segs, walPaths, err := s.queryView(start, end)
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		if environment == "" && segmentFullyInRange(seg.Hour, start, end) && seg.Meta.Counts.ByServiceError != nil {
			for svc, count := range seg.Meta.Counts.ByService {
				add(svc, count, seg.Meta.Counts.ByServiceError[svc])
			}
			continue
		}
		params := SearchParams{Start: &start, End: &end, Env: environment}
		err := s.scanSegment(seg, params, func(cols *chunkColumns, rows []int) error {
			services, err := cols.dictZstd("service")
			if err != nil {
				return err
			}
			levels, err := cols.dictBitpack("level")
			if err != nil {
				return err
			}
			for _, row := range rows {
				errs := 0
				if row < len(levels) && isErrorLevel(levels[row]) {
					errs = 1
				}
				svc := ""
				if row < len(services) {
					svc = services[row]
				}
				add(svc, 1, errs)
			}
			return nil
		})
		if err != nil {
			slog.Warn("count: segment scan error", "segment", seg.DirName, "error", err)
		}
	}

	for svc, c := range countWALsByService(s.walCache, walPaths, start, end, environment) {
		add(svc, c.Total, c.Errors)
	}

	return counts, nil
}
