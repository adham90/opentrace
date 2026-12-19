package engine

import (
	"log/slog"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// HistogramBucket represents a time-bucketed count.
type HistogramBucket struct {
	Timestamp time.Time
	Total     int
	Errors    int
}

// Histogram bucketing bounds. A caller-supplied interval down to 1ns over a
// huge range previously produced ~10^17 buckets (CPU pin + OOM from one query).
const (
	maxHistogramBuckets  = 10000
	minHistogramInterval = time.Second
)

// Histogram returns per-interval counts for the given time range. Times are
// normalized to UTC (stored minute keys are UTC), the interval is floored at
// minHistogramInterval, and the bucket count is capped by widening the interval
// so a hostile range/interval can't exhaust CPU or memory.
func (s *Store) Histogram(start, end time.Time, interval time.Duration) ([]HistogramBucket, error) {
	return s.HistogramFiltered(start, end, interval, HistogramFilter{})
}

// HistogramFilter narrows a histogram to a service, level and/or environment.
// An empty field means "all".
type HistogramFilter struct {
	Service     string
	Level       string
	Environment string
}

func (f HistogramFilter) isZero() bool {
	return f.Service == "" && f.Level == "" && f.Environment == ""
}

func (f HistogramFilter) matches(e *chunk.Entry) bool {
	if f.Service != "" && !strings.EqualFold(e.Service, f.Service) {
		return false
	}
	if f.Level != "" && !strings.EqualFold(e.Level, f.Level) {
		return false
	}
	return envMatches(f.Environment, e.Env)
}

// HistogramFiltered returns per-interval counts, restricted to the given
// service/level/environment. The precomputed per-minute buckets in meta.json
// carry no such breakdown, so a filtered histogram scans the segments instead
// of silently returning every service's counts under the caller's label.
func (s *Store) HistogramFiltered(start, end time.Time, interval time.Duration, filter HistogramFilter) ([]HistogramBucket, error) {
	start = start.UTC()
	end = end.UTC()
	if !end.After(start) {
		return nil, nil
	}
	if interval < minHistogramInterval {
		interval = minHistogramInterval
	}
	span := end.Sub(start)
	if span/interval > maxHistogramBuckets {
		interval = span / maxHistogramBuckets
		if interval < minHistogramInterval {
			interval = minHistogramInterval
		}
	}

	// Build minute-level counts from meta.json (UTC-keyed), or by scanning when
	// a filter is set (meta has no per-service/level breakdown).
	minuteCounts := make(map[string]HBucket)
	segs, walPaths, err := s.queryView(start, end)
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		if filter.isZero() {
			for key, bucket := range seg.Meta.Histogram {
				existing := minuteCounts[key]
				existing.Total += bucket.Total
				existing.Errors += bucket.Errors
				minuteCounts[key] = existing
			}
			continue
		}
		s.addSegmentHistogram(minuteCounts, seg, start, end, filter)
	}
	addWALHistogram(s.walCache, minuteCounts, walPaths, start, end, filter)

	// Pre-size the bucket slice, then assign each data point to its bucket by
	// index — O(data points), never iterating empty minutes of the span.
	nBuckets := int(span/interval) + 1
	buckets := make([]HistogramBucket, nBuckets)
	for i := range buckets {
		buckets[i].Timestamp = start.Add(time.Duration(i) * interval)
	}
	for key, mb := range minuteCounts {
		minute, err := time.ParseInLocation("2006-01-02T15:04", key, time.UTC)
		if err != nil || minute.Before(start) || !minute.Before(end) {
			continue
		}
		idx := int(minute.Sub(start) / interval)
		if idx >= 0 && idx < nBuckets {
			buckets[idx].Total += mb.Total
			buckets[idx].Errors += mb.Errors
		}
	}

	return buckets, nil
}

// addSegmentHistogram folds a sealed segment's matching rows into the minute
// buckets, keyed by received_at like the precomputed buckets are.
func (s *Store) addSegmentHistogram(minuteCounts map[string]HBucket, seg *LoadedSegment, start, end time.Time, filter HistogramFilter) {
	params := SearchParams{
		Start:   &start,
		End:     &end,
		Service: filter.Service,
		Level:   filter.Level,
		Env:     filter.Environment,
	}
	err := s.scanSegment(seg, params, func(cols *chunkColumns, rows []int) error {
		received, err := cols.deltaInt64("received_at")
		if err != nil {
			return err
		}
		levels, err := cols.dictBitpack("level")
		if err != nil {
			return err
		}
		// Rows arrive in row order, which is received_at order, so consecutive
		// rows almost always land in the same minute — formatting the key once
		// per minute instead of once per row is the whole cost of this loop.
		var lastMinute int64 = -1
		var key string
		for _, row := range rows {
			if row >= len(received) {
				continue
			}
			if minute := received[row] / 60000; minute != lastMinute {
				lastMinute = minute
				key = time.UnixMilli(minute * 60000).UTC().Format("2006-01-02T15:04")
			}
			bucket := minuteCounts[key]
			bucket.Total++
			if row < len(levels) && isErrorLevel(levels[row]) {
				bucket.Errors++
			}
			minuteCounts[key] = bucket
		}
		return nil
	})
	if err != nil {
		slog.Warn("histogram: segment scan error", "segment", seg.DirName, "error", err)
	}
}
