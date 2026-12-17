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
	Version = 2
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
)

// DirectoryEntry describes one column in the chunk footer.
type DirectoryEntry struct {
	Name           string
	Type           ColumnType
	Offset         uint64
	CompressedSize uint32
	RawSize        uint32
	NullCount      uint32
}

// Writer writes a columnar chunk file from rows held in memory. A caller that
// can produce rows one at a time should use Builder instead.
type Writer struct {
	f         *os.File
	entries   []Entry
	count     int
	offset    uint64
	directory []DirectoryEntry
}

// NewWriter creates a chunk writer that will write to the given path.
// Entries must be provided upfront (collected during seal pass 1).
func NewWriter(path string, entries []Entry) (*Writer, error) {
	w, err := createChunkFile(path, len(entries))
	if err != nil {
		return nil, err
	}
	w.entries = entries
	return w, nil
}

// createChunkFile creates path with a placeholder header for count rows.
func createChunkFile(path string, count int) (*Writer, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create chunk: %w", err)
	}

	w := &Writer{
		f:      f,
		count:  count,
		offset: HeaderSize, // skip header, write it at the end
	}

	// Write placeholder header (will be overwritten at close)
	if _, err := f.Write(make([]byte, HeaderSize)); err != nil {
		f.Close()
		return nil, fmt.Errorf("write header placeholder: %w", err)
	}

	return w, nil
}

// WriteAllColumns encodes and writes all 32 columns.
func (w *Writer) WriteAllColumns() error {
	b := NewBuilder(len(w.entries))
	for i := range w.entries {
		b.Add(&w.entries[i])
	}
	return w.writeColumns(b)
}

// writeColumns encodes and writes every column of b in schema order,
// releasing each column's memory once it is written.
func (w *Writer) writeColumns(b *Builder) error {
	for i := range b.cols {
		col := b.cols[i].def
		data, nullCount, err := b.cols[i].encode()
		if err != nil {
			return fmt.Errorf("encode column %s: %w", col.Name, err)
		}
		b.cols[i] = columnBuilder{def: col}

		n, err := w.f.Write(data)
		if err != nil {
			return fmt.Errorf("write column %s: %w", col.Name, err)
		}

		w.directory = append(w.directory, DirectoryEntry{
			Name:           col.Name,
			Type:           col.Type,
			Offset:         w.offset,
			CompressedSize: uint32(n),
			NullCount:      uint32(nullCount),
		})
		w.offset += uint64(n)
	}
	return nil
}

// Close writes the directory footer and header, then closes the file.
func (w *Writer) Close() error {
	// Write directory at current offset
	dirOffset := w.offset
	dirData := marshalDirectory(w.directory)
	if _, err := w.f.Write(dirData); err != nil {
		w.f.Close()
		return fmt.Errorf("write directory: %w", err)
	}

	// Write header at beginning of file
	header := make([]byte, HeaderSize)
	copy(header[0:4], Magic)
	binary.LittleEndian.PutUint16(header[4:], Version)
	binary.LittleEndian.PutUint32(header[8:], uint32(w.count))
	binary.LittleEndian.PutUint16(header[12:], uint16(len(w.directory)))
	binary.LittleEndian.PutUint64(header[16:], dirOffset)

	if _, err := w.f.WriteAt(header, 0); err != nil {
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
func marshalDirectory(entries []DirectoryEntry) []byte {
	buf := binary.LittleEndian.AppendUint16(nil, uint16(len(entries)))
	for _, e := range entries {
		buf = append(buf, byte(len(e.Name)))
		buf = append(buf, e.Name...)
		buf = append(buf, byte(e.Type))
		buf = binary.LittleEndian.AppendUint64(buf, e.Offset)
		buf = binary.LittleEndian.AppendUint32(buf, e.CompressedSize)
		buf = binary.LittleEndian.AppendUint32(buf, e.NullCount)
	}
	return buf
}
