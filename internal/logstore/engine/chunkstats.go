package engine

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/index"
)

// Per-chunk skip metadata.
//
// A search used to open and decode every chunk of every segment in its window,
// even when the chunk's own contents proved it could not match: a trace lookup
// over a day decoded the trace_id column of every chunk (tens of thousands of
// unique strings each) to find one row, and a "latest 50" query decoded the
// timestamps of every hour in range to keep fifty rows from the newest one.
//
// Seal now records, per chunk, what is needed to rule a chunk out without
// reading it:
//   - the event-time range of its rows (ChunkMeta.TsRange), which also lets a
//     search visit chunks newest-first and stop once no remaining chunk can
//     beat the page it already has;
//   - the distinct values of the low-cardinality filter columns
//     (ChunkMeta.Values) when there are few of them;
//   - a Bloom filter per high-cardinality exact-match column, in a
//     chunk_NNN.flt sidecar (ChunkMeta.Filters names the columns it holds);
//   - in the same sidecar, a Bloom filter over the chunk's full-text terms
//     (messageTermsFilter), so a rare-term search skips the chunks that cannot
//     hold every query term without opening their inverted index.
//
// Everything is additive: segments sealed before it simply have none of it and
// are scanned as before. Every check answers "may match" whenever the
// metadata is absent or unreadable, so a missing or stale sidecar can only cost
// a scan, never a row.

const (
	// maxChunkValueSet bounds a recorded value set; a column with more distinct
	// values in a chunk records none and is never used to skip it.
	maxChunkValueSet = 64
	// bloomBitsPerValue and bloomHashes give a ~1% false-positive rate.
	bloomBitsPerValue = 10
	bloomHashes       = 7
	bloomMinBits      = 64
	filterMagic       = "OTFL"
	filterVersion     = 1
	// filterCacheColumn keys a chunk's parsed sidecar in the column cache.
	filterCacheColumn = "\x00filters"
)

// chunkValueSetColumns are matched case-insensitively by the column filters.
var chunkValueSetColumns = []string{"level", "service", "env", "event_type", "error_class"}

// chunkBloomColumns are the high-cardinality exact-match filter columns.
var chunkBloomColumns = []string{"trace_id", "request_id", "user_id", "error_fingerprint"}

// messageTermsFilter names the sidecar filter over a chunk's indexed message
// terms. It is not a column, so it never collides with chunkBloomColumns.
const messageTermsFilter = "message_terms"

// entryFilterValue returns e's value for a skip-metadata column.
func entryFilterValue(e *chunk.Entry, col string) string {
	if v := dictColumnValue(e, col); v != "" {
		return v
	}
	v, _ := scanColumnValue(e, col)
	return v
}

// chunkStatsBuilder computes a chunk's skip metadata a row at a time.
type chunkStatsBuilder struct {
	rows   int
	lo, hi int64
	// values tracks each value-set column's distinct values in first-seen
	// order; a column that outgrows maxChunkValueSet is dropped from it.
	values map[string]*valueSet
	// hashes tracks the distinct non-empty values of each Bloom column; a
	// column with a non-ASCII value is dropped from it.
	hashes map[string]map[uint64]struct{}
}

type valueSet struct {
	seen  map[string]struct{}
	order []string
}

func newChunkStatsBuilder() *chunkStatsBuilder {
	b := &chunkStatsBuilder{
		values: make(map[string]*valueSet, len(chunkValueSetColumns)),
		hashes: make(map[string]map[uint64]struct{}, len(chunkBloomColumns)),
	}
	for _, col := range chunkValueSetColumns {
		b.values[col] = &valueSet{seen: make(map[string]struct{})}
	}
	for _, col := range chunkBloomColumns {
		b.hashes[col] = make(map[uint64]struct{})
	}
	return b
}

// add folds one row in. It retains the distinct values of the value-set
// columns while they are few, nothing else.
func (b *chunkStatsBuilder) add(e *chunk.Entry) {
	if b.rows == 0 {
		b.lo, b.hi = e.Ts, e.Ts
	}
	b.lo, b.hi = min(b.lo, e.Ts), max(b.hi, e.Ts)
	b.rows++

	for col, set := range b.values {
		v := entryFilterValue(e, col)
		if _, ok := set.seen[v]; ok {
			continue
		}
		if len(set.order) == maxChunkValueSet {
			delete(b.values, col)
			continue
		}
		set.seen[v] = struct{}{}
		set.order = append(set.order, v)
	}
	for col, hashes := range b.hashes {
		v := entryFilterValue(e, col)
		if v == "" {
			continue
		}
		// Sealed filters match these columns case-insensitively
		// (strings.EqualFold), which ToLower only reproduces for ASCII; a
		// chunk holding any non-ASCII value gets no filter for that column
		// rather than one that could produce a false negative.
		if !isASCII(v) {
			delete(b.hashes, col)
			continue
		}
		hashes[bloomHash(v)] = struct{}{}
	}
}

// finish records the skip metadata in cm and returns the Bloom filters to
// write to the chunk's sidecar.
func (b *chunkStatsBuilder) finish(cm *ChunkMeta) map[string]*bloomFilter {
	if b.rows == 0 {
		return nil
	}
	cm.TsRange = &[2]int64{b.lo, b.hi}

	for _, col := range chunkValueSetColumns {
		if set := b.values[col]; set != nil {
			if cm.Values == nil {
				cm.Values = make(map[string][]string)
			}
			cm.Values[col] = set.order
		}
	}

	filters := make(map[string]*bloomFilter)
	for _, col := range chunkBloomColumns {
		hashes := b.hashes[col]
		if len(hashes) == 0 {
			continue
		}
		f := newBloomFilter(len(hashes))
		for h := range hashes {
			f.addHash(h)
		}
		filters[col] = f
		cm.Filters = append(cm.Filters, col)
	}
	return filters
}

// addTermFilter adds a Bloom filter over the terms an index builder holds.
// Terms are already lowercased by the tokenizer, as query tokens are; a chunk
// with no terms gets no filter.
func addTermFilter(filters map[string]*bloomFilter, cm *ChunkMeta, b *index.Builder) {
	n := b.TermCount()
	if n == 0 {
		return
	}
	f := newBloomFilter(n)
	b.Terms(func(term string) { f.addHash(bloomHash(term)) })
	filters[messageTermsFilter] = f
	cm.Filters = append(cm.Filters, messageTermsFilter)
}

// termsMayMatch reports whether a chunk can hold every one of tokens. The
// inverted index ANDs query terms, so one term the filter rules out rules out
// the chunk.
func termsMayMatch(f *bloomFilter, tokens []string) bool {
	for _, t := range tokens {
		if !f.mayContain(t) {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// bloomFilter is a standard Bloom filter with Kirsch–Mitzenmacher double
// hashing over a 64-bit FNV-1a of the lowercased value.
type bloomFilter struct {
	k     uint8
	nbits uint32
	words []uint64
}

func newBloomFilter(n int) *bloomFilter {
	nbits := max(n*bloomBitsPerValue, bloomMinBits)
	nbits = (nbits + 63) / 64 * 64
	return &bloomFilter{k: bloomHashes, nbits: uint32(nbits), words: make([]uint64, nbits/64)}
}

func bloomHash(v string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(v)))
	return h.Sum64()
}

func (f *bloomFilter) addHash(h uint64) {
	h1, h2 := uint32(h), uint32(h>>32)|1
	for i := uint32(0); i < uint32(f.k); i++ {
		bit := (h1 + i*h2) % f.nbits
		f.words[bit/64] |= 1 << (bit % 64)
	}
}

// mayContain reports whether v may be in the set; false is definitive.
func (f *bloomFilter) mayContain(v string) bool {
	if !isASCII(v) {
		return true
	}
	h := bloomHash(v)
	h1, h2 := uint32(h), uint32(h>>32)|1
	for i := uint32(0); i < uint32(f.k); i++ {
		bit := (h1 + i*h2) % f.nbits
		if f.words[bit/64]&(1<<(bit%64)) == 0 {
			return false
		}
	}
	return true
}

// chunkFilterPath is the sidecar holding a chunk's Bloom filters.
func chunkFilterPath(segDir string, index int) string {
	return filepath.Join(segDir, fmt.Sprintf("chunk_%03d.flt", index))
}

// marshalFilters encodes a sidecar:
// [magic][u16 version][u16 count] then per filter
// [u8 name len][name][u8 k][u32 nbits][u32 words][words × u64].
func marshalFilters(filters map[string]*bloomFilter, order []string) []byte {
	buf := []byte(filterMagic)
	buf = binary.LittleEndian.AppendUint16(buf, filterVersion)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(order)))
	for _, name := range order {
		f := filters[name]
		buf = append(buf, byte(len(name)))
		buf = append(buf, name...)
		buf = append(buf, f.k)
		buf = binary.LittleEndian.AppendUint32(buf, f.nbits)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(f.words)))
		for _, w := range f.words {
			buf = binary.LittleEndian.AppendUint64(buf, w)
		}
	}
	return buf
}

func unmarshalFilters(data []byte) (map[string]*bloomFilter, error) {
	if len(data) < 8 || string(data[:4]) != filterMagic {
		return nil, fmt.Errorf("filter sidecar: bad header")
	}
	if v := binary.LittleEndian.Uint16(data[4:]); v != filterVersion {
		return nil, fmt.Errorf("filter sidecar: unsupported version %d", v)
	}
	count := int(binary.LittleEndian.Uint16(data[6:]))
	off := 8
	out := make(map[string]*bloomFilter, count)
	for range count {
		if off >= len(data) {
			return nil, fmt.Errorf("filter sidecar: truncated")
		}
		n := int(data[off])
		off++
		if off+n+9 > len(data) {
			return nil, fmt.Errorf("filter sidecar: truncated entry")
		}
		name := string(data[off : off+n])
		off += n
		f := &bloomFilter{k: data[off], nbits: binary.LittleEndian.Uint32(data[off+1:])}
		words := int(binary.LittleEndian.Uint32(data[off+5:]))
		off += 9
		if f.k == 0 || f.nbits == 0 || uint64(words)*64 != uint64(f.nbits) || off+words*8 > len(data) {
			return nil, fmt.Errorf("filter sidecar: corrupt filter %q", name)
		}
		f.words = make([]uint64, words)
		for i := range f.words {
			f.words[i] = binary.LittleEndian.Uint64(data[off+i*8:])
		}
		off += words * 8
		out[name] = f
	}
	return out, nil
}

// writeChunkFilters writes a chunk's sidecar durably, before meta.json names it.
func writeChunkFilters(path string, filters map[string]*bloomFilter, order []string) error {
	if len(order) == 0 {
		return nil
	}
	return writeFileSync(path, marshalFilters(filters, order))
}

// loadChunkFilters reads a chunk's sidecar through the column cache.
func (s *Store) loadChunkFilters(path string) (map[string]*bloomFilter, error) {
	key := columnKey{chunkPath: path, column: filterCacheColumn}
	if v, ok := s.columns.get(key); ok {
		if f, ok := v.(map[string]*bloomFilter); ok {
			return f, nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	filters, err := unmarshalFilters(data)
	if err != nil {
		return nil, err
	}
	s.columns.put(key, filters, int64(len(data))+perEntryOverhead)
	return filters, nil
}
