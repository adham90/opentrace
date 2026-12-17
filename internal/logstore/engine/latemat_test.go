package engine

import (
	"path/filepath"
	"testing"

	chunkpkg "github.com/adham90/opentrace/internal/logstore/chunk"
)

// TestSealedSearchMaterializesOnlyThePage pins late materialization: a 50-row
// search over a sealed chunk may decode its filter columns in full, but every
// other column only for the rows on the page.
//
// It used to decode every column of the chunk for the candidate rows — through
// the whole-column decoders, which build a value per row of the chunk — so one
// page cost more than decoding the entire chunk. The column cache is disabled
// so each search pays for exactly what it decodes, and the yardstick is
// measured in the same process, which keeps the assertion deterministic and
// machine-independent.
func TestSealedSearchMaterializesOnlyThePage(t *testing.T) {
	if testing.Short() {
		t.Skip("seals 20k rows")
	}
	const rows = 20000
	opts := DefaultOptions()
	opts.ColumnCacheBytes = 0
	s, base := benchStoreOpts(t, rows, 0, opts)
	start, end := benchRange(base)
	params := SearchParams{Start: &start, End: &end, Limit: 50}

	segs := s.segments.AllSegments()
	if len(segs) != 1 || len(segs[0].Meta.Chunks) != 1 {
		t.Fatalf("want one sealed segment with one chunk, got %d segments", len(segs))
	}
	chunkPath := filepath.Join(segs[0].DirPath, "chunk_000.col")

	wholeChunk := allocBytesPerRun(t, func() {
		r, err := chunkpkg.OpenReader(chunkPath)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		for _, col := range chunkpkg.Schema {
			if _, err := r.ReadColumn(col.Name); err != nil {
				t.Fatal(err)
			}
		}
	})
	page := allocBytesPerRun(t, func() {
		res, err := s.Search(params)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Entries) != 50 {
			t.Fatalf("got %d entries, want 50", len(res.Entries))
		}
	})
	t.Logf("50-row page: %d bytes; decoding the whole chunk: %d bytes", page, wholeChunk)
	if page*4 > wholeChunk {
		t.Errorf("a 50-row page allocated %d bytes, more than a quarter of decoding the whole %d-row chunk (%d bytes): "+
			"columns are being materialized for rows that are not on the page", page, rows, wholeChunk)
	}
}

// BenchmarkSealedPageSearch120k times a 50-row search over one sealed hour of
// 120k rows, with the shared column cache at its default size and disabled.
func BenchmarkSealedPageSearch120k(b *testing.B) {
	const rows = 120000
	for _, cache := range []struct {
		name  string
		bytes int64
	}{{"cache=default", defaultColumnCacheBytes}, {"cache=off", 0}} {
		b.Run(cache.name, func(b *testing.B) {
			opts := DefaultOptions()
			opts.ColumnCacheBytes = cache.bytes
			s, base := benchStoreOpts(b, rows, 0, opts)
			start, end := benchRange(base)
			params := SearchParams{Start: &start, End: &end, Limit: 50}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := s.Search(params); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
