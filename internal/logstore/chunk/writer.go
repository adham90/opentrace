package chunk

import (
	"encoding/binary"
	"fmt"
	"os"

	enc "github.com/adham90/opentrace/internal/logstore/encoding"
)

// File format constants.
const (
	Magic = "OTCL"
	// Version is the format version written by this build.
	//
	// v1 framed every string value with a bare uint16 length, which wrapped for
	// values over 65535 bytes and misframed the rest of the column. v2 uses the
	// extended framing (enc.LenExtended). Only the string framing changed, so v1
	// files are still readable — see readerLenFormat.
	//
	// v3 splits every column into blocks of BlockRows rows, each encoded on its
	// own with the v2 column encoding, and records each block's extent in the
	// directory. A block is independently decodable, so reading a few rows
	// decompresses only the blocks that hold them instead of the whole column.
	// The file is laid out block-major: block b of every column is stored
	// together (a block group), so the rows of one block — a projected search
	// hit — are one read rather than one per column.
	Version = 3
	// LegacyVersion is the single-frame-per-column format NewWriter writes.
	LegacyVersion = 2
	// DefaultBlockRows is the block size NewBlockWriter callers use unless
	// they have a reason not to.
	DefaultBlockRows = 1024
	// MinReadableVersion is the oldest chunk version this build can read.
	MinReadableVersion = 1
	HeaderSize         = 64

	// Sanity bounds for header/directory fields read off disk, used to reject
	// corrupt chunks before allocating. A chunk holds at most 50k rows; the
	// generous caps leave headroom while still stopping multi-GB allocations.
	maxChunkEntries = 1 << 20 // 1,048,576 (chunk cap is 50k; wide margin)
	maxChunkColumns = 256     // column schema is small and fixed

	// maxBitpackDictEntries caps the dictionary of a bitpacked column. Bitpack
	// indices are uint8 packed into at most 8 bits, so a wider dictionary cannot
	// be represented (and BitsNeeded would panic in BitpackEncode).
	maxBitpackDictEntries = 256

	// headerBlockRowsOffset is where a v3 header stores its block size.
	headerBlockRowsOffset = 24
)

// DirectoryEntry describes one column in the chunk footer.
type DirectoryEntry struct {
	Name           string
	Type           ColumnType
	Offset         uint64
	CompressedSize uint32
	RawSize        uint32
	NullCount      uint32
	// Blocks holds the file extent of each of the column's blocks. A v1/v2
	// column is a single block at [Offset, Offset+CompressedSize).
	Blocks []BlockExtent
}

// BlockExtent is where one column block is stored in the file.
type BlockExtent struct {
	Offset uint64
	Size   uint32
}

// Writer writes a columnar chunk file from rows held in memory. A caller that
// can produce rows one at a time should use Builder instead; Writer is built
// on it, so both produce identical files.
type Writer struct {
	f       *os.File
	entries []Entry
	// blockRows is the v3 block size; zero writes the legacy v2 format.
	blockRows int
	b         *Builder
}

// NewWriter creates a chunk writer that writes the legacy single-frame (v2)
// format to the given path. Entries must be provided upfront (collected during
// seal pass 1).
func NewWriter(path string, entries []Entry) (*Writer, error) {
	return newWriter(path, entries, 0)
}

// NewBlockWriter creates a chunk writer for the block-granular (v3) format,
// with every column split into blocks of blockRows rows.
func NewBlockWriter(path string, entries []Entry, blockRows int) (*Writer, error) {
	if blockRows < 1 {
		return nil, fmt.Errorf("block rows must be positive, got %d", blockRows)
	}
	return newWriter(path, entries, blockRows)
}

func newWriter(path string, entries []Entry, blockRows int) (*Writer, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create chunk: %w", err)
	}

	// Write placeholder header (will be overwritten at close)
	if _, err := f.Write(make([]byte, HeaderSize)); err != nil {
		f.Close()
		return nil, fmt.Errorf("write header placeholder: %w", err)
	}

	return &Writer{f: f, entries: entries, blockRows: blockRows}, nil
}

// WriteAllColumns encodes and writes every column of the schema.
func (w *Writer) WriteAllColumns() error {
	b := NewBuilder(len(w.entries), w.blockRows)
	for i := range w.entries {
		b.Add(&w.entries[i])
	}
	if err := b.finish(); err != nil {
		return err
	}
	if _, err := w.f.Write(b.data); err != nil {
		return fmt.Errorf("write columns: %w", err)
	}
	b.data = nil
	w.b = b
	return nil
}

// Close writes the directory footer and header, then closes the file.
func (w *Writer) Close() error {
	b := w.b
	if b == nil {
		b = &Builder{n: len(w.entries), blockRows: w.blockRows}
	}
	dirOffset := uint64(HeaderSize + b.size)
	if _, err := w.f.Write(b.marshalDirectory()); err != nil {
		w.f.Close()
		return fmt.Errorf("write directory: %w", err)
	}
	if _, err := w.f.WriteAt(b.header(dirOffset), 0); err != nil {
		w.f.Close()
		return fmt.Errorf("write header: %w", err)
	}

	// Flush to disk before returning so the sealed chunk is durable. The seal
	// path deletes the source WAL once sealing "succeeds"; without this fsync a
	// crash could lose the segment (page cache only) and the WAL both.
	if err := w.f.Sync(); err != nil {
		w.f.Close()
		return fmt.Errorf("fsync chunk: %w", err)
	}
	return w.f.Close()
}

// serializeDictOnly writes a dictionary as [2 bytes count][length-prefixed entries].
// Entries use the extended length framing (chunk v2).
func serializeDictOnly(dict []string) []byte {
	buf := binary.LittleEndian.AppendUint16(nil, uint16(len(dict)))
	for _, s := range dict {
		buf = enc.AppendLenString(buf, s)
	}
	return buf
}

// marshalDirectory serializes the column directory.
// Format: [2 bytes entry_count] [entries: 1-byte name_len + name + 1-byte type + 8-byte offset + 4-byte compressed_size + 4-byte null_count]
// v3 entries continue with [4-byte block_count][block_count × (8-byte offset + 4-byte size)].
func marshalDirectory(entries []DirectoryEntry, version int) []byte {
	buf := binary.LittleEndian.AppendUint16(nil, uint16(len(entries)))
	for _, e := range entries {
		buf = append(buf, byte(len(e.Name)))
		buf = append(buf, e.Name...)
		buf = append(buf, byte(e.Type))
		buf = binary.LittleEndian.AppendUint64(buf, e.Offset)
		buf = binary.LittleEndian.AppendUint32(buf, e.CompressedSize)
		buf = binary.LittleEndian.AppendUint32(buf, e.NullCount)
		if version >= Version {
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(e.Blocks)))
			for _, b := range e.Blocks {
				buf = binary.LittleEndian.AppendUint64(buf, b.Offset)
				buf = binary.LittleEndian.AppendUint32(buf, b.Size)
			}
		}
	}
	return buf
}
