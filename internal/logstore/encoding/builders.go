package encoding

import "encoding/binary"

// Incremental column builders.
//
// The slice encoders (SparseStrings, DictEncodeLimit, ...) need a column's
// values materialized first, which made a chunk writer hold every row of the
// chunk as a decoded entry while it encoded. The builders take one value at a
// time and keep only the column's encoded form, so a writer can stream rows
// through. The slice encoders are built on them, so both produce identical
// bytes.

// SparseBuilder accumulates a sparse column of strings, int64s or byte slices
// (one kind per builder) a value at a time.
type SparseBuilder struct {
	bitmap  []byte
	n       int
	nonNull int
	buf     []byte
}

// next records the presence bit of the next value.
func (b *SparseBuilder) next(present bool) {
	if b.n%8 == 0 {
		b.bitmap = append(b.bitmap, 0)
	}
	if present {
		b.bitmap[b.n/8] |= 1 << (b.n % 8)
		b.nonNull++
	}
	b.n++
}

// AddString appends a string value; the empty string is null.
func (b *SparseBuilder) AddString(v string) {
	b.next(v != "")
	if v != "" {
		b.buf = AppendLenString(b.buf, v)
	}
}

// AddInt64 appends an int64 value, or a null when present is false.
func (b *SparseBuilder) AddInt64(v int64, present bool) {
	b.next(present)
	if present {
		b.buf = PutVarint(b.buf, v)
	}
}

// AddBytes appends a byte-slice value; nil is null.
func (b *SparseBuilder) AddBytes(v []byte) {
	b.next(v != nil)
	if v != nil {
		b.buf = binary.LittleEndian.AppendUint32(b.buf, uint32(len(v)))
		b.buf = append(b.buf, v...)
	}
}

// Reset empties the builder for reuse, keeping its buffers.
func (b *SparseBuilder) Reset() {
	b.bitmap, b.buf = b.bitmap[:0], b.buf[:0]
	b.n, b.nonNull = 0, 0
}

// NullCount is how many null values were added.
func (b *SparseBuilder) NullCount() int { return b.n - b.nonNull }

// Encode returns the column in the sparse format.
func (b *SparseBuilder) Encode() []byte {
	return marshalSparse(b.nonNull, b.bitmap, Compress(b.buf))
}

// SparseBoolBuilder accumulates a sparse bool column a value at a time.
type SparseBoolBuilder struct {
	nulls  SparseBuilder
	values []byte
}

// Add appends a value; nil is null.
func (b *SparseBoolBuilder) Add(v *bool) {
	idx := b.nulls.nonNull
	b.nulls.next(v != nil)
	if v == nil {
		return
	}
	if idx%8 == 0 {
		b.values = append(b.values, 0)
	}
	if *v {
		b.values[idx/8] |= 1 << (idx % 8)
	}
}

// Reset empties the builder for reuse, keeping its buffers.
func (b *SparseBoolBuilder) Reset() {
	b.nulls.Reset()
	b.values = b.values[:0]
}

// NullCount is how many null values were added.
func (b *SparseBoolBuilder) NullCount() int { return b.nulls.NullCount() }

// Encode returns the column in the sparse bool format.
func (b *SparseBoolBuilder) Encode() []byte {
	return marshalSparse(b.nulls.nonNull, b.nulls.bitmap, b.values)
}

// DictBuilder dictionary-encodes a string column a value at a time, with
// DictEncodeLimit's semantics: index 0 is the empty string, and once the
// dictionary holds limit entries further new values fold onto index 0. It
// retains each distinct value it is given.
type DictBuilder struct {
	limit   int
	index   map[string]uint16
	dict    []string
	indices []uint16
}

// NewDictBuilder returns a builder capped at limit entries (MaxDictEntries
// when out of range), sized for about sizeHint values.
func NewDictBuilder(limit, sizeHint int) *DictBuilder {
	if limit < 1 || limit > MaxDictEntries {
		limit = MaxDictEntries
	}
	return &DictBuilder{
		limit:   limit,
		index:   map[string]uint16{"": 0},
		dict:    append(make([]string, 0, 16), ""),
		indices: make([]uint16, 0, max(sizeHint, 0)),
	}
}

// Add appends a value.
func (b *DictBuilder) Add(v string) {
	idx, ok := b.index[v]
	if !ok {
		if len(b.dict) >= b.limit {
			b.indices = append(b.indices, 0)
			return
		}
		idx = uint16(len(b.dict))
		b.index[v] = idx
		b.dict = append(b.dict, v)
	}
	b.indices = append(b.indices, idx)
}

// Reset empties the builder for reuse, keeping its buffers. It drops the
// distinct values it retained.
func (b *DictBuilder) Reset() {
	clear(b.index)
	b.index[""] = 0
	clear(b.dict[1:])
	b.dict = b.dict[:1]
	b.indices = b.indices[:0]
}

// Encoded returns the dictionary and per-value indices built so far.
func (b *DictBuilder) Encoded() *DictEncoded {
	return &DictEncoded{Dict: b.dict, Indices: b.indices}
}
