package engine

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// ErrReadOnly is returned by every write to a store opened with
// Options.Reader.
var ErrReadOnly = errors.New("log store is open read-only")

// A reader store (Options.Reader) shares a data directory with the process
// that owns it, such as a local `opentrace mcp` next to `opentrace serve`. It
// must never change anything there: the owner's WAL writer, seals, recovery
// and retention all assume they are the only hand on the directory, and an
// open WAL writer, a recovery rename or a stray file from a second process is
// exactly the kind of interference that loses data.
//
// So a reader holds no WAL writer and runs no recovery. It opens files only to
// read them, and rebuilds its view of the directory on every query instead:
//   - an hour directory with a completion marker is a sealed segment, read
//     like the owner reads it;
//   - any other hour directory is read from its WAL files (active.wal and a
//     rotated sealing_*.wal) in full. The owner's progressively sealed chunks
//     of such an hour are not committed and are ignored.
//
// Both halves come from one pass over the directory, and each WAL is opened
// before its directory's marker is checked a final time: the owner deletes a
// WAL only after the marker is durable, so an hour is read either from its
// segment or from a WAL handle that holds every row, never from neither. The
// handle stays open across queries and is read by offset, so a rotation that
// renames the file under it changes nothing for the reader.
type readerState struct {
	dataDir string

	mu sync.Mutex
	// segments caches the meta of sealed hour directories, by name.
	segments map[string]*LoadedSegment
	// pins holds an open handle for each WAL path the last refresh used.
	pins map[string]*os.File
}

// maxReaderDirRetries bounds how often refresh re-lists an unsealed hour
// whose WAL moved between listing it and opening it.
const maxReaderDirRetries = 3

func newReaderState(dataDir string) *readerState {
	return &readerState{
		dataDir:  dataDir,
		segments: make(map[string]*LoadedSegment),
		pins:     make(map[string]*os.File),
	}
}

// refresh re-reads the directory and publishes its sealed segments to sm. It
// returns them again as a private view, which with the WAL sources of every
// unsealed hour is one consistent snapshot: sm itself may be replaced by a
// concurrent refresh that already counts an hour as sealed whose WAL this one
// returned. dropped lists the WAL paths the previous refresh used that are
// gone now.
//
// A sealed segment in a storage format this build does not read fails the
// refresh with a *FormatError, as it fails the owner's startup: leaving it out
// would answer queries as if its hour held nothing.
func (r *readerState) refresh(sm *SegmentManager) (view *SegmentManager, srcs []walSource, dropped []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	dirs, lerr := os.ReadDir(r.dataDir)
	if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		slog.Warn("log reader: cannot list data dir", "error", lerr)
	}
	var segs []*LoadedSegment
	srcs = []walSource{}
	seenSegs := make(map[string]bool)
	seenPins := make(map[string]bool)
	for _, d := range dirs {
		hour := parseSegmentHour(d.Name())
		if !d.IsDir() || hour <= 0 {
			continue
		}
		dir := filepath.Join(r.dataDir, d.Name())
		if seg := r.segments[d.Name()]; seg != nil {
			segs = append(segs, seg)
			seenSegs[d.Name()] = true
			continue
		}
		dirSrcs, sealed := r.resolveHour(dir)
		if sealed {
			seg, ferr := r.loadSegment(dir, d.Name(), hour)
			if ferr != nil && err == nil {
				err = ferr
			}
			if seg != nil {
				segs = append(segs, seg)
				seenSegs[d.Name()] = true
			}
			continue
		}
		for _, src := range dirSrcs {
			seenPins[src.path] = true
		}
		srcs = append(srcs, dirSrcs...)
	}

	for name := range r.segments {
		if !seenSegs[name] {
			delete(r.segments, name) // pruned by the owner
		}
	}
	// A handle no longer listed is dropped, not closed: a query that took it
	// from an earlier refresh may still be reading it, and the runtime closes
	// it once nothing references it.
	for path := range r.pins {
		if !seenPins[path] {
			delete(r.pins, path)
			dropped = append(dropped, path)
		}
	}

	sort.Slice(segs, func(i, j int) bool { return segs[i].Hour < segs[j].Hour })
	sm.replace(segs)
	return &SegmentManager{dataDir: r.dataDir, segments: segs}, srcs, dropped, err
}

// resolveHour returns the WAL sources of an hour directory, or sealed=true
// once it holds a committed segment. Caller holds r.mu.
func (r *readerState) resolveHour(dir string) (srcs []walSource, sealed bool) {
	for range maxReaderDirRetries {
		if IsSealComplete(dir) {
			return nil, true
		}
		paths := readerWALPaths(dir)
		srcs = srcs[:0]
		moved := false
		for _, path := range paths {
			f, err := r.pin(path)
			if err != nil {
				moved = true
				break
			}
			srcs = append(srcs, walSource{path: path, file: f})
		}
		// Checked after the handles are open: the owner removes a WAL only
		// once the marker is durable, so no marker here means every handle
		// above holds all of its rows.
		if IsSealComplete(dir) {
			return nil, true
		}
		if !moved {
			return srcs, false
		}
	}
	slog.Warn("log reader: WAL kept moving while being opened; skipping hour for this query", "dir", filepath.Base(dir))
	return nil, false
}

// readerWALPaths lists the WAL files of an unsealed hour directory. A
// quarantined *.wal.corrupt is skipped, as the owner skips it.
func readerWALPaths(dir string) []string {
	var paths []string
	if _, err := os.Stat(filepath.Join(dir, "active.wal")); err == nil {
		paths = append(paths, filepath.Join(dir, "active.wal"))
	}
	sealing, _ := filepath.Glob(filepath.Join(dir, "sealing_*.wal"))
	return append(paths, sealing...)
}

// pin returns an open read-only handle on path, reusing the previous one while
// path still names the same file. Caller holds r.mu.
func (r *readerState) pin(path string) (*os.File, error) {
	byName, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if f := r.pins[path]; f != nil {
		if byHandle, err := f.Stat(); err == nil && os.SameFile(byName, byHandle) {
			return f, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r.pins[path] = f
	return f, nil
}

// loadSegment reads a sealed directory's meta.json once and caches it. A
// segment in another storage format is not cached and returns a *FormatError.
// Caller holds r.mu.
func (r *readerState) loadSegment(dir, name string, hour int64) (*LoadedSegment, error) {
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		slog.Warn("log reader: cannot read meta.json", "dir", name, "error", err)
		return nil, nil
	}
	var meta SegmentMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		slog.Warn("log reader: invalid meta.json", "dir", name, "error", err)
		return nil, nil
	}
	if meta.FormatVersion != segmentFormatVersion {
		return nil, &FormatError{DataDir: r.dataDir, Segment: name, Version: meta.FormatVersion}
	}
	seg := &LoadedSegment{Hour: hour, DirName: name, DirPath: dir, Meta: &meta}
	r.segments[name] = seg
	return seg, nil
}

// readerView refreshes a reader store's view of its directory.
func (s *Store) readerView() (*SegmentManager, []walSource, error) {
	view, srcs, dropped, err := s.reader.refresh(s.segments)
	for _, path := range dropped {
		s.walCache.forget(path)
	}
	return view, srcs, err
}

// close releases every pinned handle. Queries must have finished.
func (r *readerState) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for path, f := range r.pins {
		f.Close()
		delete(r.pins, path)
	}
}
