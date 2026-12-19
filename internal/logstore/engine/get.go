package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// ErrEntryNotFound reports that no entry with the requested ID exists. Callers
// (and the store adapter, which maps it to store.ErrNotFound) must be able to
// tell a genuine 404 apart from an I/O failure, which used to be impossible
// because every failure came back as an ad-hoc error string.
var ErrEntryNotFound = errors.New("log entry not found")

// GetByID retrieves a single entry by composite ID.
func (s *Store) GetByID(id int64) (*chunk.Entry, error) {
	hour, _, _ := DecodeID(id)

	segments, srcs := s.segments, []walSource(nil)
	if s.reader != nil {
		var err error
		if segments, srcs, err = s.readerView(); err != nil {
			return nil, err
		}
	}
	seg := segments.FindSegmentByID(id)
	if seg == nil {
		// Not in a sealed segment: the chunked prefix of an unsealed hour, or
		// failing that the WAL rows after it.
		if view := s.liveView(hour); view != nil {
			if _, _, ok := locatePhysicalChunk(view.Meta, id); ok {
				seg = view
			}
		}
	}
	if seg == nil {
		if srcs == nil {
			srcs = s.walPaths()
		}
		return findInWALs(s.walCache, srcs, id)
	}

	chunkNum, row, ok := locatePhysicalChunk(seg.Meta, id)
	if !ok {
		return nil, fmt.Errorf("%w: entry ID %d", ErrEntryNotFound, id)
	}
	chunkPath := filepath.Join(seg.DirPath, fmt.Sprintf("chunk_%03d.col", chunkNum))
	r, err := s.openChunk(chunkPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Retention can delete the segment between the lookup and the open.
			return nil, fmt.Errorf("%w: entry ID %d", ErrEntryNotFound, id)
		}
		return nil, fmt.Errorf("open chunk for ID %d (hour=%d chunk=%d): %w", id, hour, chunkNum, err)
	}
	defer r.Close()

	if row >= r.EntryCount {
		return nil, fmt.Errorf("%w: entry ID %d (row %d of %d)", ErrEntryNotFound, id, row, r.EntryCount)
	}

	entries, err := projectRows(newCachedChunkColumns(r, s.columns, chunkPath), []int{row}, true)
	if err != nil {
		return nil, err
	}
	return &entries[0], nil
}

func locatePhysicalChunk(meta *SegmentMeta, id int64) (chunkIndex, row int, ok bool) {
	if meta == nil {
		return 0, 0, false
	}
	for _, cm := range meta.Chunks {
		if id < cm.IDRange[0] || id > cm.IDRange[1] {
			continue
		}
		return cm.Index, int(id - cm.IDRange[0]), true
	}
	return 0, 0, false
}

// GetBody retrieves just the body blob for an entry.
func (s *Store) GetBody(id int64) (json.RawMessage, error) {
	entry, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	return entry.Body, nil
}
