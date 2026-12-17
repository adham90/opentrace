package chunk

import (
	"encoding/binary"
	"fmt"
	"strconv"

	enc "github.com/adham90/opentrace/internal/logstore/encoding"
)

// Builder accumulates a chunk a row at a time and writes it as a column file.
//
// It keeps each column in its encoded-as-you-go form (integers, dictionary
// indices, length-prefixed bytes) rather than the rows themselves, so a seal
// can stream WAL records through it instead of holding the whole chunk as
// decoded entries — a 600-byte struct plus a dozen strings per row. Writer is
// built on it, so both produce identical files.
type Builder struct {
	n    int
	cols []columnBuilder
}

// columnBuilder holds one column; which fields are used depends on its type.
type columnBuilder struct {
	def    ColumnDef
	str    func(*Entry) string
	num    func(*Entry) (int64, bool)
	ints   []int64
	dict   *enc.DictBuilder
	block  []byte
	sparse enc.SparseBuilder
	bools  enc.SparseBoolBuilder
}

// NewBuilder returns an empty builder sized for about sizeHint rows.
func NewBuilder(sizeHint int) *Builder {
	b := &Builder{cols: make([]columnBuilder, len(Schema))}
	for i, def := range Schema {
		c := &b.cols[i]
		c.def = def
		c.str = stringField(def.Name)
		c.num = intField(def.Name)
		switch def.Type {
		case ColDeltaVarint, ColZstdInt64:
			c.ints = make([]int64, 0, sizeHint)
		case ColDictBitpack:
			// Indices are packed into at most 8 bits, so the dictionary must
			// stay within maxBitpackDictEntries; values beyond it fold onto
			// index 0.
			c.dict = enc.NewDictBuilder(maxBitpackDictEntries, sizeHint)
		case ColDictZstd:
			c.dict = enc.NewDictBuilder(enc.MaxDictEntries, sizeHint)
		}
	}
	return b
}

// Len is the number of rows added.
func (b *Builder) Len() int { return b.n }

// Add appends a row. Nothing retains e: values are copied into the columns,
// except distinct dictionary values, which are retained as given.
func (b *Builder) Add(e *Entry) {
	b.n++
	for i := range b.cols {
		c := &b.cols[i]
		switch c.def.Type {
		case ColDeltaVarint, ColZstdInt64:
			v, _ := c.num(e)
			c.ints = append(c.ints, v)
		case ColDictBitpack, ColDictZstd:
			c.dict.Add(c.str(e))
		case ColZstdBlock:
			c.block = enc.AppendLenString(c.block, c.str(e))
		case ColSparseString, ColSparseDictZstd:
			c.sparse.AddString(c.str(e))
		case ColSparseInt64:
			c.sparse.AddInt64(c.num(e))
		case ColSparseBool:
			c.bools.Add(e.NPlusOne)
		case ColSparseBytes:
			var body []byte
			if len(e.Body) > 0 {
				body = e.Body
			}
			c.sparse.AddBytes(body)
		}
	}
}

// WriteFile writes the chunk to path and fsyncs it.
func (b *Builder) WriteFile(path string) error {
	w, err := createChunkFile(path, b.n)
	if err != nil {
		return err
	}
	if err := w.writeColumns(b); err != nil {
		w.f.Close()
		return err
	}
	return w.Close()
}

// encode returns a column's encoded bytes and null count.
func (c *columnBuilder) encode() ([]byte, int, error) {
	switch c.def.Type {
	case ColDeltaVarint:
		return enc.DeltaEncode(c.ints), 0, nil
	case ColZstdInt64:
		return enc.ZstdBlockEncodeInt64(c.ints), 0, nil
	case ColDictBitpack:
		d := c.dict.Encoded()
		bits := enc.BitsNeeded(len(d.Dict))
		indices8 := make([]uint8, len(d.Indices))
		for i, idx := range d.Indices {
			indices8[i] = uint8(idx)
		}
		// Serialize dictionary manually (not DictMarshal — different format)
		dictBuf := serializeDictOnly(d.Dict)
		bitpackBytes := enc.BitpackEncode(indices8, bits)
		// Combine: [4 bytes dict_len] [dict] [bitpack]
		result := binary.LittleEndian.AppendUint32(nil, uint32(len(dictBuf)))
		result = append(result, dictBuf...)
		result = append(result, bitpackBytes...)
		return result, 0, nil
	case ColDictZstd:
		return enc.DictMarshal(c.dict.Encoded()), 0, nil
	case ColZstdBlock:
		return enc.Compress(c.block), 0, nil
	case ColSparseString, ColSparseDictZstd, ColSparseInt64, ColSparseBytes:
		return c.sparse.Encode(), c.sparse.NullCount(), nil
	case ColSparseBool:
		return c.bools.Encode(), c.bools.NullCount(), nil
	default:
		return nil, 0, fmt.Errorf("unknown column type: %d", c.def.Type)
	}
}

// stringField returns the accessor for a string-valued column. Status is
// stored as its decimal string, empty when unset.
func stringField(name string) func(*Entry) string {
	switch name {
	case "level":
		return func(e *Entry) string { return e.Level }
	case "service":
		return func(e *Entry) string { return e.Service }
	case "env":
		return func(e *Entry) string { return e.Env }
	case "version":
		return func(e *Entry) string { return e.Version }
	case "message":
		return func(e *Entry) string { return e.Message }
	case "event_type":
		return func(e *Entry) string { return e.EventType }
	case "trace_id":
		return func(e *Entry) string { return e.TraceID }
	case "span_id":
		return func(e *Entry) string { return e.SpanID }
	case "parent_span_id":
		return func(e *Entry) string { return e.ParentSpanID }
	case "request_id":
		return func(e *Entry) string { return e.RequestID }
	case "user_id":
		return func(e *Entry) string { return e.UserID }
	case "tenant_id":
		return func(e *Entry) string { return e.TenantID }
	case "session_id":
		return func(e *Entry) string { return e.SessionID }
	case "method":
		return func(e *Entry) string { return e.Method }
	case "path":
		return func(e *Entry) string { return e.Path }
	case "status":
		return func(e *Entry) string {
			if e.Status > 0 {
				return strconv.Itoa(e.Status)
			}
			return ""
		}
	case "host":
		return func(e *Entry) string { return e.Host }
	case "kind":
		return func(e *Entry) string { return e.Kind }
	case "route":
		return func(e *Entry) string { return e.Route }
	case "handler":
		return func(e *Entry) string { return e.Handler }
	case "error_class":
		return func(e *Entry) string { return e.ErrorClass }
	case "error_message":
		return func(e *Entry) string { return e.ErrorMessage }
	case "source_file":
		return func(e *Entry) string { return e.SourceFile }
	case "error_fingerprint":
		return func(e *Entry) string { return e.ErrorFingerprint }
	case "job_class":
		return func(e *Entry) string { return e.JobClass }
	case "job_queue":
		return func(e *Entry) string { return e.JobQueue }
	case "job_id":
		return func(e *Entry) string { return e.JobID }
	default:
		return func(*Entry) string { return "" }
	}
}

// positive reports an optional integer column's value; zero and negative
// values are null.
func positive(v int) (int64, bool) { return int64(v), v > 0 }

// intField returns the accessor for an integer column: always present for
// id, ts and received_at, null when not positive for the optional ones.
func intField(name string) func(*Entry) (int64, bool) {
	switch name {
	case "id":
		return func(e *Entry) (int64, bool) { return e.ID, true }
	case "ts":
		return func(e *Entry) (int64, bool) { return e.Ts, true }
	case "received_at":
		return func(e *Entry) (int64, bool) { return e.ReceivedAt, true }
	case "duration_ms":
		return func(e *Entry) (int64, bool) { return positive(e.DurationMs) }
	case "db_ms":
		return func(e *Entry) (int64, bool) { return positive(e.DbMs) }
	case "db_count":
		return func(e *Entry) (int64, bool) { return positive(e.DbCount) }
	case "slow_queries":
		return func(e *Entry) (int64, bool) { return positive(e.SlowQueries) }
	case "dup_queries":
		return func(e *Entry) (int64, bool) { return positive(e.DupQueries) }
	case "source_line":
		return func(e *Entry) (int64, bool) { return positive(e.SourceLine) }
	case "cache_ms":
		return func(e *Entry) (int64, bool) { return positive(e.CacheMs) }
	case "cache_hits":
		return func(e *Entry) (int64, bool) { return positive(e.CacheHits) }
	case "cache_misses":
		return func(e *Entry) (int64, bool) { return positive(e.CacheMisses) }
	case "ext_ms":
		return func(e *Entry) (int64, bool) { return positive(e.ExtMs) }
	case "ext_count":
		return func(e *Entry) (int64, bool) { return positive(e.ExtCount) }
	case "render_ms":
		return func(e *Entry) (int64, bool) { return positive(e.RenderMs) }
	case "alloc_count":
		return func(e *Entry) (int64, bool) { return positive(e.AllocCount) }
	case "mem_delta_mb":
		return func(e *Entry) (int64, bool) { return positive(e.MemDeltaMb) }
	case "queue_ms":
		return func(e *Entry) (int64, bool) { return positive(e.QueueMs) }
	default:
		return func(*Entry) (int64, bool) { return 0, false }
	}
}
