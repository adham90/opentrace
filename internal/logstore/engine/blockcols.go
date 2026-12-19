package engine

import (
	"fmt"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// Block-granular column access for filters.
//
// A sealed chunk's columns are stored in blocks (chunk format v3), so a filter
// over a few rows — an ID lookup narrowed to one block, a full-text hit, the
// rows that survived an earlier filter — needs only the blocks holding them.
// Decoding the whole column instead cost ~2ms per high-cardinality column per
// chunk, which was most of an ID lookup's latency.
//
// A filter over most of a chunk still decodes the whole column through the
// shared cache, where the next query reuses it.

// colValues is a column's values for a row set: a full decoding indexed by
// row, or one value per row of the set, in order.
type colValues[T any] struct {
	full    []T
	aligned []T
	isRows  bool
}

// at returns the value of the k-th row of the set, which is row.
func (v colValues[T]) at(k, row int) (T, bool) {
	if v.isRows {
		return v.aligned[k], true
	}
	if row >= 0 && row < len(v.full) {
		return v.full[row], true
	}
	var zero T
	return zero, false
}

// fewBlocks reports whether rows touch at most half the chunk's blocks, so
// decoding just those beats decoding (and caching) the whole column.
func (c *chunkColumns) fewBlocks(rows []int) bool {
	blocks := c.r.Blocks()
	if blocks < 2 {
		return false
	}
	per := c.r.BlockRows()
	touched, last := 0, -1
	for _, row := range rows {
		if b := row / per; b != last {
			touched++
			last = b
			if touched*2 > blocks {
				return false
			}
		}
	}
	return true
}

// valuesFor returns name's values for rows: from a full decoding this scan or
// the shared cache already holds, from just the blocks holding rows when they
// are few, or else from a full decoding that is then cached. rows must be
// sorted ascending and unique.
func valuesFor[T any](c *chunkColumns, memo map[string][]T, name string, rows []int,
	whole func(string) ([]T, error), at func(string, []int) ([]T, error), sizeOf func([]T) int64,
) (colValues[T], error) {
	if full, ok, err := fullColumn(c, memo, name); err != nil {
		return colValues[T]{}, err
	} else if ok {
		return colValues[T]{full: full}, nil
	}
	if c.fewBlocks(rows) {
		vals, err := at(name, rows)
		if err != nil {
			return colValues[T]{}, err
		}
		return colValues[T]{aligned: vals, isRows: true}, nil
	}
	full, err := memoColumn(c, memo, name, whole, sizeOf)
	if err != nil {
		return colValues[T]{}, err
	}
	return colValues[T]{full: full}, nil
}

func (c *chunkColumns) tsFor(rows []int) (colValues[int64], error) {
	return valuesFor(c, c.ints, "ts", rows, c.r.ReadZstdInt64, c.r.ReadZstdInt64At, sizeOfInt64s)
}

func (c *chunkColumns) idsFor(rows []int) (colValues[int64], error) {
	return valuesFor(c, c.ints, "id", rows, c.r.ReadDeltaInt64, c.r.ReadDeltaInt64At, sizeOfInt64s)
}

func (c *chunkColumns) sparseStringsFor(name string, rows []int) (colValues[string], error) {
	return valuesFor(c, c.strs, name, rows, c.r.ReadSparseStrings, c.r.ReadSparseStringsAt, sizeOfStrings)
}

// dictStringsFor reads a dictionary-encoded column with the reader its type
// needs.
func (c *chunkColumns) dictStringsFor(name string, rows []int) (colValues[string], error) {
	switch getColumnType(name) {
	case chunk.ColDictBitpack:
		return valuesFor(c, c.strs, name, rows, c.r.ReadDictBitpack, c.r.ReadDictBitpackAt, sizeOfStrings)
	case chunk.ColDictZstd:
		return valuesFor(c, c.strs, name, rows, c.r.ReadDictZstd, c.r.ReadDictZstdAt, sizeOfStrings)
	default:
		return colValues[string]{}, fmt.Errorf("column %s is not dictionary-encoded", name)
	}
}

func (c *chunkColumns) sparseInt64For(name string, rows []int) (colValues[*int64], error) {
	return valuesFor(c, c.optInts, name, rows, c.r.ReadSparseInt64, func(name string, rows []int) ([]*int64, error) {
		got, err := c.r.ReadSparseInt64At(name, rows)
		if err != nil {
			return nil, err
		}
		out := make([]*int64, len(rows))
		for k, present := range got.Present {
			if present {
				out[k] = &got.Values[k]
			}
		}
		return out, nil
	}, sizeOfOptInt64s)
}

func (c *chunkColumns) sparseBoolFor(name string, rows []int) (colValues[*bool], error) {
	return valuesFor(c, c.bools, name, rows, c.r.ReadSparseBool, c.r.ReadSparseBoolAt, sizeOfBools)
}

// keepRowsBy filters rows in place by a predicate over each row's position in
// the set and its number.
func keepRowsBy(rows []int, keep func(k, row int) bool) []int {
	out := rows[:0]
	for k, row := range rows {
		if keep(k, row) {
			out = append(out, row)
		}
	}
	return out
}
