package engine

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkLiveHourSearch times searches over a live hour of 120k and 500k
// rows, with the hour left in the WAL (progressive sealing off) and with it
// chunked as the background sealer leaves it.
func BenchmarkLiveHourSearch(b *testing.B) {
	if testing.Short() {
		b.Skip("ingests up to 500k rows")
	}
	for _, rows := range []int{120_000, 500_000} {
		for _, progressive := range []bool{false, true} {
			s, base := liveBenchStore(b, rows, progressive)
			start, end := base.Add(-time.Minute), base.Add(time.Hour)
			for _, q := range []struct {
				name string
				p    SearchParams
			}{
				{"latest50", SearchParams{}},
				{"fts", SearchParams{Query: "beta"}},
				{"service+error", SearchParams{Service: "worker", Level: "error"}},
			} {
				name := fmt.Sprintf("rows=%d/progressive=%t/%s", rows, progressive, q.name)
				b.Run(name, func(b *testing.B) {
					p := q.p
					p.Start, p.End, p.Limit = &start, &end, 50
					b.ReportAllocs()
					for range b.N {
						if _, err := s.Search(p); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

// liveBenchStore fills the live hour in 1000-row batches. With progressive
// sealing on, it waits until the background sealer has caught up the way it
// does in steady state: everything but the last few thousand rows chunked.
func liveBenchStore(b *testing.B, rows int, progressive bool) (*Store, time.Time) {
	b.Helper()
	opts := DefaultOptions()
	if progressive {
		opts.LiveSealInterval = 10 * time.Minute
	}
	s, base := newClockedStoreOpts(b, opts)
	const batch = 1000
	for i := 0; i < rows; i += batch {
		entries := liveBatch(base, i, min(batch, rows-i))
		for j := range entries {
			entries[j].Ts = base.Add(time.Duration(i+j) * time.Hour / time.Duration(rows)).UnixMilli()
		}
		if _, err := s.Ingest(entries); err != nil {
			b.Fatal(err)
		}
	}
	if progressive {
		waitLiveSealCaughtUp(b, s)
	}
	return s, base
}

// waitLiveSealCaughtUp blocks until the background sealer has chunked all but
// fewer than LiveSealEntries rows of the live hour, its steady state.
func waitLiveSealCaughtUp(tb testing.TB, s *Store) {
	tb.Helper()
	deadline := time.Now().Add(time.Minute)
	for s.unchunkedRows() >= s.opts.LiveSealEntries {
		if time.Now().After(deadline) {
			tb.Fatalf("live sealer still %d rows behind", s.unchunkedRows())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.sealMu.Lock()
	s.sealMu.Unlock()
}
