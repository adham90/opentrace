package engine

import (
	"bufio"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/wal"
)

// walCache holds the parsed contents of the unsealed WAL files.
//
// Every query that touches the live hour scans those files, and they were
// re-opened and re-parsed from byte zero each time — a single MCP tool call
// runs several queries, so a busy hour was parsed several times over per call.
// WAL files are append-only, so a cached parse stays valid and only the bytes
// appended since need reading.
//
// Identity is checked with os.SameFile against a retained handle rather than by
// path: rotation renames the live WAL out from under its path, and a new file
// that had grown past the cached offset would otherwise be read as if it were
// the tail of the old one.
//
// maxBytes is the process-wide budget for parsed entries. Entry count is not a
// memory budget: two batches with the same count can differ by gigabytes when
// bodies and messages differ. maxEntries remains as a second, per-file guard
// (there is only ever the live WAL plus the usually-zero in-flight seals in
// here) and for compatibility with OPENTRACE_WAL_CACHE_ENTRIES. Either at zero
// disables caching: every query then streams the live hour from disk.
type walCache struct {
	mu         sync.Mutex
	files      map[string]*walCacheFile
	used       int64
	maxBytes   int64
	maxEntries int
}

type walCacheFile struct {
	f *os.File
	// borrowed marks f as a reader store's pinned handle (walSource.file):
	// the cache reads it but does not own it, and never closes it.
	borrowed bool
	offset   int64 // bytes of f already parsed into entries
	// baseRows is the WAL position of entries[0]. Rows before it have been
	// written out as chunks by a progressive seal and are dropped from the
	// cache; the file still holds them.
	baseRows int
	entries  []chunk.Entry
	bytes    int64
	// overBudget marks a file whose parse outgrew the budget. It is streamed
	// from then on without another parse attempt; the mark lives exactly as
	// long as this file identity, so the next hour's WAL starts cacheable.
	overBudget bool
}

func newWALCache(maxBytes int64, maxEntries int) *walCache {
	return &walCache{files: make(map[string]*walCacheFile), maxBytes: maxBytes, maxEntries: maxEntries}
}

// forEach calls fn for every entry in the WAL at path, stopping early if fn
// returns false. A missing or unreadable file yields nothing, matching the
// previous behaviour of skipping it.
//
// A WAL that fits the cache is walked from the cached slice. One that does not
// is streamed a record at a time rather than materialized: the budget bounds
// what may be *retained*, and reading a 90MB live hour into a slice just to
// pick 50 rows off it blew that bound on every query — the same "entry count is
// not a memory budget" mistake this cache exists to avoid, one level up. The
// callback shape is what makes the streaming version free: every caller already
// consumes entries one at a time and copies what it keeps.
//
// Cached entries are shared with concurrent scans and streamed ones are
// overwritten by the next record, so in both cases fn must not retain the
// pointer it is handed.
//
// Only the rows from src.skipRows on are visited: the ones before it are
// already in chunks the query reads instead. If the cache has dropped rows the
// query still needs — a progressive seal advanced between the query taking its
// snapshot and reaching here — the file is streamed from the snapshot's offset;
// it still holds every row.
func (c *walCache) forEach(src walSource, fn func(e *chunk.Entry) bool) {
	if entries, base, ok := c.cached(src); ok && base <= src.skipRows && src.skipRows-base <= len(entries) {
		for i := src.skipRows - base; i < len(entries); i++ {
			if !fn(&entries[i]) {
				return
			}
		}
		return
	}
	streamWALFile(src, fn)
}

// cached returns the cached parse of a WAL and the row position of its first
// entry, or ok=false when the file is not cacheable within the budget and
// should be streamed instead. A file seen for the first time is parsed from
// src's offset, so a sealed prefix is never cached.
func (c *walCache) cached(src walSource) ([]chunk.Entry, int, bool) {
	if c == nil || c.maxEntries <= 0 || c.maxBytes <= 0 {
		return nil, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	path := src.path
	cf := c.files[path]
	if cf != nil && !cf.matches(src) {
		c.removeLocked(path)
		cf = nil
	}
	if cf == nil {
		f, borrowed := src.file, true
		if f == nil {
			var err error
			if f, err = os.Open(path); err != nil {
				return nil, 0, false
			}
			borrowed = false
		}
		cf = &walCacheFile{f: f, borrowed: borrowed, offset: src.offset, baseRows: src.skipRows}
		c.files[path] = cf
		c.evictDeletedLocked(path)
	}
	if cf.overBudget {
		return nil, 0, false
	}

	// Decide against the budget *before* parsing, not after. Checking only the
	// parsed result meant a 90MB hour was still read into one slice on every
	// query and then thrown away for being too big — the allocation the budget
	// exists to prevent, paid in full, with no cache to show for it.
	//
	// On-disk bytes under-count the parsed size (bodies decompress), so this is
	// a floor: anything it admits is still re-checked below.
	if size, err := cf.f.Stat(); err == nil {
		if pending := size.Size() - cf.offset; c.used+pending > c.maxBytes {
			c.dropOverBudgetLocked(cf)
			return nil, 0, false
		}
	}

	// Parse only what was appended since the last read, and stop the moment
	// the budget is crossed. On-disk size is only a floor (the in-memory form
	// is several times larger), so the check has to happen while parsing:
	// parsing the whole file first meant every query over a busy hour
	// materialized hundreds of MB just to find out it would not be kept.
	// Read by offset rather than seeking: a pinned handle is shared with
	// queries streaming the same file.
	sc := wal.NewScanner(bufio.NewReaderSize(io.NewSectionReader(cf.f, cf.offset, math.MaxInt64-cf.offset), walReadBufferBytes))
	for {
		var e chunk.Entry
		if !sc.Next(&e) {
			break
		}
		size := entryMemoryBytes(&e)
		if len(cf.entries) >= c.maxEntries || c.used+size > c.maxBytes {
			c.dropOverBudgetLocked(cf)
			return nil, 0, false
		}
		cf.entries = append(cf.entries, e)
		cf.bytes += size
		c.used += size
	}
	if err := sc.Err(); err != nil {
		slog.Warn("query: WAL had a torn tail; using parsed entries",
			"error", err, "wal", filepath.Base(path), "parsed", len(cf.entries))
	}
	cf.offset += sc.Consumed()
	return cf.entries, cf.baseRows, true
}

// trim records that a WAL's first rows (ending at byte offset) are now in
// chunks, releasing their cached entries. A file that had outgrown the budget
// gets a fresh start at the new base: the part left to cache is the short
// unsealed tail, which usually fits.
func (c *walCache) trim(path string, rows int, offset int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, ok := c.files[path]
	if !ok || rows <= cf.baseRows {
		return
	}
	drop := rows - cf.baseRows
	if cf.overBudget || drop > len(cf.entries) {
		c.used -= cf.bytes
		cf.entries, cf.bytes, cf.overBudget = nil, 0, false
		cf.offset, cf.baseRows = offset, rows
		c.used = max(c.used, 0)
		return
	}
	freed := entriesMemoryBytes(cf.entries[:drop])
	cf.entries = append([]chunk.Entry(nil), cf.entries[drop:]...)
	cf.baseRows = rows
	cf.bytes -= freed
	c.used = max(c.used-freed, 0)
}

// dropOverBudgetLocked releases a file's parsed entries and marks it to be
// streamed for the rest of its life. Caller holds c.mu.
func (c *walCache) dropOverBudgetLocked(cf *walCacheFile) {
	c.used -= cf.bytes
	if c.used < 0 {
		c.used = 0
	}
	cf.entries = nil
	cf.bytes = 0
	cf.overBudget = true
}

// streamWALFile walks a WAL a record at a time, reusing one entry. Scanner
// copies every string and body into the destination (see its doc), so the reuse
// is safe as long as the callback does not retain the pointer.
func streamWALFile(src walSource, fn func(e *chunk.Entry) bool) {
	path, f := src.path, src.file
	if f == nil {
		var err error
		if f, err = os.Open(path); err != nil {
			return
		}
		defer f.Close()
	}
	r := io.NewSectionReader(f, src.offset, math.MaxInt64-src.offset)

	sc := wal.NewScanner(bufio.NewReaderSize(r, walReadBufferBytes))
	var e chunk.Entry
	n := 0
	for sc.Next(&e) {
		n++
		if !fn(&e) {
			return
		}
	}
	if err := sc.Err(); err != nil {
		slog.Warn("query: WAL had a torn tail; using parsed entries",
			"error", err, "wal", filepath.Base(path), "parsed", n)
	}
}

// forget drops the cached parse of path, releasing its entries and handle. The
// store calls it when a WAL is sealed away, so a rotated hour's entries are not
// retained behind a path nothing will query again.
func (c *walCache) forget(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.files[path]; ok {
		c.removeLocked(path)
	}
}

// close releases every cached handle.
func (c *walCache) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.files {
		c.removeLocked(path)
	}
}

// evictDeletedLocked drops cache entries whose file no longer exists. The cache
// only ever holds the live WAL plus in-flight seals, but a failed seal that is
// eventually cleaned up would otherwise leave its entries pinned forever.
func (c *walCache) evictDeletedLocked(keep string) {
	for path := range c.files {
		if path == keep {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			c.removeLocked(path)
		}
	}
}

// matches reports whether this cache entry still describes src's file: the
// same pinned handle, or for an unpinned source the file path still names.
func (cf *walCacheFile) matches(src walSource) bool {
	if src.file == nil {
		return !cf.borrowed && cf.sameFileAs(src.path)
	}
	if cf.f != src.file {
		return false
	}
	fi, err := cf.f.Stat()
	return err == nil && fi.Size() >= cf.offset
}

// sameFileAs reports whether path still names the file this cache entry holds
// open.
func (cf *walCacheFile) sameFileAs(path string) bool {
	if cf.f == nil {
		return false
	}
	byName, err := os.Stat(path)
	if err != nil {
		return false
	}
	byHandle, err := cf.f.Stat()
	if err != nil {
		return false
	}
	// A truncated (rather than replaced) file has the same identity but can no
	// longer contain the prefix already parsed.
	if byHandle.Size() < cf.offset {
		return false
	}
	return os.SameFile(byName, byHandle)
}

func (cf *walCacheFile) close() {
	if cf.f != nil && !cf.borrowed {
		cf.f.Close()
	}
	cf.f = nil
	cf.entries = nil
}

// removeLocked removes one file and releases its accounted memory. Caller
// holds c.mu.
func (c *walCache) removeLocked(path string) {
	cf, ok := c.files[path]
	if !ok {
		return
	}
	c.used -= cf.bytes
	if c.used < 0 {
		c.used = 0
	}
	cf.close()
	delete(c.files, path)
}

func entriesMemoryBytes(entries []chunk.Entry) int64 {
	var total int64
	for i := range entries {
		total += entryMemoryBytes(&entries[i])
	}
	return total
}

// entryMemoryBytes accounts for the fixed struct plus heap data retained by
// its strings/body. It intentionally slightly over-counts shared string
// backing storage: a conservative budget is safer than pinning the process.
func entryMemoryBytes(e *chunk.Entry) int64 {
	total := int64(unsafe.Sizeof(*e)) + int64(len(e.Body))
	for _, value := range [...]string{
		e.Level, e.Service, e.Message, e.Env, e.Version, e.Host, e.Kind,
		e.EventType, e.TraceID, e.SpanID, e.ParentSpanID, e.RequestID,
		e.UserID, e.TenantID, e.SessionID, e.Method, e.Path, e.Route,
		e.Handler, e.ErrorClass, e.ErrorMessage, e.SourceFile,
		e.ErrorFingerprint, e.JobClass, e.JobQueue, e.JobID,
	} {
		total += int64(len(value))
	}
	return total
}
