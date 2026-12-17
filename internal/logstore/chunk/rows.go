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
// Only the column blocks holding requested rows are read and decompressed.
// Both the compressed bytes and their decompression go through pooled scratch
// buffers: every value handed back is a copy, so nothing a caller holds
// aliases them.

// readBlock returns the compressed bytes of one column block: a slice of its
// block group, read whole on first use and kept for the rest of the scan, or
// for a column outside the groups a read into buf.
func (r *Reader) readBlock(entry DirectoryEntry, b int, buf *[]byte) ([]byte, error) {
	ext := entry.Blocks[b]
	if r.groups != nil && inGroup(entry.Type) {
		group, err := r.blockGroup(b)
		if err != nil {
			return nil, err
		}
		start := ext.Offset - r.groups[b].Offset
		return group[start : start+uint64(ext.Size)], nil
	}
	if int64(ext.Offset)+int64(ext.Size) > r.size {
		return nil, fmt.Errorf("corrupt chunk: column %q block %d ends past file size %d", entry.Name, b, r.size)
	}
	if cap(*buf) < int(ext.Size) {
		*buf = make([]byte, ext.Size)
	}
	data := (*buf)[:ext.Size]
	if _, err := r.f.ReadAt(data, int64(ext.Offset)); err != nil {
		return nil, fmt.Errorf("read column %s block %d: %w", entry.Name, b, err)
	}
	return data, nil
}

// blockGroup returns block group b's bytes, reading them on first use.
func (r *Reader) blockGroup(b int) ([]byte, error) {
	if buf, ok := r.groupData[b]; ok {
		return *buf, nil
	}
	ext := r.groups[b]
	if int64(ext.Offset)+int64(ext.Size) > r.size {
		return nil, fmt.Errorf("corrupt chunk: block group %d ends past file size %d", b, r.size)
	}
	buf := enc.GetScratch()
	if cap(*buf) < int(ext.Size) {
		*buf = make([]byte, ext.Size)
	}
	*buf = (*buf)[:ext.Size]
	if _, err := r.f.ReadAt(*buf, int64(ext.Offset)); err != nil {
		enc.PutScratch(buf)
		return nil, fmt.Errorf("read block group %d: %w", b, err)
	}
	if r.groupData == nil {
		r.groupData = make(map[int]*[]byte)
	}
	r.groupData[b] = buf
	return *buf, nil
}

// forRowBlocks hands visit each block of a column that holds requested rows:
// the block's compressed bytes, its row count, the requested rows renumbered
// within it, and the position in rows of the first of them. Only those blocks
// are read and decoded. Rows past the chunk's end are skipped, so they read
// as zero values. It reports false when the chunk predates the column.
func forRowBlocks(r *Reader, name string, rows []int, visit func(data []byte, count int, local []int, at int, dec *[]byte) error) (bool, error) {
	for i := 1; i < len(rows); i++ {
		if rows[i] <= rows[i-1] {
			return false, fmt.Errorf("rows must be strictly ascending: %d after %d", rows[i], rows[i-1])
		}
	}
	if len(rows) > 0 && rows[0] < 0 {
		return false, fmt.Errorf("negative row %d", rows[0])
	}
	entry, ok := r.directory[name]
	if !ok {
		return false, nil
	}
	if int64(entry.CompressedSize) > r.size {
		return false, fmt.Errorf("corrupt chunk: column %q size %d exceeds file size %d", name, entry.CompressedSize, r.size)
	}
	raw, dec := enc.GetScratch(), enc.GetScratch()
	defer enc.PutScratch(raw)
	defer enc.PutScratch(dec)
	var local []int
	for k := 0; k < len(rows) && rows[k] < r.EntryCount; {
		b := rows[k] / r.blockRows
		lo, hi := r.blockSpan(b)
		at := k
		local = local[:0]
		for ; k < len(rows) && rows[k] < hi; k++ {
			local = append(local, rows[k]-lo)
		}
		data, err := r.readBlock(entry, b, raw)
		if err != nil {
			return true, err
		}
		if err := visit(data, hi-lo, local, at, dec); err != nil {
			return true, err
		}
	}
	return true, nil
}

// readRowsWith collects one value per requested row from the blocks that
// hold them.
func readRowsWith[T any](r *Reader, name string, rows []int, decode func(data []byte, count int, local []int, dec *[]byte) ([]T, error)) ([]T, error) {
	out := make([]T, len(rows))
	_, err := forRowBlocks(r, name, rows, func(data []byte, count int, local []int, at int, dec *[]byte) error {
		vals, err := decode(data, count, local, dec)
		if err != nil {
			return err
		}
		copy(out[at:at+len(local)], vals)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadDeltaInt64At reads rows of a delta+varint encoded int64 column.
func (r *Reader) ReadDeltaInt64At(name string, rows []int) ([]int64, error) {
	return readRowsWith(r, name, rows, enc.DeltaDecodeAt)
}

// ReadZstdInt64At reads rows of a zstd block encoded int64 column.
func (r *Reader) ReadZstdInt64At(name string, rows []int) ([]int64, error) {
	return readRowsWith(r, name, rows, enc.ZstdBlockDecodeInt64At)
}

// ReadDictBitpackAt reads rows of a dictionary+bitpack encoded string column.
func (r *Reader) ReadDictBitpackAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, rows, func(data []byte, _ int, local []int, _ *[]byte) ([]string, error) {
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
		indices, err := enc.BitpackAt(data[4+dictLen:], local)
		if err != nil {
			return nil, fmt.Errorf("bitpack decode: %w", err)
		}
		out := make([]string, len(local))
		for k, idx := range indices {
			if int(idx) < len(dict) {
				out[k] = dict[idx]
			}
		}
		return out, nil
	})
}

// ReadDictZstdAt reads rows of a dictionary+zstd encoded string column.
func (r *Reader) ReadDictZstdAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, rows, func(data []byte, count int, local []int, dec *[]byte) ([]string, error) {
		out, err := enc.DictLookupAt(data, count, r.lenFormat, local, dec)
		if err != nil {
			return nil, fmt.Errorf("dict unmarshal %s: %w", name, err)
		}
		return out, nil
	})
}

// ReadZstdBlockStringsAt reads rows of a zstd block encoded string column.
func (r *Reader) ReadZstdBlockStringsAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, rows, func(data []byte, count int, local []int, dec *[]byte) ([]string, error) {
		return enc.ZstdBlockDecodeStringsAt(data, count, r.lenFormat, local, dec)
	})
}

// ReadSparseStringsAt reads rows of a sparse+zstd encoded string column.
func (r *Reader) ReadSparseStringsAt(name string, rows []int) ([]string, error) {
	return readRowsWith(r, name, rows, func(data []byte, count int, local []int, dec *[]byte) ([]string, error) {
		return enc.UnsparseStringsAt(data, count, r.lenFormat, local, dec)
	})
}

// SparseInt64Rows is the result of ReadSparseInt64At: a value per requested
// row and whether that row was non-null.
type SparseInt64Rows struct {
	Values  []int64
	Present []bool
}

// ReadSparseInt64At reads rows of a sparse+varint+zstd encoded int64 column.
func (r *Reader) ReadSparseInt64At(name string, rows []int) (SparseInt64Rows, error) {
	out := SparseInt64Rows{Values: make([]int64, len(rows)), Present: make([]bool, len(rows))}
	_, err := forRowBlocks(r, name, rows, func(data []byte, count int, local []int, at int, dec *[]byte) error {
		v, p, err := enc.UnsparseInt64At(data, count, local, dec)
		if err != nil {
			return err
		}
		copy(out.Values[at:], v)
		copy(out.Present[at:], p)
		return nil
	})
	if err != nil {
		return SparseInt64Rows{}, err
	}
	return out, nil
}

// ReadSparseBoolAt reads rows of a sparse bool column.
func (r *Reader) ReadSparseBoolAt(name string, rows []int) ([]*bool, error) {
	return readRowsWith(r, name, rows, func(data []byte, count int, local []int, _ *[]byte) ([]*bool, error) {
		return enc.UnsparseBoolAt(data, count, local)
	})
}

// ReadSparseBytesAt reads rows of a sparse bytes column (body).
func (r *Reader) ReadSparseBytesAt(name string, rows []int) ([][]byte, error) {
	return readRowsWith(r, name, rows, func(data []byte, count int, local []int, dec *[]byte) ([][]byte, error) {
		return enc.UnsparseBytesAt(data, count, local, dec)
	})
}
