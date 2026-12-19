package encoding

import (
	"encoding/binary"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// Row-selective decoders.
//
// The whole-column decoders above build one Go value per row: a []string of
// 50k headers plus a copy of every string, a *int64 per non-null integer. A
// query that returns fifty rows paid that for every column it projected, so a
// 50-row search over a sealed hour allocated over a hundred megabytes, almost
// all of it garbage the moment the page was built.
//
// The *At variants decode the same bytes but keep only the requested rows. The
// decompression still has to run (a zstd frame is not seekable), but it lands
// in a pooled scratch buffer and the per-row walk allocates nothing for rows
// that are skipped. rows must be sorted ascending and unique; a row at or past
// count yields the zero value, matching the whole-column decoders' treatment of
// a short column.

// Scratch buffers are kept on a small fixed free list rather than in a
// sync.Pool: a pool is emptied by every second GC, so under steady query load
// each decode re-allocated a buffer the size of the column it decompressed —
// allocation proportional to the chunk for a fifty-row answer, the cost the
// row-selective path exists to avoid. The list bounds what is retained:
// scratchFreeSlots buffers of at most maxPooledScratch bytes each, and larger
// buffers (an hour of large bodies) are simply dropped after use.
//
// Block-granular chunks decode many small blocks (a column block of a few
// thousand rows is tens to hundreds of KB) from several scans at once, so
// buffers up to smallScratch get a second, larger list of their own: with
// only the big list, concurrent block reads kept missing it and allocated a
// fresh buffer per block. Its bound is smallScratchSlots × smallScratch.
const (
	maxPooledScratch  = 4 << 20
	scratchFreeSlots  = 8
	smallScratch      = 512 << 10
	smallScratchSlots = 32
)

var (
	scratchFree      = make(chan *[]byte, scratchFreeSlots)
	smallScratchFree = make(chan *[]byte, smallScratchSlots)
)

// GetScratch returns a reusable byte buffer. Release it with PutScratch.
func GetScratch() *[]byte {
	select {
	case b := <-smallScratchFree:
		return b
	default:
	}
	select {
	case b := <-scratchFree:
		return b
	default:
		return new([]byte)
	}
}

// PutScratch returns a buffer from GetScratch for reuse.
func PutScratch(b *[]byte) {
	if b == nil || cap(*b) > maxPooledScratch {
		return
	}
	*b = (*b)[:0]
	free := scratchFree
	if cap(*b) <= smallScratch {
		free = smallScratchFree
	}
	select {
	case free <- b:
	default:
	}
}

// decompressScratch is DecompressBounded decoding into a pooled buffer. The
// returned slice aliases the scratch and is valid until it is released.
func decompressScratch(src []byte, maxDecoded int, scratch *[]byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if maxDecoded <= 0 || maxDecoded > MaxBlockBytes {
		maxDecoded = MaxBlockBytes
	}
	var h zstd.Header
	if err := h.Decode(src); err == nil && h.HasFCS && h.FrameContentSize > uint64(maxDecoded) {
		return nil, fmt.Errorf("zstd: declared decoded size %d exceeds ceiling %d", h.FrameContentSize, maxDecoded)
	}
	if h.HasFCS && uint64(cap(*scratch)) < h.FrameContentSize {
		// Size the buffer once instead of letting the decoder grow it.
		*scratch = make([]byte, 0, h.FrameContentSize)
	}
	out, err := boundedDecoder(maxDecoded).DecodeAll(src, (*scratch)[:0])
	if err != nil {
		return nil, fmt.Errorf("zstd decode (ceiling %d): %w", maxDecoded, err)
	}
	*scratch = out
	return out, nil
}

// checkRows rejects an unsorted or duplicated row list; the walks below rely
// on visiting rows in order.
func checkRows(rows []int) error {
	for i := 1; i < len(rows); i++ {
		if rows[i] <= rows[i-1] {
			return fmt.Errorf("rows must be strictly ascending: %d after %d", rows[i], rows[i-1])
		}
	}
	if len(rows) > 0 && rows[0] < 0 {
		return fmt.Errorf("negative row %d", rows[0])
	}
	return nil
}

// presentRows walks a sparse column's null bitmap and calls visit for every
// non-null row up to the last requested one, telling it whether that row was
// requested and at which position. It is the shared skeleton of the sparse
// decoders: they only differ in how one value is read or skipped.
func presentRows(bitmap []byte, count int, rows []int, visit func(row, at int, want bool) error) error {
	k := 0
	for row := 0; row < count && k < len(rows); row++ {
		want := row == rows[k]
		if getBit(bitmap, row) {
			if err := visit(row, k, want); err != nil {
				return err
			}
		}
		if want {
			k++
		}
	}
	return nil
}

// UnsparseStringsAt is UnsparseStrings for the given rows only.
func UnsparseStringsAt(data []byte, count int, f LenFormat, rows []int, scratch *[]byte) ([]string, error) {
	if err := checkRows(rows); err != nil {
		return nil, err
	}
	nonNullCount, bitmap, compressed, err := unmarshalSparse(data)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	if nonNullCount == 0 || len(rows) == 0 {
		return out, nil
	}
	raw, err := decompressScratch(compressed, DecodeCeiling(count, MaxColumnValueBytes+MaxLenFramingBytes), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress sparse strings: %w", err)
	}
	offset := 0
	err = presentRows(bitmap, count, rows, func(row, at int, want bool) error {
		v, next, rerr := f.ReadValue(raw, offset)
		if rerr != nil {
			return fmt.Errorf("sparse string %d: %w", row, rerr)
		}
		offset = next
		if want {
			out[at] = string(v)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UnsparseInt64At is UnsparseInt64 for the given rows only. A null row is
// reported as absent in present.
func UnsparseInt64At(data []byte, count int, rows []int, scratch *[]byte) (values []int64, present []bool, err error) {
	if err := checkRows(rows); err != nil {
		return nil, nil, err
	}
	nonNullCount, bitmap, compressed, err := unmarshalSparse(data)
	if err != nil {
		return nil, nil, err
	}
	values, present = make([]int64, len(rows)), make([]bool, len(rows))
	if nonNullCount == 0 || len(rows) == 0 {
		return values, present, nil
	}
	raw, err := decompressScratch(compressed, DecodeCeiling(count, MaxVarintBytes), scratch)
	if err != nil {
		return nil, nil, fmt.Errorf("decompress sparse int64: %w", err)
	}
	offset := 0
	err = presentRows(bitmap, count, rows, func(row, at int, want bool) error {
		if offset >= len(raw) {
			return fmt.Errorf("sparse int64 %d: truncated at offset %d", row, offset)
		}
		v, n := binary.Varint(raw[offset:])
		if n <= 0 {
			return fmt.Errorf("sparse int64 %d: invalid varint", row)
		}
		offset += n
		if want {
			values[at], present[at] = v, true
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return values, present, nil
}

// UnsparseBoolAt is UnsparseBool for the given rows only.
func UnsparseBoolAt(data []byte, count int, rows []int) ([]*bool, error) {
	if err := checkRows(rows); err != nil {
		return nil, err
	}
	_, nullBitmap, valueBitmap, err := unmarshalSparse(data)
	if err != nil {
		return nil, err
	}
	out := make([]*bool, len(rows))
	idx := 0
	err = presentRows(nullBitmap, count, rows, func(_, at int, want bool) error {
		if want {
			v := getBit(valueBitmap, idx)
			out[at] = &v
		}
		idx++
		return nil
	})
	return out, err
}

// UnsparseBytesAt is UnsparseBytes for the given rows only. Returned values are
// copies and do not alias the scratch buffer.
func UnsparseBytesAt(data []byte, count int, rows []int, scratch *[]byte) ([][]byte, error) {
	if err := checkRows(rows); err != nil {
		return nil, err
	}
	nonNullCount, bitmap, compressed, err := unmarshalSparse(data)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(rows))
	if nonNullCount == 0 || len(rows) == 0 {
		return out, nil
	}
	raw, err := decompressScratch(compressed, DecodeCeiling(count, MaxColumnValueBytes+MaxLenFramingBytes), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress sparse bytes: %w", err)
	}
	offset := 0
	err = presentRows(bitmap, count, rows, func(row, at int, want bool) error {
		if offset+4 > len(raw) {
			return fmt.Errorf("sparse bytes %d: truncated length", row)
		}
		n := int(binary.LittleEndian.Uint32(raw[offset:]))
		offset += 4
		if n < 0 || offset+n > len(raw) {
			return fmt.Errorf("sparse bytes %d: truncated data", row)
		}
		if want {
			out[at] = append([]byte(nil), raw[offset:offset+n]...)
		}
		offset += n
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ZstdBlockDecodeStringsAt is ZstdBlockDecodeStrings for the given rows only.
func ZstdBlockDecodeStringsAt(data []byte, count int, f LenFormat, rows []int, scratch *[]byte) ([]string, error) {
	if err := checkRows(rows); err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	raw, err := decompressScratch(data, DecodeCeiling(count, MaxColumnValueBytes+MaxLenFramingBytes), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress zstd block strings: %w", err)
	}
	offset, k := 0, 0
	for row := 0; row < count && k < len(rows); row++ {
		v, next, rerr := f.ReadValue(raw, offset)
		if rerr != nil {
			return nil, fmt.Errorf("zstd block string %d: %w", row, rerr)
		}
		offset = next
		if row == rows[k] {
			out[k] = string(v)
			k++
		}
	}
	return out, nil
}

// ZstdBlockDecodeInt64At is ZstdBlockDecodeInt64 for the given rows only.
func ZstdBlockDecodeInt64At(data []byte, count int, rows []int, scratch *[]byte) ([]int64, error) {
	out := make([]int64, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	raw, err := decompressScratch(data, DecodeCeiling(count, 8), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress zstd block int64: %w", err)
	}
	for k, row := range rows {
		if row >= 0 && row < count && row*8+8 <= len(raw) {
			out[k] = int64(binary.LittleEndian.Uint64(raw[row*8:]))
		}
	}
	return out, nil
}

// DeltaDecodeAt is DeltaDecode for the given rows only. Deltas are cumulative,
// so the walk still visits every row up to the last one requested.
func DeltaDecodeAt(data []byte, count int, rows []int, scratch *[]byte) ([]int64, error) {
	if err := checkRows(rows); err != nil {
		return nil, err
	}
	if len(data) < 8 {
		return nil, fmt.Errorf("delta data too short: %d bytes", len(data))
	}
	out := make([]int64, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	prev := int64(binary.LittleEndian.Uint64(data[:8]))
	raw, err := decompressScratch(data[8:], DecodeCeiling(count, MaxVarintBytes), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress delta: %w", err)
	}
	offset, k := 0, 0
	for row := 0; row < count && k < len(rows) && offset < len(raw); row++ {
		encoded, n := binary.Uvarint(raw[offset:])
		if n <= 0 {
			return nil, fmt.Errorf("invalid delta varint at offset %d", offset)
		}
		prev += ZigZagDecode(encoded)
		offset += n
		if row == rows[k] {
			out[k] = prev
			k++
		}
	}
	return out, nil
}

// DictLookupAt is DictUnmarshal + DictLookup for the given rows only.
func DictLookupAt(data []byte, count int, f LenFormat, rows []int, scratch *[]byte) ([]string, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("dict data too short: %d bytes", len(data))
	}
	dictSize := int(binary.LittleEndian.Uint32(data[:4]))
	if 4+dictSize > len(data) {
		return nil, fmt.Errorf("dict size %d exceeds data length %d", dictSize, len(data))
	}
	dict, err := readDictEntries(data[4:4+dictSize], f)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	rawIdx, err := decompressScratch(data[4+dictSize:], DecodeCeiling(count, 2), scratch)
	if err != nil {
		return nil, fmt.Errorf("decompress dict indices: %w", err)
	}
	for k, row := range rows {
		if row < 0 || row >= count || row*2+1 >= len(rawIdx) {
			continue
		}
		if idx := int(binary.LittleEndian.Uint16(rawIdx[row*2:])); idx < len(dict) {
			out[k] = dict[idx]
		}
	}
	return out, nil
}

// readDictEntries parses [2 bytes count][length-prefixed entries].
func readDictEntries(buf []byte, f LenFormat) ([]string, error) {
	if len(buf) < 2 {
		return nil, fmt.Errorf("dict buffer too short")
	}
	n := int(binary.LittleEndian.Uint16(buf[:2]))
	offset := 2
	dict := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var s string
		var err error
		if s, offset, err = f.ReadString(buf, offset); err != nil {
			return nil, fmt.Errorf("dict entry %d: %w", i, err)
		}
		dict = append(dict, s)
	}
	return dict, nil
}

// BitpackAt returns the packed indices at the given rows. Rows past the
// encoded count read as zero, like a short column.
func BitpackAt(data []byte, rows []int) ([]uint8, error) {
	if len(data) < 5 {
		return nil, fmt.Errorf("bitpack data too short: %d bytes", len(data))
	}
	bits := int(data[0])
	if bits < 1 || bits > 8 {
		return nil, fmt.Errorf("bitpack: invalid bitsPerValue %d", bits)
	}
	count := int(binary.LittleEndian.Uint32(data[1:5]))
	packed := data[5:]
	mask := uint8((1 << bits) - 1)
	out := make([]uint8, len(rows))
	for k, row := range rows {
		if row < 0 || row >= count {
			continue
		}
		bitPos := row * bits
		byteIdx, bitOffset := bitPos/8, bitPos%8
		if byteIdx >= len(packed) {
			continue
		}
		val := packed[byteIdx] >> bitOffset
		if bitOffset+bits > 8 && byteIdx+1 < len(packed) {
			val |= packed[byteIdx+1] << (8 - bitOffset)
		}
		out[k] = val & mask
	}
	return out, nil
}
