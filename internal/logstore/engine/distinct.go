package engine

import (
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// DistinctValues returns unique values for a given column name.
// The service/level/env filters scope the result the same way Search does — a
// watcher's COUNT DISTINCT for one service, level and environment must not be
// computed across every service, level and environment.
func (s *Store) DistinctValues(column string, start, end time.Time, service, level, environment string) ([]string, error) {
	segs, walPaths, err := s.queryView(start, end)
	if err != nil {
		return nil, err
	}

	// For dict-encoded columns, read from meta.json dictionaries
	dictColumns := map[string]bool{
		"service": true, "level": true, "env": true, "event_type": true,
	}

	if dictColumns[column] {
		return s.distinctDictValues(column, segs, walPaths, start, end, service, level, environment)
	}

	// Non-dict columns (e.g. error_fingerprint, user_id — used by watch rules)
	// require a scan. Bounded by the hourly segment size and a distinct cap so a
	// watch evaluating a wide window can't exhaust memory.
	if _, ok := scanColumnValue(&chunk.Entry{}, column); !ok {
		return nil, fmt.Errorf("distinct values not supported for column %q", column)
	}
	seen := make(map[string]struct{})
	params := SearchParams{Start: &start, End: &end, Service: service, Level: level, Env: environment}
	collect := func(entries []chunk.Entry) bool {
		for i := range entries {
			if v, _ := scanColumnValue(&entries[i], column); v != "" {
				seen[v] = struct{}{}
				if len(seen) >= maxDistinctValues {
					return true
				}
			}
		}
		return false
	}
	// Sealed segments answer from the single column asked for. Materializing an
	// entry per row to read one string was the dominant cost of every watch
	// rule that counts distinct fingerprints or users.
	for _, seg := range segs {
		full := false
		err := s.scanSegment(seg, params, func(cols *chunkColumns, rows []int) error {
			values, err := cols.sparseStrings(column)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row < len(values) && values[row] != "" {
					seen[values[row]] = struct{}{}
					if len(seen) >= maxDistinctValues {
						full = true
						return nil
					}
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("distinct: segment scan error", "segment", seg.DirName, "error", err)
			continue
		}
		if full {
			break
		}
	}
	if len(seen) < maxDistinctValues {
		// Fold straight off the scan: the live hour used to be collected into a
		// slice and then walked once to fill a set bounded at maxDistinctValues.
		forEachWALEntry(s.walCache, walPaths, func(e *chunk.Entry) bool {
			if !matchesParams(e, params) {
				return true
			}
			collect([]chunk.Entry{*e})
			return len(seen) < maxDistinctValues
		})
	}
	return sortedKeys(seen)
}

// dictColumnReader returns the decoder for a dict-encoded column. level is
// bitpacked; service, env and event_type are dict+zstd (event_type is stored
// sparsely). Keeping this in one place stops the distinct scan from having to
// materialize an entry just to pick the right field.
func dictColumnReader(column string) func(*chunkColumns) ([]string, error) {
	switch column {
	case "level":
		return func(c *chunkColumns) ([]string, error) { return c.dictBitpack("level") }
	case "event_type":
		return func(c *chunkColumns) ([]string, error) { return c.sparseStrings("event_type") }
	default: // service, env
		return func(c *chunkColumns) ([]string, error) { return c.dictZstd(column) }
	}
}

// distinctDictValues resolves dict-encoded columns. Sealed segments answer from
// their meta.json dictionaries when no service/env filter applies; otherwise
// (and always for the unsealed hour, whose values are in no dictionary yet) the
// rows are scanned. Skipping the unsealed hour hid every value that first
// appeared in it — a service deployed at 10:05 was missing from the service
// list until the 11:00 seal.
func (s *Store) distinctDictValues(column string, segs []*LoadedSegment, walPaths []walSource, start, end time.Time, service, level, environment string) ([]string, error) {
	seen := make(map[string]struct{})
	params := SearchParams{Start: &start, End: &end, Service: service, Level: level, Env: environment}
	filtered := service != "" || level != "" || environment != ""

	for _, seg := range segs {
		if !filtered {
			for _, v := range seg.Meta.Dicts[column] {
				if v != "" {
					seen[v] = struct{}{}
				}
			}
			continue
		}
		read := dictColumnReader(column)
		err := s.scanSegment(seg, params, func(cols *chunkColumns, rows []int) error {
			values, err := read(cols)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row < len(values) && values[row] != "" {
					seen[values[row]] = struct{}{}
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("distinct: segment scan error", "segment", seg.DirName, "error", err)
			continue
		}
	}

	forEachWALEntry(s.walCache, walPaths, func(e *chunk.Entry) bool {
		if !matchesParams(e, params) {
			return true
		}
		if v := dictColumnValue(e, column); v != "" {
			seen[v] = struct{}{}
		}
		return len(seen) < maxDistinctValues
	})

	return sortedKeys(seen)
}

// dictColumnValue returns an entry's value for a dict-encoded column.
func dictColumnValue(e *chunk.Entry, column string) string {
	switch column {
	case "service":
		return e.Service
	case "level":
		return e.Level
	case "env":
		return e.Env
	case "event_type":
		return e.EventType
	default:
		return ""
	}
}

// sortedKeys returns a set's members in sorted order.
func sortedKeys(set map[string]struct{}) ([]string, error) {
	result := make([]string, 0, len(set))
	for v := range set {
		result = append(result, v)
	}
	sort.Strings(result)
	return result, nil
}

// maxDistinctValues bounds the distinct set collected during a column scan.
const maxDistinctValues = 100000

// scanColumnValue returns the string value of a scannable (non-dict) column for
// an entry, and whether the column is supported for distinct scans.
func scanColumnValue(e *chunk.Entry, column string) (string, bool) {
	switch column {
	case "error_fingerprint":
		return e.ErrorFingerprint, true
	case "error_class":
		return e.ErrorClass, true
	case "user_id":
		return e.UserID, true
	case "tenant_id":
		return e.TenantID, true
	case "trace_id":
		return e.TraceID, true
	case "request_id":
		return e.RequestID, true
	case "path":
		return e.Path, true
	case "handler":
		return e.Handler, true
	case "host":
		return e.Host, true
	default:
		return "", false
	}
}
