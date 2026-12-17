package engine

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// skewedStore seals hours of rows whose event times wander up to ±90 minutes
// from their arrival hour — buffered SDK batches and bad clocks — into many
// small chunks, and leaves a live hour in the WAL. It returns every stored
// entry (with its engine-assigned ID) as the ground truth.
func skewedStore(t *testing.T, hours, perHour int) (*Store, []chunk.Entry, time.Time) {
	t.Helper()
	opts := DefaultOptions()
	opts.SealChunkEntries = 512
	return skewedStoreOpts(t, opts, hours, perHour)
}

// skewedStoreOpts is skewedStore with explicit store options.
func skewedStoreOpts(t *testing.T, opts Options, hours, perHour int) (*Store, []chunk.Entry, time.Time) {
	t.Helper()
	s, base := newClockedStoreOpts(t, opts)
	rng := rand.New(rand.NewSource(42))
	var truth []chunk.Entry
	for h := 0; h <= hours; h++ {
		hourStart := base.Add(time.Duration(h) * time.Hour)
		s.writer.now = func() time.Time { return hourStart }
		batch := make([]chunk.Entry, perHour)
		for i := range batch {
			skew := time.Duration(rng.Intn(180)-90) * time.Minute
			if i%10 != 0 {
				skew = time.Duration(rng.Intn(3600)) * time.Second
			}
			batch[i] = chunk.Entry{
				Ts:        hourStart.Add(skew).UnixMilli(),
				Level:     []string{"info", "info", "warn", "error"}[rng.Intn(4)],
				Service:   []string{"api", "web", "worker"}[rng.Intn(3)],
				Env:       []string{"production", "staging", ""}[rng.Intn(3)],
				Message:   fmt.Sprintf("row %d of hour %d %s", i, h, []string{"alpha", "beta", "gamma"}[i%3]),
				TraceID:   fmt.Sprintf("trace-%d-%d", h, i/3),
				RequestID: fmt.Sprintf("req-%d-%d", h, i),
				UserID:    fmt.Sprintf("user-%d", rng.Intn(50)),
			}
		}
		written, err := s.Ingest(batch)
		if err != nil {
			t.Fatalf("ingest: %v", err)
		}
		truth = append(truth, written...)
		if h < hours {
			s.writer.now = func() time.Time { return hourStart.Add(time.Hour) }
			if err := s.SealCurrentHour(); err != nil {
				t.Fatalf("seal: %v", err)
			}
		}
	}
	return s, truth, base
}

// bruteForceSearch answers params from the ground truth directly.
func bruteForceSearch(truth []chunk.Entry, p SearchParams) []int64 {
	var hits []chunk.Entry
	for i := range truth {
		if matchesParams(&truth[i], p) {
			hits = append(hits, truth[i])
		}
	}
	sortEntriesByTs(hits, p.SortAsc)
	if p.Offset >= len(hits) {
		return nil
	}
	hits = hits[p.Offset:]
	ids := make([]int64, 0, p.Limit)
	for i := 0; i < len(hits) && i < p.Limit; i++ {
		ids = append(ids, hits[i].ID)
	}
	return ids
}

func searchIDs(t *testing.T, s *Store, p SearchParams) []int64 {
	t.Helper()
	res, err := s.Search(p)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	ids := make([]int64, len(res.Entries))
	for i, e := range res.Entries {
		ids[i] = e.ID
	}
	return ids
}

func skewedQueries(truth []chunk.Entry, base time.Time) []SearchParams {
	at := func(d time.Duration) *time.Time { t := base.Add(d); return &t }
	var out []SearchParams
	for _, asc := range []bool{false, true} {
		for _, offset := range []int{0, 7, 45} {
			for _, p := range []SearchParams{
				{},
				{Level: "error"},
				{Service: "worker", Level: "warn"},
				{Env: "staging"},
				{Query: "gamma"},
				{Query: "1234"},
				{Query: "gamma 77"},
				{TraceID: truth[len(truth)/3].TraceID},
				{UserID: "user-7"},
				{Start: at(90 * time.Minute), End: at(150 * time.Minute)},
			} {
				p.SortAsc, p.Offset, p.Limit = asc, offset, 20
				if p.Start == nil {
					p.Start, p.End = at(-3*time.Hour), at(8*time.Hour)
				}
				out = append(out, p)
			}
		}
	}
	return out
}

// TestSearchMatchesBruteForceAcrossSkewedChunks pins newest-first early
// termination and chunk skipping to the plain answer: for every query shape,
// direction and page, Search must return exactly the rows a brute-force pass
// over the stored entries returns — including when the per-chunk metadata is
// missing, as it is for segments sealed before it existed.
func TestSearchMatchesBruteForceAcrossSkewedChunks(t *testing.T) {
	s, truth, base := skewedStore(t, 4, 1500)
	queries := skewedQueries(truth, base)
	check := func(label string) {
		for _, p := range queries {
			want := bruteForceSearch(truth, p)
			got := searchIDs(t, s, p)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %+v\n got %v\nwant %v", label, p, got, want)
			}
		}
	}
	check("with chunk stats")

	for _, seg := range s.segments.AllSegments() {
		for i := range seg.Meta.Chunks {
			cm := &seg.Meta.Chunks[i]
			cm.TsRange, cm.Values, cm.Filters = nil, nil, nil
		}
	}
	check("without chunk stats")
	check("with backfilled ranges")
}

// TestSearchStopsEarlyOnceThePageIsFinal checks that a newest-first page does
// not open older chunks once nothing in them can sort ahead of it, and says so.
func TestSearchStopsEarlyOnceThePageIsFinal(t *testing.T) {
	s, truth, base := skewedStore(t, 4, 1500)
	start, end := base.Add(-3*time.Hour), base.Add(8*time.Hour)
	res, err := s.Search(SearchParams{Start: &start, End: &end, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TotalIsEstimate {
		t.Fatal("a latest-10 page over five hours scanned every chunk")
	}
	if res.Total >= len(truth) {
		t.Fatalf("Total %d counts every row; the early stop should have skipped chunks", res.Total)
	}
	full, err := s.Search(SearchParams{Start: &start, End: &end, Limit: 10, Level: "nope"})
	if err != nil {
		t.Fatal(err)
	}
	if full.TotalIsEstimate || full.Total != 0 {
		t.Fatalf("a query with no matches must scan to the end: total=%d estimate=%v", full.Total, full.TotalIsEstimate)
	}
}

// TestBloomFilterHasNoFalseNegatives pins the sidecar filter's contract.
func TestBloomFilterHasNoFalseNegatives(t *testing.T) {
	values := make([]string, 5000)
	f := newBloomFilter(len(values))
	for i := range values {
		values[i] = fmt.Sprintf("Trace-%08x", i*7919)
		f.addHash(bloomHash(values[i]))
	}
	decoded, err := unmarshalFilters(marshalFilters(map[string]*bloomFilter{"trace_id": f}, []string{"trace_id"}))
	if err != nil {
		t.Fatal(err)
	}
	g := decoded["trace_id"]
	for _, v := range values {
		if !g.mayContain(v) {
			t.Fatalf("false negative for %q", v)
		}
	}
	upper := 0
	for i := range values {
		if !g.mayContain(fmt.Sprintf("TRACE-%08x", i*7919)) {
			upper++
		}
	}
	if upper != 0 {
		t.Fatalf("%d case-folded lookups missed; filters must match case-insensitively like the column filter", upper)
	}
	fp := 0
	const probes = 20000
	for i := 0; i < probes; i++ {
		if g.mayContain(fmt.Sprintf("absent-%d", i)) {
			fp++
		}
	}
	if rate := float64(fp) / probes; rate > 0.03 {
		t.Fatalf("false-positive rate %.3f, want about 0.01", rate)
	}
}

// TestTermFilterSkipsChunksWithoutTheQueryTerms: a rare full-text term must
// rule out, from the sidecar alone, every chunk whose index cannot hold it —
// and never one that does.
func TestTermFilterSkipsChunksWithoutTheQueryTerms(t *testing.T) {
	s, truth, _ := skewedStore(t, 4, 1500)
	p := SearchParams{Query: "1233 alpha"}.prepared()
	holding := map[int64]bool{}
	for i := range truth {
		if matchesParams(&truth[i], p) {
			holding[truth[i].ID] = true
		}
	}
	scanned, total := 0, 0
	for _, seg := range s.segments.AllSegments() {
		for i := range seg.Meta.Chunks {
			cm := &seg.Meta.Chunks[i]
			if !slices.Contains(cm.Filters, messageTermsFilter) {
				t.Fatalf("chunk %s/%d has no term filter", seg.DirName, cm.Index)
			}
			total++
			hasMatch := false
			for id := range holding {
				if id >= cm.IDRange[0] && id <= cm.IDRange[1] {
					hasMatch = true
				}
			}
			may := s.chunkMayMatchFilters(seg, cm, p)
			if hasMatch && !may {
				t.Fatalf("chunk %s/%d holds a match but its term filter ruled it out", seg.DirName, cm.Index)
			}
			if may {
				scanned++
			}
		}
	}
	if len(holding) == 0 || scanned > len(holding)+total/10 {
		t.Fatalf("%d matching rows; term filters left %d of %d chunks to scan", len(holding), scanned, total)
	}
}
