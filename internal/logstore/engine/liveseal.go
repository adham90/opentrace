package engine

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/wal"
)

// Progressive sealing of the live hour.
//
// An hour used to live only in its WAL until the hourly seal, so every query
// about "the last hour" scanned that WAL row by row: up to an hour of entries,
// matched one at a time, with none of the column filters, inverted index or
// chunk skipping sealed data gets. The WAL cache made the parse cheap, not the
// scan.
//
// Now the rows of the hour that has not been sealed yet are written out as
// ordinary chunks (column file, inverted index, filter sidecar) every
// Options.LiveSealInterval, and sooner once Options.LiveSealEntries rows have
// accumulated. Queries read that chunked prefix like any sealed segment and
// scan only the WAL rows after it. The final seal does not redo the prefix: it
// writes the remaining rows as further chunks of the same segment and commits
// meta.json and the completion marker as before.
//
// Safety: the WAL stays the source of truth until the hour is committed. The
// chunk files of an uncommitted hour are a derived cache of a prefix of it —
// IDs are unchanged (a row's ID is its position in the WAL, and the chunks
// record their ID ranges as sealed ones do), nothing about the hour is durable
// until the completion marker, and recovery after a crash reseals the hour from
// its WAL, discarding whatever chunks a previous process had written (see
// sealWAL and NewStore). The on-disk format of a committed segment is the one
// a regular seal produces, so existing data directories are unaffected.

// defaultLiveSealEntries is the row count that triggers a progressive seal
// before the interval when Options.LiveSealEntries is unset.
const defaultLiveSealEntries = 16384

// liveSegment is the chunked prefix of an hour whose WAL is still
// authoritative.
type liveSegment struct {
	hour    int64
	dir     string
	walPath string // the WAL the prefix was read from; renamed by rotation
	rows    int    // WAL rows already written as chunks
	offset  int64  // WAL byte offset just past them
	acc     *metaAccumulator
	view    *LoadedSegment // what queries see; replaced, never mutated
}

// SealLiveChunks writes the live hour's rows that are not in a chunk yet as
// indexed chunks, without sealing the hour. The background sealer calls it on
// its interval; it is exported for tools and tests that want the live hour
// indexed now.
func (s *Store) SealLiveChunks() error {
	return s.sealLive(false)
}

// sealLive extends the live hour's chunked prefix. With fullOnly it writes
// only whole chunks of LiveSealEntries rows and leaves the remainder in the
// WAL: a seal triggered by volume would otherwise cut a short chunk from
// whatever arrived while it ran, and a busy hour would end up in twice as many
// chunks as a regular seal makes.
func (s *Store) sealLive(fullOnly bool) error {
	if s.reader != nil {
		return ErrReadOnly
	}
	s.sealMu.Lock()
	defer s.sealMu.Unlock()

	hour, path, size, count := s.writer.snapshot()
	s.pendingMu.Lock()
	ls := s.live[hour]
	s.pendingMu.Unlock()
	if ls == nil {
		ls = &liveSegment{
			hour:    hour,
			dir:     filepath.Dir(path),
			walPath: path,
			acc:     newMetaAccumulator(SegmentDirName(hour), s.opts.SealChunkEntries),
		}
	}
	if ls.walPath != path {
		return fmt.Errorf("live seal: hour %s prefix was read from %s, writer is on %s", SegmentDirName(hour), ls.walPath, path)
	}
	if count <= ls.rows {
		return nil
	}
	avail := count - ls.rows
	if fullOnly {
		return s.extendLive(ls, size, avail, s.opts.LiveSealEntries, true)
	}
	return s.extendLive(ls, size, avail, s.opts.SealChunkEntries, false)
}

// extendLive writes the WAL rows after ls's prefix as chunks of up to
// chunkRows rows — up to byte limit, or to the end of the file when limit is
// negative — and publishes the longer prefix to queries. With fullOnly a
// trailing short chunk is left in the WAL. Caller holds sealMu.
//
// avail is how many rows the WAL holds after the prefix, or negative when the
// caller does not know. Knowing it sizes the batch exactly once, instead of
// growing a slice of 600-byte entries by doubling on every seal, and lets a
// volume-triggered seal stop before reading a tail it would only discard.
func (s *Store) extendLive(ls *liveSegment, limit int64, avail, chunkRows int, fullOnly bool) error {
	f, err := os.Open(ls.walPath)
	if err != nil {
		return fmt.Errorf("live seal: open WAL: %w", err)
	}
	defer f.Close()
	if _, err := f.Seek(ls.offset, io.SeekStart); err != nil {
		return fmt.Errorf("live seal: seek WAL: %w", err)
	}
	var r io.Reader = f
	if limit >= 0 {
		r = io.LimitReader(f, limit-ls.offset)
	}
	sc := wal.NewScanner(bufio.NewReaderSize(r, walReadBufferBytes))

	rows, offset := ls.rows, ls.offset
	var batch []chunk.Entry
	var werr error
	for {
		// A physical chunk never crosses a logical ID-chunk boundary, as in
		// sealWAL, so ID ranges stay contiguous within each chunk.
		target := min(chunkRows, chunkSize-rows%chunkSize)
		if avail >= 0 {
			left := avail - (rows - ls.rows)
			if left <= 0 || (fullOnly && left < target) {
				break
			}
			target = min(target, left)
			if cap(batch) < target {
				batch = make([]chunk.Entry, 0, target)
			}
			batch = sc.NextBatch(batch[:0], target)
		} else {
			batch = nextBatchGrowing(sc, batch[:0], target)
		}
		if len(batch) == 0 || (fullOnly && len(batch) < target) {
			break
		}
		if want := IDForPosition(ls.hour, rows); batch[0].ID != want {
			werr = fmt.Errorf("live seal: WAL row %d has id %d, want %d", rows, batch[0].ID, want)
			break
		}
		if werr = writeChunk(ls.dir, len(ls.acc.meta.Chunks), batch, ls.acc.meta); werr != nil {
			break
		}
		ls.acc.add(batch)
		rows += len(batch)
		offset = ls.offset + sc.Consumed()
	}
	if werr == nil && sc.Err() != nil {
		if limit >= 0 {
			werr = fmt.Errorf("live seal: read WAL: %w", sc.Err())
		} else {
			slog.Warn("seal: WAL truncated at a bad record; sealing the valid prefix",
				"error", sc.Err(), "segment", ls.acc.meta.Segment, "entries", rows)
		}
	}
	if rows > ls.rows {
		s.publishLive(ls, rows, offset)
	}
	return werr
}

// publishLive swaps in the longer prefix for queries and releases the cached
// WAL entries it now covers.
func (s *Store) publishLive(ls *liveSegment, rows int, offset int64) {
	view := &LoadedSegment{
		Hour:    ls.hour,
		DirName: SegmentDirName(ls.hour),
		DirPath: ls.dir,
		Meta:    ls.acc.snapshot(),
	}
	s.pendingMu.Lock()
	ls.rows, ls.offset, ls.view = rows, offset, view
	s.live[ls.hour] = ls
	s.pendingMu.Unlock()
	if hour, _ := s.writer.current(); hour == ls.hour {
		s.liveRows.Store(int64(rows))
	}
	s.walCache.trim(ls.walPath, rows, offset)
}

// sealLivePrefix finishes the seal of an hour with a chunked prefix: the rows
// after it become further chunks of the same segment, then the segment is
// committed. total is the WAL's row count, or negative when unknown. Caller
// holds sealMu.
func (s *Store) sealLivePrefix(ls *liveSegment, total int) (*SegmentMeta, error) {
	if IsSealComplete(ls.dir) {
		return nil, fmt.Errorf("refusing to reseal %s: segment already sealed", SegmentDirName(ls.hour))
	}
	avail := -1
	if total >= 0 {
		avail = max(total-ls.rows, 0)
	}
	if err := s.extendLive(ls, -1, avail, s.opts.SealChunkEntries, false); err != nil {
		return nil, err
	}
	return commitSeal(ls.dir, ls.walPath, ls.acc)
}

// liveView returns the published chunked prefix of hour, if any.
func (s *Store) liveView(hour int64) *LoadedSegment {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if ls := s.live[hour]; ls != nil {
		return ls.view
	}
	return nil
}

// startLiveSealer runs progressive sealing in the background: on every
// interval tick, and whenever ingest reports LiveSealEntries unchunked rows.
func (s *Store) startLiveSealer() {
	if s.opts.LiveSealInterval <= 0 {
		return
	}
	s.liveKick = make(chan struct{}, 1)
	s.liveStop = make(chan struct{})
	s.liveDone = make(chan struct{})
	go func() {
		defer close(s.liveDone)
		ticker := time.NewTicker(s.opts.LiveSealInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.liveStop:
				return
			case <-ticker.C:
				s.sealLiveIfBehind(1, false)
			case <-s.liveKick:
				s.sealLiveIfBehind(s.opts.LiveSealEntries, true)
			}
		}
	}()
}

// stopLiveSealer stops the background sealer and waits for it.
func (s *Store) stopLiveSealer() {
	if s.liveStop == nil {
		return
	}
	close(s.liveStop)
	<-s.liveDone
	s.liveStop = nil
}

// unchunkedRows is how many rows of the writer's hour are only in its WAL.
func (s *Store) unchunkedRows() int {
	return s.writer.EntryCount() - int(s.liveRows.Load())
}

// kickLiveSeal asks the background sealer to run when enough rows have
// accumulated. It never blocks ingest.
func (s *Store) kickLiveSeal() {
	if s.liveKick == nil || s.unchunkedRows() < s.opts.LiveSealEntries {
		return
	}
	select {
	case s.liveKick <- struct{}{}:
	default:
	}
}

func (s *Store) sealLiveIfBehind(minRows int, fullOnly bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("live seal: recovered from panic", "panic", r)
		}
	}()
	if s.unchunkedRows() < minRows {
		return
	}
	if err := s.sealLive(fullOnly); err != nil {
		slog.Error("live seal failed", "error", err)
	}
}

// clearUncommittedChunks removes chunk files a previous process wrote for the
// hour the writer has reopened. They cover a prefix of its WAL, which is
// authoritative, and this process starts the hour's prefix afresh.
func clearUncommittedChunks(dir string) {
	if IsSealComplete(dir) {
		return
	}
	if sealing, _ := filepath.Glob(filepath.Join(dir, "sealing_*.wal")); len(sealing) > 0 {
		return
	}
	removeChunkFiles(dir)
}

// nextBatchGrowing is Scanner.NextBatch for a slice that grows as needed: a
// progressive seal usually has far fewer rows waiting than a full chunk, and
// preallocating a chunk's worth of entries for each one would cost more than
// the rows it reads.
func nextBatchGrowing(sc *wal.Scanner, dst []chunk.Entry, n int) []chunk.Entry {
	for len(dst) < n {
		var e chunk.Entry
		if !sc.Next(&e) {
			break
		}
		dst = append(dst, e)
	}
	return dst
}
