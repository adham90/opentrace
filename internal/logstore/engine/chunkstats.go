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
// The ID columns (chunkBlockBloomColumns) get their filter partitioned by
// column block: one small Bloom filter per block of the chunk file. A chunk
// may hold a value when any block may, and an ID lookup that gets past that
// decodes only the blocks whose filter admits the value — one block of each
// column instead of the whole chunk.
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
	// blockBloomBitsPerValue and blockBloomHashes size each block's filter of
	// a partitioned column. A chunk-level probe asks every block, so the
	// per-block rate is set low (~0.05%): a full 50k-row chunk of 49 blocks
	// then admits an absent ID ~2% of the time, against ~1% for the single
	// filter it replaces, and an admitted chunk costs one small block decode.
	blockBloomBitsPerValue = 16
	blockBloomHashes       = 11
	filterMagic            = "OTFL"
	filterVersion          = 2
	filterKindWhole        = 0
	filterKindBlocks       = 1
	// filterCacheColumn keys a chunk's parsed sidecar in the column cache.
	filterCacheColumn = "\x00filters"
	// layoutCacheColumn keys a chunk file's parsed directory there.
	layoutCacheColumn = "\x00layout"
)

// chunkValueSetColumns are matched case-insensitively by the column filters.
var chunkValueSetColumns = []string{"level", "service", "env", "event_type", "error_class"}

// chunkBloomColumns are the high-cardinality exact-match filter columns.
var chunkBloomColumns = []string{"trace_id", "request_id", "user_id", "error_fingerprint"}

// chunkBlockBloomColumns are the chunkBloomColumns whose filter is partitioned
// by column block: near-unique IDs, looked up to find one or a few rows.
var chunkBlockBloomColumns = map[string]bool{"trace_id": true, "request_id": true}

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
	// blooms tracks the distinct non-empty values of each Bloom column; a
	// column with a non-ASCII value is dropped from it.
	blooms map[string]*bloomBuilder
}

type valueSet struct {
	seen  map[string]struct{}
	order []string
}

// newChunkStatsBuilder returns a builder for a chunk whose column blocks hold
// blockRows rows, which the partitioned filters follow.
func newChunkStatsBuilder(blockRows int) *chunkStatsBuilder {
	b := &chunkStatsBuilder{
		values: make(map[string]*valueSet, len(chunkValueSetColumns)),
		blooms: make(map[string]*bloomBuilder, len(chunkBloomColumns)),
	}
	for _, col := range chunkValueSetColumns {
		b.values[col] = &valueSet{seen: make(map[string]struct{})}
	}
	for _, col := range chunkBloomColumns {
		if chunkBlockBloomColumns[col] {
			b.blooms[col] = newBloomBuilder(blockRows)
		} else {
			b.blooms[col] = newBloomBuilder(0)
		}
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
	for col, f := range b.blooms {
		if !f.add(entryFilterValue(e, col)) {
			delete(b.blooms, col)
		}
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
		bb := b.blooms[col]
		if bb == nil {
			continue
		}
		if f := bb.finish(); f != nil {
			filters[col] = f
			cm.Filters = append(cm.Filters, col)
		}
	}
	return filters
}

// bloomBuilder collects one column's filter a value at a time: a single
// filter over the chunk, or with blockRows set, one per column block of
// blockRows rows.
type bloomBuilder struct {
	blockRows int
	rows      int
	// hashes holds the distinct value hashes of the chunk, or of the open
	// block of a partitioned filter.
	hashes map[uint64]struct{}
	blocks []*bloomFilter
	found  bool
}

func newBloomBuilder(blockRows int) *bloomBuilder {
	return &bloomBuilder{blockRows: max(blockRows, 0), hashes: make(map[uint64]struct{})}
}

// add folds in the next row's value; empty is no value. It reports false
// when the value rules out a filter for the column: sealed filters match
// these columns case-insensitively (strings.EqualFold), which ToLower only
// reproduces for ASCII, so a chunk holding any non-ASCII value gets no filter
// for that column rather than one that could produce a false negative.
func (b *bloomBuilder) add(v string) bool {
	if b.blockRows > 0 && b.rows > 0 && b.rows%b.blockRows == 0 {
		b.closeBlock()
	}
	b.rows++
	if v == "" {
		return true
	}
	if !isASCII(v) {
		return false
	}
	b.hashes[bloomHash(v)] = struct{}{}
	return true
}

// closeBlock ends a partitioned filter's open block; a block holding no
// value gets a nil filter.
func (b *bloomBuilder) closeBlock() {
	var f *bloomFilter
	if len(b.hashes) > 0 {
		b.found = true
		f = newSizedBloomFilter(len(b.hashes), blockBloomBitsPerValue, blockBloomHashes)
		for h := range b.hashes {
			f.addHash(h)
		}
		clear(b.hashes)
	}
	b.blocks = append(b.blocks, f)
}

// finish returns the filter, or nil when the column held no value.
func (b *bloomBuilder) finish() *bloomFilter {
	if b.blockRows == 0 {
		if len(b.hashes) == 0 {
			return nil
		}
		f := newBloomFilter(len(b.hashes))
		for h := range b.hashes {
			f.addHash(h)
		}
		return f
	}
	if b.rows == 0 {
		return nil
	}
	b.closeBlock()
	if !b.found {
		return nil
	}
	return &bloomFilter{blockRows: b.blockRows, blocks: b.blocks}
}

// chunkBlockBloom builds col's filter over entries partitioned into one
// filter per block of blockRows rows (a single filter when blockRows is below
// one), or nil when col holds no value or a non-ASCII one.
func chunkBlockBloom(entries []chunk.Entry, col string, blockRows int) *bloomFilter {
	b := newBloomBuilder(blockRows)
	for i := range entries {
		if !b.add(entryFilterValue(&entries[i], col)) {
			return nil
		}
	}
	return b.finish()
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
// hashing over a mixed 64-bit FNV-1a of the lowercased value — or, when blocks is
// set, a partitioned filter: one such filter per blockRows rows of the chunk,
// nil for a block holding no value.
type bloomFilter struct {
	k     uint8
	nbits uint32
	words []uint64

	blockRows int
	blocks    []*bloomFilter
}

func newBloomFilter(n int) *bloomFilter {
	return newSizedBloomFilter(n, bloomBitsPerValue, bloomHashes)
}

func newSizedBloomFilter(n, bitsPerValue int, k uint8) *bloomFilter {
	nbits := max(n*bitsPerValue, bloomMinBits)
	nbits = (nbits + 63) / 64 * 64
	return &bloomFilter{k: k, nbits: uint32(nbits), words: make([]uint64, nbits/64)}
}

func bloomHash(v string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(v)))
	return mix64(h.Sum64())
}

// mix64 is the MurmurHash3 finalizer. FNV-1a leaves the low bits of values
// that share a prefix and differ in their last bytes — sequential IDs —
// nearly identical, and a small per-block filter keeps only the low bits of
// each probe, so without it those IDs all landed on the same few bits.
func mix64(h uint64) uint64 {
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	h *= 0xc4ceb9fe1a85ec53
	h ^= h >> 33
	return h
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
	if f.blocks != nil {
		for _, b := range f.blocks {
			if b != nil && b.mayContainHash(h) {
				return true
			}
		}
		return false
	}
	return f.mayContainHash(h)
}

// blocksFor returns the blocks of a partitioned filter that may hold v, and
// false when f is not partitioned or cannot rule anything out for v.
func (f *bloomFilter) blocksFor(v string) ([]int, bool) {
	if f.blocks == nil || !isASCII(v) {
		return nil, false
	}
	h := bloomHash(v)
	var out []int
	for i, b := range f.blocks {
		if b != nil && b.mayContainHash(h) {
			out = append(out, i)
		}
	}
	return out, true
}

func (f *bloomFilter) mayContainHash(h uint64) bool {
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
// [magic][u16 version][u16 count] then per filter [u8 name len][name][u8 kind]
// and, for a whole-chunk filter, one filter body
// [u8 k][u32 nbits][u32 words][words × u64]; for a partitioned one,
// [u32 block rows][u32 blocks] and a body per block (nbits 0 for an empty
// block).
func marshalFilters(filters map[string]*bloomFilter, order []string) []byte {
	buf := []byte(filterMagic)
	buf = binary.LittleEndian.AppendUint16(buf, filterVersion)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(order)))
	for _, name := range order {
		f := filters[name]
		buf = append(buf, byte(len(name)))
		buf = append(buf, name...)
		if f.blocks == nil {
			buf = append(buf, filterKindWhole)
			buf = appendFilterBody(buf, f)
			continue
		}
		buf = append(buf, filterKindBlocks)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(f.blockRows))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(f.blocks)))
		for _, b := range f.blocks {
			if b == nil {
				b = &bloomFilter{}
			}
			buf = appendFilterBody(buf, b)
		}
	}
	return buf
}

func appendFilterBody(buf []byte, f *bloomFilter) []byte {
	buf = append(buf, f.k)
	buf = binary.LittleEndian.AppendUint32(buf, f.nbits)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(f.words)))
	for _, w := range f.words {
		buf = binary.LittleEndian.AppendUint64(buf, w)
	}
	return buf
}

// parseFilterBody reads one filter body at off. An empty body (a block with
// no values) is returned as nil when allowEmpty is set.
func parseFilterBody(data []byte, off int, name string, allowEmpty bool) (*bloomFilter, int, error) {
	if off+9 > len(data) {
		return nil, off, fmt.Errorf("filter sidecar: truncated filter %q", name)
	}
	f := &bloomFilter{k: data[off], nbits: binary.LittleEndian.Uint32(data[off+1:])}
	words := int(binary.LittleEndian.Uint32(data[off+5:]))
	off += 9
	if allowEmpty && f.k == 0 && f.nbits == 0 && words == 0 {
		return nil, off, nil
	}
	if f.k == 0 || f.nbits == 0 || uint64(words)*64 != uint64(f.nbits) || off+words*8 > len(data) {
		return nil, off, fmt.Errorf("filter sidecar: corrupt filter %q", name)
	}
	f.words = make([]uint64, words)
	for i := range f.words {
		f.words[i] = binary.LittleEndian.Uint64(data[off+i*8:])
	}
	return f, off + words*8, nil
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
		if off+n+1 > len(data) {
			return nil, fmt.Errorf("filter sidecar: truncated entry")
		}
		name := string(data[off : off+n])
		kind := data[off+n]
		off += n + 1
		var f *bloomFilter
		var err error
		switch kind {
		case filterKindWhole:
			f, off, err = parseFilterBody(data, off, name, false)
		case filterKindBlocks:
			f, off, err = parseBlockFilters(data, off, name)
		default:
			err = fmt.Errorf("filter sidecar: unknown filter kind %d for %q", kind, name)
		}
		if err != nil {
			return nil, err
		}
		out[name] = f
	}
	return out, nil
}

// parseBlockFilters reads a partitioned filter's block size and per-block
// bodies.
func parseBlockFilters(data []byte, off int, name string) (*bloomFilter, int, error) {
	if off+8 > len(data) {
		return nil, off, fmt.Errorf("filter sidecar: truncated filter %q", name)
	}
	blockRows := int(binary.LittleEndian.Uint32(data[off:]))
	nblocks := int(binary.LittleEndian.Uint32(data[off+4:]))
	off += 8
	if blockRows < 1 || nblocks < 1 || nblocks > (len(data)-off)/9 {
		return nil, off, fmt.Errorf("filter sidecar: corrupt filter %q", name)
	}
	f := &bloomFilter{blockRows: blockRows, blocks: make([]*bloomFilter, nblocks)}
	for i := range f.blocks {
		var err error
		if f.blocks[i], off, err = parseFilterBody(data, off, name, true); err != nil {
			return nil, off, err
		}
	}
	return f, off, nil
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
