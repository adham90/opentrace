package engine

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/index"
	"github.com/adham90/opentrace/internal/logstore/ingest"
)

// Store is the main log store engine. It implements the core query operations
// on top of the WAL writer, segment manager, and ingest pipeline.
type Store struct {
	dataDir  string
	writer   *WALWriter
	segments *SegmentManager
	ring     *RingBuffer
	pipeline *ingest.Pipeline

	sealMu sync.Mutex // prevent concurrent seals
	// sealReader is the progressive seal's WAL read-ahead buffer, reused
	// across seals. Guarded by sealMu.
	sealReader *bufio.Reader

	// pendingMu guards pendingSeals and serializes it with segment
	// registration, so a query never observes a rotated hour as absent from
	// both places (nor present in both).
	pendingMu sync.Mutex
	// pendingSeals maps a segment hour to its rotated sealing_*.wal that has
	// not been registered as a segment yet. Queries scan these files, so a long
	// or failed seal no longer blanks out the hour it is sealing.
	pendingSeals map[int64]string

	// walCache holds the parsed unsealed WALs so repeated queries in the same
	// live hour don't re-parse them from disk.
	walCache *walCache

	// columns caches decoded columns of sealed chunks across queries.
	columns *columnCache
	indexes *index.Cache

	// querySem bounds whole-query working sets across requests. Per-query
	// segment concurrency alone still allowed N HTTP requests to each allocate
	// that many decoders and row buffers at once.
	querySem chan struct{}

	opts Options

	// tsRanges remembers the event-time range of sealed chunks whose meta.json
	// predates ChunkMeta.TsRange, learned from the first scan that decoded
	// their ts column (chunk path -> [2]int64).
	tsRanges sync.Map

	// live maps an unsealed hour to its progressively sealed prefix (see
	// liveseal.go). Guarded by pendingMu; extended only under sealMu.
	live map[int64]*liveSegment
	// liveRows is how many rows of the writer's current hour are in chunks.
	liveRows atomic.Int64
	// liveKick, liveStop and liveDone drive the background live sealer.
	liveKick chan struct{}
	liveStop chan struct{}
	liveDone chan struct{}

	// reader is set, and writer nil, on a store opened with Options.Reader
	// (see reader.go).
	reader *readerState
}

// NewStore creates and initializes the segmented log store. Start opts from
// DefaultOptions.
func NewStore(dataDir string, opts Options) (*Store, error) {
	opts = opts.normalized()
	if opts.Reader {
		return newReaderStore(dataDir, opts)
	}
	ring := NewRingBuffer()

	writer, err := newWALWriter(dataDir, ring, opts)
	if err != nil {
		return nil, fmt.Errorf("init WAL writer: %w", err)
	}

	segments, err := newSegmentManagerBlocks(dataDir, opts.SealChunkEntries, opts.blockRows)
	if err != nil {
		writer.Close()
		return nil, fmt.Errorf("init segment manager: %w", err)
	}

	pipeline := ingest.NewPipeline(opts.SamplingRules, opts.PII)

	s := &Store{
		dataDir:      dataDir,
		writer:       writer,
		segments:     segments,
		ring:         ring,
		pipeline:     pipeline,
		pendingSeals: make(map[int64]string),
		live:         make(map[int64]*liveSegment),
		walCache:     newWALCache(opts.WALCacheBytes, opts.WALCacheMaxEntries),
		columns:      newColumnCache(opts.ColumnCacheBytes),
		indexes:      index.NewCache(opts.IndexCacheBytes),
		opts:         opts,
	}
	if opts.MaxConcurrentQueries > 0 {
		s.querySem = make(chan struct{}, opts.MaxConcurrentQueries)
	}
	_, walPath := writer.current()
	clearUncommittedChunks(filepath.Dir(walPath))
	s.startLiveSealer()
	return s, nil
}

// newReaderStore opens dataDir for queries only. It creates, renames, deletes
// and fsyncs nothing: there is no WAL writer, no recovery and no live sealer,
// and a missing directory reads as empty. Like the owner, it refuses a
// directory holding segments in a storage format this build does not read.
func newReaderStore(dataDir string, opts Options) (*Store, error) {
	s := &Store{
		dataDir:      dataDir,
		segments:     &SegmentManager{dataDir: dataDir, chunkEntries: opts.SealChunkEntries, blockRows: opts.blockRows},
		ring:         NewRingBuffer(),
		pendingSeals: make(map[int64]string),
		live:         make(map[int64]*liveSegment),
		walCache:     newWALCache(opts.WALCacheBytes, opts.WALCacheMaxEntries),
		columns:      newColumnCache(opts.ColumnCacheBytes),
		indexes:      index.NewCache(opts.IndexCacheBytes),
		opts:         opts,
		reader:       newReaderState(dataDir),
	}
	if opts.MaxConcurrentQueries > 0 {
		s.querySem = make(chan struct{}, opts.MaxConcurrentQueries)
	}
	if _, _, err := s.readerView(); err != nil {
		s.reader.close()
		return nil, err
	}
	return s, nil
}

// Close shuts down the store gracefully.
func (s *Store) Close() error {
	s.stopLiveSealer()
	s.walCache.close()
	if s.reader != nil {
		s.reader.close()
		return nil
	}
	return s.writer.Close()
}

// --- Write Operations ---

// Ingest processes and stores a batch of log entries.
// Runs the full pipeline: sampling → PII scrub → error extraction → log expansion → WAL append.
func (s *Store) Ingest(entries []chunk.Entry) ([]chunk.Entry, error) {
	if s.reader != nil {
		return nil, ErrReadOnly
	}
	processed := s.pipeline.Process(entries)
	if len(processed) == 0 {
		return nil, nil
	}
	written, err := s.writer.Append(processed)
	if err == nil {
		s.kickLiveSeal()
	}
	if !errors.Is(err, ErrSegmentFull) {
		return written, err
	}
	// The segment hour ran out of addressable IDs. Seal it early and retry once
	// into the fresh segment rather than encoding an ID that would decode to a
	// different hour.
	slog.Warn("ingest: segment hour full, sealing early", "max_entries", MaxEntriesPerSegment)
	if serr := s.SealCurrentHour(); serr != nil {
		return nil, fmt.Errorf("seal full segment: %w", serr)
	}
	return s.writer.Append(processed)
}

// SealCurrentHour triggers sealing of the current hour's WAL.
func (s *Store) SealCurrentHour() error {
	if s.reader != nil {
		return ErrReadOnly
	}
	s.sealMu.Lock()
	defer s.sealMu.Unlock()

	// Retry anything a previous seal failed on: those files stay queryable but
	// are not segments yet, and nothing else would ever pick them up again
	// while the process lives.
	s.retryPendingSeals()

	// Rotate and publish the rotated file to queries in one step: it is no
	// longer the active WAL and not yet a segment, so without this the hour is
	// invisible for the whole (potentially long) duration of the seal — or,
	// between the rename and the publish, for a moment.
	s.pendingMu.Lock()
	sealPath, sealHour, count, err := s.writer.Rotate()
	if err == nil && count > 0 {
		s.pendingSeals[sealHour] = sealPath
		if ls := s.live[sealHour]; ls != nil {
			ls.walPath = sealPath // same file, renamed: offsets stay valid
		}
	}
	s.pendingMu.Unlock()
	s.liveRows.Store(0)
	if err != nil {
		return fmt.Errorf("rotate WAL: %w", err)
	}
	if count == 0 {
		return nil // nothing to seal
	}

	return s.sealPending(sealHour, sealPath, count)
}

// sealPending seals one rotated WAL and swaps it from the pending set to the
// registered segments atomically, so queries see it in exactly one place.
//
// An hour with a progressively sealed prefix keeps it: only the rows after it
// are written, as further chunks of the same segment. rows is the WAL's row
// count when the caller knows it, or negative.
func (s *Store) sealPending(hour int64, path string, rows int) error {
	s.pendingMu.Lock()
	ls := s.live[hour]
	s.pendingMu.Unlock()

	var meta *SegmentMeta
	var err error
	switch {
	case ls == nil:
		meta, err = sealWAL(path, hour, s.opts.SealChunkEntries, s.opts.blockRows)
	case ls.walPath == path:
		meta, err = s.sealLivePrefix(ls, rows)
	default:
		err = fmt.Errorf("hour %s prefix was read from %s, not %s", SegmentDirName(hour), ls.walPath, path)
	}
	if err != nil {
		// Keep it pending: still queryable, and retried on the next seal tick.
		return fmt.Errorf("seal: %w", err)
	}
	s.pendingMu.Lock()
	if meta != nil {
		s.segments.Register(hour, meta)
	}
	delete(s.pendingSeals, hour)
	delete(s.live, hour)
	s.pendingMu.Unlock()
	// The rotated WAL is now a segment; nothing will query it by path again, so
	// release its cached parse instead of pinning a whole hour of entries.
	s.walCache.forget(path)
	return nil
}

// retryPendingSeals re-attempts seals that previously failed. Caller holds sealMu.
func (s *Store) retryPendingSeals() {
	s.pendingMu.Lock()
	pending := make(map[int64]string, len(s.pendingSeals))
	for hour, path := range s.pendingSeals {
		pending[hour] = path
	}
	s.pendingMu.Unlock()

	for hour, path := range pending {
		if err := s.sealPending(hour, path, -1); err != nil {
			slog.Error("seal: retry failed", "error", err, "hour", hour)
		}
	}
}

// Prune deletes segments older than the given retention duration.
func (s *Store) Prune(retention time.Duration) (int, error) {
	if s.reader != nil {
		return 0, ErrReadOnly
	}
	return s.segments.Prune(retention)
}

// --- Read Operations ---

// Tail subscribes to live log entries. The snapshot and the subscription are
// taken atomically, so no batch can slip between them; an entry may appear both
// in the snapshot and on the channel, so consumers dedupe by ID.
func (s *Store) Tail() (snapshot []chunk.Entry, ch <-chan []chunk.Entry, unsubscribe func()) {
	return s.ring.SnapshotAndSubscribe()
}
