package chunk

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// blockTestEntries is a mix of every column shape: dense and sparse values,
// nulls, ints that are zero (null) and non-zero, and a body on some rows.
func blockTestEntries(n int) []Entry {
	entries := make([]Entry, n)
	yes, no := true, false
	for i := range entries {
		e := Entry{ID: int64(1000 + i), Ts: int64(5_000_000 - i*7), ReceivedAt: int64(9_000 + i),
			Level: []string{"info", "warn", "error"}[i%3], Service: fmt.Sprintf("svc-%d", i%5),
			Message: fmt.Sprintf("message %d %s", i, string(make([]byte, i%40))), Env: "prod",
			TraceID: fmt.Sprintf("%032x", i*7919), RequestID: fmt.Sprintf("req-%d", i)}
		if i%4 == 0 {
			e.Path, e.DurationMs, e.Body = "/p", i, []byte(fmt.Sprintf(`{"i":%d}`, i))
		}
		if i%9 == 0 {
			e.NPlusOne = &yes
		} else if i%9 == 1 {
			e.NPlusOne = &no
		}
		if i%11 == 0 {
			e.Status = 200 + i%3
		}
		if i >= n/2 {
			e.JobClass = "Mailer" // a column that is null in the first blocks only
		}
		entries[i] = e
	}
	return entries
}

func writeBlockChunk(t *testing.T, entries []Entry, blockRows int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chunk_000.col")
	w, err := NewBlockWriter(path, entries, blockRows)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteAllColumns(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestBlockChunkMatchesLegacyChunk pins the block format to the single-frame
// one: for every column, the whole-column and row-selective reads of a v3
// chunk must equal the whole-column reads of a v2 chunk of the same rows, for
// block sizes that divide the chunk, leave a short last block, and exceed it.
func TestBlockChunkMatchesLegacyChunk(t *testing.T) {
	const n = 3001
	entries := blockTestEntries(n)
	legacy, err := OpenReader(writeChunk(t, entries))
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()

	for _, blockRows := range []int{1, 7, 64, 1000, 3001, 5000} {
		t.Run(fmt.Sprintf("block=%d", blockRows), func(t *testing.T) {
			r, err := OpenReader(writeBlockChunk(t, entries, blockRows))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if r.Version != Version || r.BlockRows() != blockRows || r.Blocks() != (n+blockRows-1)/blockRows {
				t.Fatalf("version %d, block rows %d, blocks %d", r.Version, r.BlockRows(), r.Blocks())
			}
			for _, col := range Schema {
				want, err := legacy.ReadColumn(col.Name)
				if err != nil {
					t.Fatalf("legacy %s: %v", col.Name, err)
				}
				got, err := r.ReadColumn(col.Name)
				if err != nil {
					t.Fatalf("block %s: %v", col.Name, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("column %s differs from the single-frame chunk", col.Name)
				}
			}
			rng := rand.New(rand.NewSource(int64(blockRows)))
			for trial := 0; trial < 10; trial++ {
				checkRowReaders(t, r, randomRows(rng, n+5))
			}
			checkRowReaders(t, r, nil)
			edges := []int{0, blockRows - 1, blockRows, n - 1, n, n + 10}
			slices.Sort(edges)
			checkRowReaders(t, r, slices.Compact(edges))
		})
	}
}

// TestBlockReadDecodesOnlyTheBlocksAsked shows a row read touches only its own
// block: corrupting every other block of a column leaves it readable.
// The layout is block-major, so the corrupted blocks sit between intact
// blocks of other columns.
func TestBlockReadDecodesOnlyTheBlocksAsked(t *testing.T) {
	const n, blockRows = 1000, 100
	entries := blockTestEntries(n)
	path := writeBlockChunk(t, entries, blockRows)
	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := r.directory["message"]
	r.Close()

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for b, ext := range entry.Blocks {
		if b != 4 {
			garbage := make([]byte, ext.Size)
			for i := range garbage {
				garbage[i] = 0xAB
			}
			if _, err := f.WriteAt(garbage, int64(ext.Offset)); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.Close()

	r, err = OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.ReadZstdBlockStringsAt("message", []int{400, 457, 499})
	if err != nil {
		t.Fatalf("read inside the intact block: %v", err)
	}
	for k, row := range []int{400, 457, 499} {
		if got[k] != entries[row].Message {
			t.Fatalf("row %d: got %q", row, got[k])
		}
	}
	if _, err := r.ReadZstdBlockStringsAt("message", []int{399}); err == nil {
		t.Fatal("reading a corrupted block succeeded")
	}
	if _, err := r.ReadZstdBlockStrings("message"); err == nil {
		t.Fatal("whole-column read over corrupted blocks succeeded")
	}
}

// TestOpenReaderRejectsCorruptBlockTable guards the block table the same way
// the header is guarded: a bad block size or block end must be an error.
func TestOpenReaderRejectsCorruptBlockTable(t *testing.T) {
	path := writeBlockChunk(t, blockTestEntries(300), 64)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := func(name string, mutate func([]byte)) {
		t.Helper()
		b := append([]byte(nil), data...)
		mutate(b)
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if r, err := OpenReader(p); err == nil {
			r.Close()
			t.Fatalf("%s: OpenReader accepted a corrupt chunk", name)
		}
	}
	corrupt("zero-block-rows", func(b []byte) { binary.LittleEndian.PutUint32(b[headerBlockRowsOffset:], 0) })
	corrupt("wrong-block-rows", func(b []byte) { binary.LittleEndian.PutUint32(b[headerBlockRowsOffset:], 100) })
	dirOffset := binary.LittleEndian.Uint64(data[16:])
	// First directory entry: [u16 count][u8 len]["id"][u8 type][u64][u32][u32][u32 blocks][u64 offset, u32 size]...
	firstBlock := int(dirOffset) + 2 + 1 + len("id") + 1 + 8 + 4 + 4 + 4
	corrupt("block-past-data", func(b []byte) { binary.LittleEndian.PutUint64(b[firstBlock:], dirOffset) })
	corrupt("block-size-mismatch", func(b []byte) { binary.LittleEndian.PutUint32(b[firstBlock+8:], 1) })
}

// TestReopenWithLayoutReadsTheSame: a Layout kept from one open serves later
// opens of the same file without re-reading its directory.
func TestReopenWithLayoutReadsTheSame(t *testing.T) {
	entries := blockTestEntries(700)
	path := writeBlockChunk(t, entries, 64)
	first, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	layout := first.Layout
	first.Close()

	r, err := OpenReaderLayout(path, layout)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.EntryCount != len(entries) || r.Version != Version || r.BlockRows() != 64 {
		t.Fatalf("reopened: %d entries, version %d, block rows %d", r.EntryCount, r.Version, r.BlockRows())
	}
	msgs, err := r.ReadZstdBlockStringsAt("message", []int{3, 64, 699})
	if err != nil {
		t.Fatal(err)
	}
	for k, row := range []int{3, 64, 699} {
		if msgs[k] != entries[row].Message {
			t.Fatalf("row %d: %q", row, msgs[k])
		}
	}
}
