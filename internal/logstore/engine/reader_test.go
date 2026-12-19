package engine

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// readerStore opens dir the way a local `opentrace mcp` does.
func readerStore(t *testing.T, dir string) *Store {
	t.Helper()
	opts := DefaultOptions()
	opts.Reader = true
	s, err := NewStore(dir, opts)
	if err != nil {
		t.Fatalf("NewStore(reader): %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

type fileState struct {
	size int64
	mod  time.Time
	mode fs.FileMode
}

// snapshotDir records every file and directory under dir.
func snapshotDir(t *testing.T, dir string) map[string]fileState {
	t.Helper()
	out := map[string]fileState{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = fileState{size: fi.Size(), mod: fi.ModTime(), mode: fi.Mode()}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return out
}

// countRows is how many rows s sees around base.
func countRows(t *testing.T, s *Store, base time.Time) int {
	t.Helper()
	counts, err := s.CountByLevel(base.Add(-time.Hour), base.Add(3*time.Hour), "", "")
	if err != nil {
		t.Fatalf("CountByLevel: %v", err)
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

// rotateOnly rotates the owner's WAL the way SealCurrentHour does but stops
// before the seal, leaving the hour in its sealing_*.wal.
func rotateOnly(t *testing.T, s *Store) (path string, hour int64, rows int) {
	t.Helper()
	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	path, hour, rows, err := s.writer.Rotate()
	if err != nil || rows == 0 {
		t.Fatalf("Rotate: %v (rows %d)", err, rows)
	}
	s.pendingSeals[hour] = path
	if ls := s.live[hour]; ls != nil {
		ls.walPath = path
	}
	s.liveRows.Store(0)
	return path, hour, rows
}

// TestReaderStoreChangesNothing: a reader opened on the data dir of a running
// owner — a sealed hour, a live hour with uncommitted progressive chunks and
// an unchunked WAL tail — answers every query like the owner and leaves every
// file and directory exactly as it found it, including on Close.
func TestReaderStoreChangesNothing(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	written, err := owner.Ingest(liveBatch(base, 0, 900))
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.SealCurrentHour(); err != nil {
		t.Fatal(err)
	}
	more, err := owner.Ingest(liveBatch(base, 900, 1500))
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Ingest(liveBatch(base, 2400, 300)); err != nil {
		t.Fatal(err)
	}
	ids := []int64{written[5].ID, more[10].ID, more[len(more)-1].ID}
	want := liveAnswers(t, owner, base, ids)
	before := snapshotDir(t, dir)

	reader := readerStore(t, dir)
	sameAnswers(t, "reader", liveAnswers(t, reader, base, ids), want)
	if got := countRows(t, reader, base); got != 2700 {
		t.Fatalf("reader sees %d rows, want 2700", got)
	}
	if _, err := reader.Ingest(liveBatch(base, 0, 1)); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Ingest on a reader: %v, want ErrReadOnly", err)
	}
	if err := reader.SealCurrentHour(); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("SealCurrentHour on a reader: %v, want ErrReadOnly", err)
	}
	if err := reader.SealLiveChunks(); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("SealLiveChunks on a reader: %v, want ErrReadOnly", err)
	}
	if _, err := reader.Prune(time.Nanosecond); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Prune on a reader: %v, want ErrReadOnly", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if after := snapshotDir(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatalf("the reader changed the data dir:\nbefore %v\nafter  %v", before, after)
	}
}

// TestReaderLeavesAnUnsealedEarlierHourAlone: an hour directory older than
// the clock whose WAL is not sealed yet is, to its owner, either the hour it is
// still writing just past the turn of the hour or an orphan its own recovery
// will seal. A reader must read it and leave it be: running recovery there
// renamed and sealed a WAL the owner still had open.
func TestReaderLeavesAnUnsealedEarlierHourAlone(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	if _, err := owner.Ingest(liveBatch(base, 0, 400)); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, SegmentDirName(owner.writer.SegmentHour()))
	earlier := filepath.Join(dir, SegmentDirName(owner.writer.SegmentHour()-2))
	if err := os.Rename(current, earlier); err != nil {
		t.Fatal(err)
	}
	before := snapshotDir(t, dir)

	reader := readerStore(t, dir)
	if got := countRows(t, reader, base); got != 400 {
		t.Fatalf("reader sees %d rows, want 400", got)
	}
	reader.Close()
	if after := snapshotDir(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatalf("the reader changed the data dir:\nbefore %v\nafter  %v", before, after)
	}
}

// TestReaderOnMissingDirCreatesNothing: a reader pointed at a data dir that
// does not exist yet reads it as empty instead of creating it.
func TestReaderOnMissingDirCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	reader := readerStore(t, dir)
	if got := countRows(t, reader, time.Now()); got != 0 {
		t.Fatalf("reader sees %d rows in a missing dir", got)
	}
	reader.Close()
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the reader created %s: %v", dir, err)
	}
}

// TestReaderSeesRowsTheWriterAppends: rows the owner appends after the reader
// opened — and after the reader cached the WAL — show up on its next query,
// and a torn record at the end of the WAL (an append caught mid-write) hides
// only itself.
func TestReaderSeesRowsTheWriterAppends(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	reader := readerStore(t, dir)
	if got := countRows(t, reader, base); got != 0 {
		t.Fatalf("reader sees %d rows before any ingest", got)
	}
	written, err := owner.Ingest(liveBatch(base, 0, 500))
	if err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, reader, base); got != 500 {
		t.Fatalf("reader sees %d rows, want 500", got)
	}
	if _, err := owner.Ingest(liveBatch(base, 500, 250)); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, reader, base); got != 750 {
		t.Fatalf("reader sees %d rows after a second append, want 750", got)
	}
	got, err := reader.GetByID(written[42].ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Message != written[42].Message {
		t.Fatalf("GetByID returned %q, want %q", got.Message, written[42].Message)
	}

	// A partial record: a length prefix promising more bytes than follow.
	f, err := os.OpenFile(owner.writer.WALPath(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{200, 0, 0, 0, 1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got := countRows(t, reader, base); got != 750 {
		t.Fatalf("reader sees %d rows past a torn tail, want 750", got)
	}
	fresh := readerStore(t, dir)
	if got := countRows(t, fresh, base); got != 750 {
		t.Fatalf("a fresh reader sees %d rows past a torn tail, want 750", got)
	}
}

// TestReaderSurvivesRotationAndSeal: the owner rotates the hour the reader has
// already read (renaming the WAL under its pinned handle), starts writing the
// next hour, then commits the rotated hour as a segment and deletes its WAL.
// At every step the reader sees each row exactly once.
func TestReaderSurvivesRotationAndSeal(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	if _, err := owner.Ingest(liveBatch(base, 0, 600)); err != nil {
		t.Fatal(err)
	}
	reader := readerStore(t, dir)
	if got := countRows(t, reader, base); got != 600 {
		t.Fatalf("reader sees %d rows, want 600", got)
	}
	if err := owner.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, reader, base); got != 600 {
		t.Fatalf("after the owner's live chunks the reader sees %d rows, want 600", got)
	}

	path, hour, rows := rotateOnly(t, owner)
	if got := countRows(t, reader, base); got != 600 {
		t.Fatalf("mid-rotation the reader sees %d rows, want 600", got)
	}
	if _, err := owner.Ingest(liveBatch(base, 600, 200)); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, reader, base); got != 800 {
		t.Fatalf("with the next hour started the reader sees %d rows, want 800", got)
	}

	if err := owner.sealPending(hour, path, rows); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the seal left its WAL behind: %v", err)
	}
	if got := countRows(t, reader, base); got != 800 {
		t.Fatalf("after the seal the reader sees %d rows, want 800", got)
	}

	if err := owner.SealCurrentHour(); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Ingest(liveBatch(base, 800, 100)); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, reader, base); got != 900 {
		t.Fatalf("after a second seal the reader sees %d rows, want 900", got)
	}
	sameAnswers(t, "reader after seals", liveAnswers(t, reader, base, nil), liveAnswers(t, owner, base, nil))
}

// setSegmentFormat rewrites a sealed segment's meta.json to claim version, as
// an older build would have written it.
func setSegmentFormat(t *testing.T, segDir string, version int) {
	t.Helper()
	metaPath := filepath.Join(segDir, "meta.json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	meta["format_version"] = version
	if data, err = json.Marshal(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestReaderRefusesOldFormatSegments: a reader refuses a segment in a storage
// format this build does not read, as the owner does, rather than answering
// as if its hour were empty — both at open and for a segment sealed after it
// opened.
func TestReaderRefusesOldFormatSegments(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	if _, err := owner.Ingest(liveBatch(base, 0, 300)); err != nil {
		t.Fatal(err)
	}
	reader := readerStore(t, dir)
	if got := countRows(t, reader, base); got != 300 {
		t.Fatalf("reader sees %d rows, want 300", got)
	}
	path, hour, rows := rotateOnly(t, owner)
	if err := owner.sealPending(hour, path, rows); err != nil {
		t.Fatalf("seal: %v", err)
	}
	setSegmentFormat(t, filepath.Join(dir, SegmentDirName(hour)), 2)

	var ferr *FormatError
	_, err := reader.CountByLevel(base.Add(-time.Hour), base.Add(3*time.Hour), "", "")
	if !errors.As(err, &ferr) || ferr.Version != 2 {
		t.Fatalf("CountByLevel over an old-format segment: %v", err)
	}
	start, end := base.Add(-time.Hour), base.Add(3*time.Hour)
	if _, err := reader.Search(SearchParams{Start: &start, End: &end, Limit: 10}); !errors.As(err, &ferr) {
		t.Fatalf("Search over an old-format segment: %v", err)
	}
	if _, err := reader.GetByID(IDForPosition(hour, 0)); !errors.As(err, &ferr) {
		t.Fatalf("GetByID over an old-format segment: %v", err)
	}

	before := snapshotDir(t, dir)
	opts := DefaultOptions()
	opts.Reader = true
	if _, err := NewStore(dir, opts); !errors.As(err, &ferr) || ferr.Version != 2 {
		t.Fatalf("NewStore(reader) over an old-format segment: %v", err)
	}
	if after := snapshotDir(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("refusing the dir changed it:\nbefore %v\nafter  %v", before, after)
	}
}
