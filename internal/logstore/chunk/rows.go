package chunk

import (
	"encoding/binary"
	"fmt"

	enc "github.com/adham90/opentrace/internal/logstore/encoding"
)

// Row-selective column reads. Each returns one value per requested row, in
// the order of rows, which must be sorted ascending and unique. A column the
// chunk predates reads as zero values, like the whole-column readers.
//
// Both the compressed bytes and their decompression go through pooled scratch
// buffers: every value handed back is a copy, so nothing a caller holds
// aliases them.

// readColumnRawInto is readColumnRaw reading into a reusable buffer.
func (r *Reader) readColumnRawInto(name string, buf *[]byte) ([]byte, error) {
	entry, ok := r.directory[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrColumnMissing, name)
	}
	if int64(entry.CompressedSize) > r.size {
		return nil, fmt.Errorf("corrupt chunk: column %q size %d exceeds file size %d", name, entry.CompressedSize, r.size)
	}
	n := int(entry.CompressedSize)
	if cap(*buf) < n {
		*buf = make([]byte, n)
	}
	data := (*buf)[:n]
	if _, err := r.f.ReadAt(data, int64(entry.Offset)); err != nil {
		return nil, fmt.Errorf("read column %s at offset %d: %w", name, entry.Offset, err)
	}
	return data, nil
}

// readRowsWith reads a column's raw bytes into scratch and hands them to
// decode with a second scratch buffer for the decompression. missing produces
// the schema-evolution answer for an absent column.
func readRowsWith[T any](r *Reader, name string, decode func(data []byte, dec *[]byte) (T, error), missing func() T) (T, error) {
	raw, dec := enc.GetScratch(), enc.GetScratch()
	defer enc.PutScratch(raw)
	defer enc.PutScratch(dec)
	data, err := r.readColumnRawInto(name, raw)
	if err != nil {
		if missingColumn(err) {
			return missing(), nil
		}
		var zero T
		return zero, err
	}
	return decode(data, dec)
}

// ReadDeltaInt64At reads rows of a delta+varint encoded int64 column.
func (r *Reader) ReadDeltaInt64At(name string, rows []int) ([]int64, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([]int64, error) {
		return enc.DeltaDecodeAt(data, r.EntryCount, rows, dec)
	}, func() []int64 { return make([]int64, len(rows)) })
}

// ReadZstdInt64At reads rows of a zstd block encoded int64 column.
func (r *Reader) ReadZstdInt64At(name string, rows []int) ([]int64, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([]int64, error) {
		return enc.ZstdBlockDecodeInt64At(data, r.EntryCount, rows, dec)
	}, func() []int64 { return make([]int64, len(rows)) })
}

// ReadDictBitpackAt reads rows of a dictionary+bitpack encoded string column.
func (r *Reader) ReadDictBitpackAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, func(data []byte, _ *[]byte) ([]string, error) {
		if len(data) < 4 {
			return nil, fmt.Errorf("dict+bitpack data too short")
		}
		dictLen := int(binary.LittleEndian.Uint32(data[:4]))
		if 4+dictLen > len(data) {
			return nil, fmt.Errorf("dict+bitpack: dict overflows data")
		}
		dict, err := deserializeDictOnly(data[4:4+dictLen], r.lenFormat)
		if err != nil {
			return nil, fmt.Errorf("dict parse: %w", err)
		}
		indices, err := enc.BitpackAt(data[4+dictLen:], rows)
		if err != nil {
			return nil, fmt.Errorf("bitpack decode: %w", err)
		}
		out := make([]string, len(rows))
		for k, idx := range indices {
			if int(idx) < len(dict) {
				out[k] = dict[idx]
			}
		}
		return out, nil
	}, func() []string { return make([]string, len(rows)) })
}

// ReadDictZstdAt reads rows of a dictionary+zstd encoded string column.
func (r *Reader) ReadDictZstdAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([]string, error) {
		out, err := enc.DictLookupAt(data, r.EntryCount, r.lenFormat, rows, dec)
		if err != nil {
			return nil, fmt.Errorf("dict unmarshal %s: %w", name, err)
		}
		return out, nil
	}, func() []string { return make([]string, len(rows)) })
}

// ReadZstdBlockStringsAt reads rows of a zstd block encoded string column.
func (r *Reader) ReadZstdBlockStringsAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([]string, error) {
		return enc.ZstdBlockDecodeStringsAt(data, r.EntryCount, r.lenFormat, rows, dec)
	}, func() []string { return make([]string, len(rows)) })
}

// ReadSparseStringsAt reads rows of a sparse+zstd encoded string column.
func (r *Reader) ReadSparseStringsAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([]string, error) {
		return enc.UnsparseStringsAt(data, r.EntryCount, r.lenFormat, rows, dec)
	}, func() []string { return make([]string, len(rows)) })
}

// SparseInt64Rows is the result of ReadSparseInt64At: a value per requested
// row and whether that row was non-null.
type SparseInt64Rows struct {
	Values  []int64
	Present []bool
}

// ReadSparseInt64At reads rows of a sparse+varint+zstd encoded int64 column.
func (r *Reader) ReadSparseInt64At(name string, rows []int) (SparseInt64Rows, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) (SparseInt64Rows, error) {
		v, p, err := enc.UnsparseInt64At(data, r.EntryCount, rows, dec)
		return SparseInt64Rows{Values: v, Present: p}, err
	}, func() SparseInt64Rows {
		return SparseInt64Rows{Values: make([]int64, len(rows)), Present: make([]bool, len(rows))}
	})
}

// ReadSparseBoolAt reads rows of a sparse bool column.
func (r *Reader) ReadSparseBoolAt(name string, rows []int) ([]*bool, error) {
	return readRowsWith(r, name, func(data []byte, _ *[]byte) ([]*bool, error) {
		return enc.UnsparseBoolAt(data, r.EntryCount, rows)
	}, func() []*bool { return make([]*bool, len(rows)) })
}

// ReadSparseBytesAt reads rows of a sparse bytes column (body).
func (r *Reader) ReadSparseBytesAt(name string, rows []int) ([][]byte, error) {
	return readRowsWith(r, name, func(data []byte, dec *[]byte) ([][]byte, error) {
		return enc.UnsparseBytesAt(data, r.EntryCount, rows, dec)
	}, func() [][]byte { return make([][]byte, len(rows)) })
}
