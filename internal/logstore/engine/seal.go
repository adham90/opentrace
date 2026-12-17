package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/index"
	"github.com/adham90/opentrace/internal/logstore/wal"
)

// SegmentMeta holds pre-computed statistics for a sealed segment.
type SegmentMeta struct {
	FormatVersion int                 `json:"format_version,omitempty"`
	ChunkEntries  int                 `json:"chunk_entries,omitempty"`
	Segment       string              `json:"segment"`
	Chunks        []ChunkMeta         `json:"chunks"`
	EntryCount    int                 `json:"entry_count"`
	IDRange       [2]int64            `json:"id_range"`
	TimeRange     [2]string           `json:"time_range"`
	Counts        MetaCounts          `json:"counts"`
	Histogram     map[string]HBucket  `json:"histogram"`
	Dicts         map[string][]string `json:"dictionaries"`
}

// segmentFormatVersion is the on-disk format of segments this build writes
// and the only one it reads: v3 is block-granular chunk files (chunk format
// v3) with per-block ID filters in a v2 sidecar. Earlier segments are refused
// at startup (see SegmentManager.scan) rather than read.
const segmentFormatVersion = 3

// effectiveSealChunkEntries resolves the physical row-group size for newly
// sealed segments. It may be smaller than the logical ID chunk size; GetByID
// resolves through meta.json ID ranges, so existing 50k chunks and new small
// row groups coexist.
func effectiveSealChunkEntries(n int) int {
	if n < 1 || n > chunkSize {
		return chunkSize
	}
	return n
}

// ChunkMeta holds info about a single chunk within a segment.
type ChunkMeta struct {
	Index      int      `json:"index"`
	EntryCount int      `json:"entry_count"`
	IDRange    [2]int64 `json:"id_range"`

	// Skip metadata (see chunkstats.go). Absent in chunks sealed before it
	// existed, which are then always scanned.

	// TsRange is the [min, max] event time (Unix ms) of the chunk's rows.
	TsRange *[2]int64 `json:"ts_range,omitempty"`
	// Values holds the distinct values of each low-cardinality filter column,
	// for columns with at most maxChunkValueSet of them in this chunk.
	Values map[string][]string `json:"values,omitempty"`
	// Filters names the columns with a Bloom filter in the chunk's .flt sidecar.
	Filters []string `json:"filters,omitempty"`
}

// MetaCounts holds pre-computed aggregation counts.
type MetaCounts struct {
	ByLevel   map[string]int `json:"by_level"`
	ByService map[string]int `json:"by_service"`
	// ByServiceError counts error/fatal rows per service. Without it the
	// per-service error count had to be reported as zero (an incident read as
	// "0 errors, unchanged") or recomputed with a full scan.
	ByServiceError map[string]int `json:"by_service_error,omitempty"`
}

// isErrorLevel reports whether a level counts as an error for aggregate stats.
func isErrorLevel(level string) bool {
	return level == "error" || level == "fatal"
}

// HBucket holds histogram counts for a single minute.
type HBucket struct {
	Total  int `json:"total"`
	Errors int `json:"errors"`
}

// Seal reads a WAL file, writes columnar chunks + inverted index + meta.json,
// using full-size physical chunks. This is the 2-pass streaming seal process.
func Seal(walPath string, segmentHour int64) (*SegmentMeta, error) {
	return sealWAL(walPath, segmentHour, chunkSize, chunk.DefaultBlockRows)
}

// sealWAL is Seal with an explicit physical row-group size and column block
// size.
func sealWAL(walPath string, segmentHour int64, chunkEntries, blockRows int) (*SegmentMeta, error) {
	segDir := filepath.Dir(walPath)
	segName := SegmentDirName(segmentHour)

	// Refuse to seal into a directory that already holds a finished segment.
	// Seal rewrites chunk_000 in place, so doing this destroys every entry
	// already sealed there — a graceful same-hour restart once wiped a whole
	// store this way. Writers avoid sealed hours (freeSegmentHour), and this is
	// the backstop at the point of damage: fail loudly, keep the data.
	if IsSealComplete(segDir) {
		return nil, fmt.Errorf("refusing to reseal %s: segment already sealed", segName)
	}

	// Chunk files without a completion marker are leftovers — of a crashed seal,
	// or of progressive sealing by a process that has since restarted — and
	// the WAL being sealed is authoritative for every row in them. Clear them
	// so a stale chunk this seal does not rewrite cannot linger.
	removeChunkFiles(segDir)

	// Stream the WAL a chunk at a time rather than loading the hour.
	//
	// Seal used to read every record into one slice before writing the first
	// chunk, so its peak memory was set by how busy the hour had been — a
	// 600-byte entry plus its body for every log line, all live at once, every
	// hour. Reading exactly one chunk's worth, writing it, and reusing the same
	// slice bounds that to the chunk size no matter how much arrived.
	f, err := os.Open(walPath)
	if err != nil {
		return nil, fmt.Errorf("open WAL: %w", err)
	}

	physicalChunkSize := effectiveSealChunkEntries(chunkEntries)
	acc := newMetaAccumulator(segName, physicalChunkSize)
	sc := wal.NewScanner(bufio.NewReaderSize(f, walReadBufferBytes))
	var row chunk.Entry
	total := 0
	for {
		// Never let a physical row group cross a logical ID-chunk boundary.
		// Within that boundary IDs are contiguous, so meta.IDRange can map an ID
		// to its physical row without changing the composite ID format.
		limit := min(physicalChunkSize, chunkSize-(total%chunkSize))
		cw := newChunkWriter(limit, blockRows)
		n := cw.fill(sc, limit, &row)
		if n == 0 {
			break
		}
		if err := cw.write(segDir, acc); err != nil {
			f.Close()
			return nil, err
		}
		total += n
	}
	err = sc.Err()
	f.Close()
	if err != nil {
		// The scan yields everything parsed before the bad record. Aborting here
		// used to discard that prefix permanently: the WAL had already been
		// rotated out of the query path, the re-seal failed identically at every
		// startup, and a whole hour of valid entries became unsearchable because
		// of one torn record. Seal what parsed.
		slog.Warn("seal: WAL truncated at a bad record; sealing the valid prefix",
			"error", err, "segment", segName, "entries", total)
	}

	if total == 0 {
		if err != nil {
			// Nothing parseable at all. Deleting would destroy evidence and
			// leaving it in place would make every startup retry the same
			// failure, so park it under a quarantine name instead.
			quarantine := walPath + ".corrupt"
			if rerr := os.Rename(walPath, quarantine); rerr != nil {
				slog.Error("seal: cannot quarantine unreadable WAL", "error", rerr, "segment", segName)
			} else {
				slog.Error("seal: WAL unreadable, quarantined", "error", err, "segment", segName)
			}
			return nil, nil
		}
		// Nothing to seal — clean up
		os.Remove(walPath)
		return nil, nil
	}

	return commitSeal(segDir, walPath, acc)
}

// commitSeal makes a segment whose chunks are all written durable and
// complete: meta.json, the completion marker, then the WAL's removal, each step
// fsynced before the next, so a crash can never lose both the WAL and the
// segment.
func commitSeal(segDir, walPath string, acc *metaAccumulator) (*SegmentMeta, error) {
	segName := acc.meta.Segment
	total := acc.seen
	slog.Info("seal: starting", "segment", segName, "entries", total)

	meta := acc.finish()

	// Write meta.json (durably). Chunks and index were already fsynced by their
	// writers.
	metaPath := filepath.Join(segDir, "meta.json")
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal meta: %w", err)
	}
	if err := writeFileSync(metaPath, metaJSON); err != nil {
		return nil, fmt.Errorf("write meta: %w", err)
	}

	// fsync the directory so the chunk/index/meta directory entries are durable
	// before the completion marker is written.
	if err := syncDir(segDir); err != nil {
		return nil, fmt.Errorf("fsync segment dir: %w", err)
	}

	// Write .seal_complete marker (durably), then fsync the dir again so the
	// marker's presence is durable. Only after this is the segment safe.
	markerPath := filepath.Join(segDir, ".seal_complete")
	if err := writeFileSync(markerPath, []byte("ok")); err != nil {
		return nil, fmt.Errorf("write seal marker: %w", err)
	}
	if err := syncDir(segDir); err != nil {
		return nil, fmt.Errorf("fsync segment dir (marker): %w", err)
	}

	// Only now delete the WAL — the segment is fully durable, so a crash can
	// never lose both the WAL and the sealed segment.
	os.Remove(walPath)

	slog.Info("seal: complete",
		"segment", segName,
		"entries", total,
		"chunks", len(meta.Chunks),
	)

	return meta, nil
}

// metaAccumulator builds a segment's meta.json incrementally, so the stats pass
// can run over one row at a time instead of over a slice holding the whole
// hour. Everything it tracks is either a running total or a first/last value,
// which is what makes streaming possible at all.
type metaAccumulator struct {
	meta     *SegmentMeta
	dictSets map[string]map[string]bool
	seen     int
	// The ID and received_at of the first and last rows added.
	firstID, lastID     int64
	firstRecv, lastRecv int64

	// Consecutive entries almost always share a minute (received_at is
	// assigned at append time), so the histogram key is formatted once per
	// minute, not once per row.
	lastMinute int64
	minuteKey  string
}

func newMetaAccumulator(segName string, chunkEntries int) *metaAccumulator {
	return &metaAccumulator{
		meta: &SegmentMeta{
			FormatVersion: segmentFormatVersion,
			ChunkEntries:  chunkEntries,
			Segment:       segName,
			Counts: MetaCounts{
				ByLevel:        make(map[string]int),
				ByService:      make(map[string]int),
				ByServiceError: make(map[string]int),
			},
			Histogram: make(map[string]HBucket),
			Dicts:     make(map[string][]string),
		},
		dictSets: map[string]map[string]bool{
			"service":    {},
			"level":      {},
			"env":        {},
			"event_type": {},
		},
		lastMinute: -1,
	}
}

// add folds a batch of entries into the running totals.
func (a *metaAccumulator) add(entries []chunk.Entry) {
	for i := range entries {
		a.addEntry(&entries[i])
	}
}

// addEntry folds one row into the running totals. It retains the row's
// distinct dictionary values, nothing else.
func (a *metaAccumulator) addEntry(e *chunk.Entry) {
	if a.seen == 0 {
		a.firstID, a.firstRecv = e.ID, e.ReceivedAt
	}
	a.lastID, a.lastRecv = e.ID, e.ReceivedAt
	a.seen++

	a.meta.Counts.ByLevel[e.Level]++
	if e.Service != "" {
		a.meta.Counts.ByService[e.Service]++
		if isErrorLevel(e.Level) {
			a.meta.Counts.ByServiceError[e.Service]++
		}
	}

	if minute := e.ReceivedAt / 60000; minute != a.lastMinute {
		a.lastMinute = minute
		a.minuteKey = time.UnixMilli(minute * 60000).UTC().Format("2006-01-02T15:04")
	}
	bucket := a.meta.Histogram[a.minuteKey]
	bucket.Total++
	if isErrorLevel(e.Level) {
		bucket.Errors++
	}
	a.meta.Histogram[a.minuteKey] = bucket

	a.dictSets["level"][e.Level] = true
	if e.Service != "" {
		a.dictSets["service"][e.Service] = true
	}
	if e.Env != "" {
		a.dictSets["env"][e.Env] = true
	}
	if e.EventType != "" {
		a.dictSets["event_type"][e.EventType] = true
	}
}

// merge folds the totals of rows accumulated separately — one chunk's, once
// the chunk is written — into a, as if they had been added after a's rows.
func (a *metaAccumulator) merge(o *metaAccumulator) {
	if o.seen == 0 {
		return
	}
	if a.seen == 0 {
		a.firstID, a.firstRecv = o.firstID, o.firstRecv
	}
	a.lastID, a.lastRecv = o.lastID, o.lastRecv
	a.seen += o.seen
	for k, v := range o.meta.Counts.ByLevel {
		a.meta.Counts.ByLevel[k] += v
	}
	for k, v := range o.meta.Counts.ByService {
		a.meta.Counts.ByService[k] += v
	}
	for k, v := range o.meta.Counts.ByServiceError {
		a.meta.Counts.ByServiceError[k] += v
	}
	for k, b := range o.meta.Histogram {
		cur := a.meta.Histogram[k]
		cur.Total += b.Total
		cur.Errors += b.Errors
		a.meta.Histogram[k] = cur
	}
	for name, set := range o.dictSets {
		for v := range set {
			a.dictSets[name][v] = true
		}
	}
}

// finish resolves the fields that need the whole segment: the entry count, the
// ID and time ranges, and the column dictionaries.
func (a *metaAccumulator) finish() *SegmentMeta {
	a.resolve(a.meta)
	return a.meta
}

// resolve fills meta's whole-segment fields from the rows added so far.
func (a *metaAccumulator) resolve(meta *SegmentMeta) {
	meta.EntryCount = a.seen
	if a.seen > 0 {
		meta.IDRange = [2]int64{a.firstID, a.lastID}
		meta.TimeRange = [2]string{
			time.UnixMilli(a.firstRecv).UTC().Format(time.RFC3339),
			time.UnixMilli(a.lastRecv).UTC().Format(time.RFC3339),
		}
	}
	for name, set := range a.dictSets {
		vals := make([]string, 0, len(set))
		for v := range set {
			vals = append(vals, v)
		}
		meta.Dicts[name] = vals
	}
}

// snapshot returns an independent copy of the meta for the rows added so far,
// for publishing a partly sealed hour to queries while sealing continues.
func (a *metaAccumulator) snapshot() *SegmentMeta {
	m := *a.meta
	m.Chunks = append([]ChunkMeta(nil), a.meta.Chunks...)
	m.Counts = MetaCounts{
		ByLevel:        maps.Clone(a.meta.Counts.ByLevel),
		ByService:      maps.Clone(a.meta.Counts.ByService),
		ByServiceError: maps.Clone(a.meta.Counts.ByServiceError),
	}
	m.Histogram = maps.Clone(a.meta.Histogram)
	m.Dicts = make(map[string][]string, len(a.dictSets))
	a.resolve(&m)
	return &m
}

// chunkWriter accumulates one chunk a row at a time and writes it: the
// column file, its inverted index, its skip metadata and filter sidecar. It
// keeps the open column block in encoded form, finished blocks compressed and
// the stats as sets, never the rows, so a seal's working set no longer grows
// with a chunk's worth of decoded entries.
type chunkWriter struct {
	cols  *chunk.Builder
	idx   *index.Builder
	stats *chunkStatsBuilder
	// meta holds this chunk's rows' share of the segment totals, merged into
	// the segment's accumulator once the chunk is written.
	meta *metaAccumulator
}

// newChunkWriter returns a writer for a chunk of about rows rows, its columns
// in blocks of blockRows rows.
func newChunkWriter(rows, blockRows int) *chunkWriter {
	return &chunkWriter{
		cols:  chunk.NewBuilder(rows, blockRows),
		idx:   index.NewBuilder(),
		stats: newChunkStatsBuilder(blockRows),
		meta:  newMetaAccumulator("", 0),
	}
}

// len is the number of rows added.
func (w *chunkWriter) len() int { return w.meta.seen }

// firstID is the ID of the first row added.
func (w *chunkWriter) firstID() int64 { return w.meta.firstID }

// add appends a row. Nothing retains e itself.
func (w *chunkWriter) add(e *chunk.Entry) {
	w.idx.Add(uint32(w.len()), e.Message)
	w.cols.Add(e)
	w.stats.add(e)
	w.meta.addEntry(e)
}

// fill reads up to n rows from sc into the chunk, decoding each into row,
// and returns how many it read.
func (w *chunkWriter) fill(sc *wal.Scanner, n int, row *chunk.Entry) int {
	start := w.len()
	for w.len()-start < n && sc.Next(row) {
		w.add(row)
	}
	return w.len() - start
}

// write writes the chunk as the next chunk of acc's segment in segDir, and
// folds its rows into acc.
func (w *chunkWriter) write(segDir string, acc *metaAccumulator) error {
	ci := len(acc.meta.Chunks)
	chunkPath := filepath.Join(segDir, fmt.Sprintf("chunk_%03d.col", ci))
	idxPath := filepath.Join(segDir, fmt.Sprintf("chunk_%03d.idx", ci))
	n := w.len()

	if err := w.cols.WriteFile(chunkPath); err != nil {
		return fmt.Errorf("write chunk %d: %w", ci, err)
	}
	if err := w.idx.Write(idxPath, n); err != nil {
		return fmt.Errorf("write index %d: %w", ci, err)
	}

	cm := ChunkMeta{
		Index:      ci,
		EntryCount: n,
		IDRange:    [2]int64{w.meta.firstID, w.meta.lastID},
	}
	filters := w.stats.finish(&cm)
	addTermFilter(filters, &cm, w.idx)
	if err := writeChunkFilters(chunkFilterPath(segDir, ci), filters, cm.Filters); err != nil {
		return fmt.Errorf("write filters %d: %w", ci, err)
	}
	acc.meta.Chunks = append(acc.meta.Chunks, cm)
	acc.merge(w.meta)
	return nil
}

// writeFileSync writes data to path and fsyncs it before returning, so the
// content is durable and not merely in the page cache.
func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir fsyncs a directory so newly created files' directory entries are
// durable (required before treating the files as committed).
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// IsSealComplete checks if a segment directory has a .seal_complete marker.
func IsSealComplete(segDir string) bool {
	_, err := os.Stat(filepath.Join(segDir, ".seal_complete"))
	return err == nil
}

// CleanIncompleteSeal removes partial chunk/index files from a failed seal.
func CleanIncompleteSeal(segDir string) error {
	removeChunkFiles(segDir)
	os.Remove(filepath.Join(segDir, "meta.json"))
	os.Remove(filepath.Join(segDir, ".seal_complete"))
	return nil
}

// removeChunkFiles deletes a directory's chunk, index and filter files.
func removeChunkFiles(segDir string) {
	for _, pattern := range []string{"chunk_*.col", "chunk_*.idx", "chunk_*.flt"} {
		matches, _ := filepath.Glob(filepath.Join(segDir, pattern))
		for _, m := range matches {
			os.Remove(m)
		}
	}
}
