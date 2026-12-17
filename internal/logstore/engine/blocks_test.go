package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// blockedStore is skewedStore with chunks split into many small column
// blocks, and the live hour's rows progressively sealed into chunks too, so
// every query runs over block-granular chunks.
func blockedStore(t *testing.T) (*Store, []chunk.Entry, time.Time) {
	t.Helper()
	opts := DefaultOptions()
	opts.SealChunkEntries = 512
	opts.blockRows = 32
	s, truth, base := skewedStoreOpts(t, opts, 4, 1500)
	if err := s.SealLiveChunks(); err != nil {
		t.Fatalf("live seal: %v", err)
	}
	return s, truth, base
}

// blockedQueries adds ID lookups — the queries per-block filters narrow — to
// the skewed query set: present and absent IDs, alone and combined with other
// filters, across directions and pages.
func blockedQueries(truth []chunk.Entry, base time.Time) []SearchParams {
	queries := skewedQueries(truth, base)
	rng := rand.New(rand.NewSource(3))
	start, end := base.Add(-3*time.Hour), base.Add(8*time.Hour)
	for range 40 {
		e := truth[rng.Intn(len(truth))]
		for _, p := range []SearchParams{
			{RequestID: e.RequestID},
			{TraceID: e.TraceID},
			{TraceID: e.TraceID, RequestID: e.RequestID},
			{TraceID: e.TraceID, Level: e.Level},
			{RequestID: e.RequestID, Query: "alpha"},
			{TraceID: e.TraceID, SortAsc: true, Offset: 1},
		} {
			p.Start, p.End, p.Limit = &start, &end, 20
			queries = append(queries, p)
		}
	}
	for _, p := range []SearchParams{{TraceID: "trace-absent"}, {RequestID: "req-absent"}, {RequestID: "req-1-1", TraceID: "trace-2-0"}} {
		p.Start, p.End, p.Limit = &start, &end, 20
		queries = append(queries, p)
	}
	return queries
}

// TestSearchMatchesBruteForceAcrossBlocks is the brute-force equivalence test
// over block-granular chunks: every query must return exactly the rows a pass
// over the stored entries returns — with per-block filters, and with every
// piece of chunk metadata removed so nothing is skipped.
func TestSearchMatchesBruteForceAcrossBlocks(t *testing.T) {
	s, truth, base := blockedStore(t)
	queries := blockedQueries(truth, base)
	check := func(label string) {
		t.Helper()
		for _, p := range queries {
			want := bruteForceSearch(truth, p)
			got := searchIDs(t, s, p)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %+v\n got %v\nwant %v", label, p, got, want)
			}
		}
	}
	check("with block filters")

	// Every lookup must also round-trip through GetByID, which reads one row.
	rng := rand.New(rand.NewSource(9))
	for range 200 {
		want := truth[rng.Intn(len(truth))]
		got, err := s.GetByID(want.ID)
		if err != nil {
			t.Fatalf("GetByID(%d): %v", want.ID, err)
		}
		if got.Message != want.Message || got.RequestID != want.RequestID || got.Ts != want.Ts {
			t.Fatalf("GetByID(%d) = %+v, want %+v", want.ID, got, want)
		}
	}

	for _, seg := range s.segments.AllSegments() {
		for i := range seg.Meta.Chunks {
			cm := &seg.Meta.Chunks[i]
			cm.TsRange, cm.Values, cm.Filters = nil, nil, nil
		}
	}
	check("without chunk metadata")
}

// TestBlockFiltersNarrowIDLookupsToTheirBlock pins the per-block filters: the
// block holding an ID is always a candidate (no false negatives), and almost
// always the only one. Blocks here hold 32 rows, so each block's filter is far
// smaller than at the default block size and its false-positive rate noisier;
// the bound allows for that.
func TestBlockFiltersNarrowIDLookupsToTheirBlock(t *testing.T) {
	s, truth, _ := blockedStore(t)
	byID := make(map[int64]chunk.Entry, len(truth))
	for _, e := range truth {
		byID[e.ID] = e
	}
	lookups, extra := 0, 0
	for _, seg := range s.segments.AllSegments() {
		for i := range seg.Meta.Chunks {
			cm := &seg.Meta.Chunks[i]
			chunkPath, _ := chunkFilePaths(seg, cm)
			r, err := s.openChunk(chunkPath)
			if err != nil {
				t.Fatal(err)
			}
			for row := 0; row < r.EntryCount; row++ {
				e := byID[cm.IDRange[0]+int64(row)]
				blocks, narrowed := s.candidateBlocks(seg, cm, SearchParams{RequestID: e.RequestID}, r)
				if !narrowed || !slices.Contains(blocks, row/r.BlockRows()) {
					t.Fatalf("%s chunk %d row %d: candidate blocks %v (narrowed %v) miss its block", seg.DirName, cm.Index, row, blocks, narrowed)
				}
				lookups++
				extra += len(blocks) - 1
			}
			r.Close()
		}
	}
	if lookups == 0 || extra*20 > lookups {
		t.Fatalf("%d lookups admitted %d extra blocks; want under 5%%", lookups, extra)
	}
}

// TestPartitionedFilterRoundTrip covers the sidecar encoding of a partitioned
// filter, including blocks that hold no value.
func TestPartitionedFilterRoundTrip(t *testing.T) {
	entries := make([]chunk.Entry, 300)
	for i := range entries {
		if i/100 != 1 {
			entries[i].TraceID = fmt.Sprintf("T-%d", i)
		}
	}
	f := chunkBlockBloom(entries, "trace_id", 100)
	decoded, err := unmarshalFilters(marshalFilters(map[string]*bloomFilter{"trace_id": f}, []string{"trace_id"}))
	if err != nil {
		t.Fatal(err)
	}
	g := decoded["trace_id"]
	if g.blockRows != 100 || len(g.blocks) != 3 || g.blocks[1] != nil {
		t.Fatalf("decoded partitioned filter: block rows %d, %d blocks, middle %v", g.blockRows, len(g.blocks), g.blocks[1])
	}
	for i := range entries {
		if entries[i].TraceID == "" {
			continue
		}
		blocks, ok := g.blocksFor(strings.ToLower(entries[i].TraceID))
		if !ok || !slices.Contains(blocks, i/100) || !g.mayContain(entries[i].TraceID) {
			t.Fatalf("row %d: blocks %v", i, blocks)
		}
	}
	if blocks, _ := g.blocksFor("absent"); len(blocks) > 1 {
		t.Fatalf("absent value admitted by %v", blocks)
	}
}

// TestStoreRefusesOldFormatSegments: a data dir sealed by an earlier format is
// not read through a fallback. The store refuses to open and says which dir.
func TestStoreRefusesOldFormatSegments(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(s.writer.SegmentHour()*3600, 0).UTC()
	s.writer.now = func() time.Time { return base }
	if _, err := s.Ingest([]chunk.Entry{{Ts: base.UnixMilli(), Level: "info", Service: "api", Message: "m"}}); err != nil {
		t.Fatal(err)
	}
	s.writer.now = func() time.Time { return base.Add(time.Hour) }
	if err := s.SealCurrentHour(); err != nil {
		t.Fatal(err)
	}
	seg := s.segments.AllSegments()[0]
	s.Close()

	metaPath := filepath.Join(seg.DirPath, "meta.json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	meta["format_version"] = 2
	data, _ = json.Marshal(meta)
	if err := os.WriteFile(metaPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = NewStore(dir, DefaultOptions())
	var ferr *FormatError
	if !errors.As(err, &ferr) || ferr.Version != 2 {
		t.Fatalf("NewStore over an old-format segment: %v", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Fatalf("error does not name the data dir %s: %v", dir, err)
	}
}

// TestOldFormatChunkIsAnError: a chunk file in an earlier chunk format is
// never decoded, even inside a current segment.
func TestOldFormatChunkIsAnError(t *testing.T) {
	s, base := newClockedStore(t)
	written, err := s.Ingest([]chunk.Entry{{Ts: base.UnixMilli(), Level: "info", Service: "api", Message: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	s.writer.now = func() time.Time { return base.Add(time.Hour) }
	if err := s.SealCurrentHour(); err != nil {
		t.Fatal(err)
	}
	seg := s.segments.AllSegments()[0]
	path := filepath.Join(seg.DirPath, "chunk_000.col")
	w, err := chunk.NewWriter(path, written)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteAllColumns(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetByID(written[0].ID); err == nil || !strings.Contains(err.Error(), "chunk format v2") {
		t.Fatalf("GetByID over a v2 chunk: %v", err)
	}
}
