package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// liveStore opens a clocked store with progressive sealing configured but its
// background schedule far away, so tests decide when the live hour is chunked.
func liveStore(t *testing.T, dir string) (*Store, time.Time) {
	t.Helper()
	opts := DefaultOptions()
	opts.SealChunkEntries = 700
	opts.LiveSealInterval = time.Hour
	opts.LiveSealEntries = 1 << 30
	s, err := NewStore(dir, opts)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	base := time.Unix(s.writer.SegmentHour()*3600, 0).UTC()
	s.writer.now = func() time.Time { return base }
	return s, base
}

func liveBatch(base time.Time, from, n int) []chunk.Entry {
	out := make([]chunk.Entry, n)
	for i := range out {
		k := from + i
		out[i] = chunk.Entry{
			Ts:      base.Add(time.Duration(k) * time.Second).UnixMilli(),
			Level:   []string{"info", "warn", "error"}[k%3],
			Service: []string{"api", "worker"}[k%2],
			Env:     "production",
			Message: fmt.Sprintf("live row %d %s", k, []string{"alpha", "beta"}[k%2]),
			TraceID: fmt.Sprintf("trace-%d", k/4),
			Body:    []byte(fmt.Sprintf(`{"metadata":{"k":"%d"}}`, k%5)),
		}
		if k%4 == 0 {
			out[i].Kind, out[i].Method, out[i].Path, out[i].DurationMs = "request", "GET", "/x", 10+k%90
		}
	}
	return out
}

// liveAnswers runs every query shape over the live hour and returns the
// answers, for comparing the store before and after its rows move into chunks.
func liveAnswers(t *testing.T, s *Store, base time.Time, ids []int64) map[string]any {
	t.Helper()
	start, end := base.Add(-time.Minute), base.Add(2*time.Hour)
	out := map[string]any{}
	for name, p := range map[string]SearchParams{
		"latest":   {Limit: 30},
		"oldest":   {Limit: 30, SortAsc: true, Offset: 11},
		"errors":   {Level: "error", Limit: 500},
		"fts":      {Query: "beta", Limit: 40},
		"trace":    {TraceID: "trace-37", Limit: 10},
		"metadata": {MetadataFilter: map[string]string{"k": "3"}, Limit: 25},
		"requests": {RequestsOnly: true, Limit: 25},
	} {
		p.Start, p.End = &start, &end
		res, err := s.Search(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out["search "+name] = res.Entries
		if !res.TotalIsEstimate {
			out["total "+name] = res.Total
		}
	}
	levels, _ := s.CountByLevel(start, end, "", "")
	services, _ := s.CountByServiceDetailed(start, end, "")
	hist, _ := s.HistogramFiltered(start, end, time.Minute, HistogramFilter{Service: "api"})
	distinct, _ := s.DistinctValues("trace_id", start, end, "worker", "", "")
	slowest, _ := s.SearchRequests(SearchParams{Start: &start, End: &end}, "duration_ms", 15, 0)
	agg, _ := s.AggregateRequests(SearchParams{Start: &start, End: &end})
	out["levels"], out["services"], out["histogram"], out["distinct"] = levels, services, hist, distinct
	out["slowest"], out["aggregate"] = slowest, agg
	for _, id := range ids {
		e, err := s.GetByID(id)
		if err != nil {
			t.Fatalf("GetByID(%d): %v", id, err)
		}
		out[fmt.Sprint("id ", id)] = *e
	}
	return out
}

// sameAnswers compares two liveAnswers results. A total is compared only when
// both searches scanned everything: once rows are in chunks a search may stop
// early and report its total as an estimate.
func sameAnswers(t *testing.T, label string, got, want map[string]any) {
	t.Helper()
	for k, w := range want {
		g, ok := got[k]
		if !ok && strings.HasPrefix(k, "total ") {
			continue
		}
		if !reflect.DeepEqual(g, w) {
			t.Fatalf("%s: %s changed\n got %v\nwant %v", label, k, g, w)
		}
	}
}

// TestLiveSealKeepsEveryAnswerAndID moves the live hour into chunks in
// several steps — a partial seal, more ingest, another partial seal, the final
// seal — and requires every query shape and every entry ID to answer exactly
// as it did while the rows were only in the WAL.
func TestLiveSealKeepsEveryAnswerAndID(t *testing.T) {
	s, base := liveStore(t, t.TempDir())
	var ids []int64
	ingest := func(from, n int) {
		written, err := s.Ingest(liveBatch(base, from, n))
		if err != nil {
			t.Fatalf("ingest: %v", err)
		}
		for _, e := range written {
			ids = append(ids, e.ID)
		}
	}
	ingest(0, 1000)
	ingest(1000, 500)
	walOnly := liveAnswers(t, s, base, ids)

	if err := s.SealLiveChunks(); err != nil {
		t.Fatalf("SealLiveChunks: %v", err)
	}
	if v := s.liveView(s.writer.SegmentHour()); v == nil || v.Meta.EntryCount != 1500 {
		t.Fatalf("want the 1500 live rows chunked, got %+v", v)
	}
	sameAnswers(t, "after partial seal", liveAnswers(t, s, base, ids), walOnly)

	ingest(1500, 900)
	mixed := liveAnswers(t, s, base, ids)
	if err := s.SealLiveChunks(); err != nil {
		t.Fatalf("second SealLiveChunks: %v", err)
	}
	sameAnswers(t, "after second partial seal", liveAnswers(t, s, base, ids), mixed)

	ingest(2400, 50)
	beforeFinal := liveAnswers(t, s, base, ids)
	chunk0 := filepath.Join(s.dataDir, SegmentDirName(s.writer.SegmentHour()), "chunk_000.col")
	statBefore, err := os.Stat(chunk0)
	if err != nil {
		t.Fatal(err)
	}
	s.writer.now = func() time.Time { return base.Add(time.Hour) }
	if err := s.SealCurrentHour(); err != nil {
		t.Fatalf("final seal: %v", err)
	}
	sameAnswers(t, "after final seal", liveAnswers(t, s, base, ids), beforeFinal)

	statAfter, err := os.Stat(chunk0)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(statBefore, statAfter) || !statAfter.ModTime().Equal(statBefore.ModTime()) {
		t.Fatal("the final seal rewrote a chunk the live seal had already written")
	}
	segs := s.segments.AllSegments()
	if len(segs) != 1 || segs[0].Meta.EntryCount != 2450 {
		t.Fatalf("want one committed segment of 2450 rows, got %d segments", len(segs))
	}
	if len(s.live) != 0 {
		t.Fatalf("the committed hour still has a live prefix: %v", s.live)
	}
}

// TestRestartDiscardsUncommittedLiveChunks: a process that dies after a
// partial seal leaves chunk files for an uncommitted hour. The WAL is still
// authoritative, so a restart in the same hour must serve every row exactly
// once and chunk the hour afresh.
func TestRestartDiscardsUncommittedLiveChunks(t *testing.T) {
	dir := t.TempDir()
	s, base := liveStore(t, dir)
	if _, err := s.Ingest(liveBatch(base, 0, 1200)); err != nil {
		t.Fatal(err)
	}
	if err := s.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	want := liveAnswers(t, s, base, nil)
	hour := s.writer.SegmentHour()
	s.walCache.close()
	s.writer.Close() // a crash: no final seal
	s.stopLiveSealer()

	restarted, _ := liveStore(t, dir)
	if restarted.writer.SegmentHour() != hour {
		t.Skip("the wall-clock hour turned during the test")
	}
	if got, _ := filepath.Glob(filepath.Join(dir, SegmentDirName(hour), "chunk_*")); len(got) != 0 {
		t.Fatalf("uncommitted chunks survived the restart: %v", got)
	}
	sameAnswers(t, "after restart", liveAnswers(t, restarted, base, nil), want)
	if err := restarted.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	sameAnswers(t, "after re-chunking", liveAnswers(t, restarted, base, nil), want)
}

// TestReaderLeavesTheOwnersLiveChunksAlone: a reader process (a local
// `opentrace mcp`) opening the data dir of a running server must neither
// delete the server's live chunks nor start sealing the hour itself.
func TestReaderLeavesTheOwnersLiveChunksAlone(t *testing.T) {
	dir := t.TempDir()
	owner, base := liveStore(t, dir)
	if _, err := owner.Ingest(liveBatch(base, 0, 1200)); err != nil {
		t.Fatal(err)
	}
	if err := owner.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	want := liveAnswers(t, owner, base, nil)
	segDir := filepath.Join(dir, SegmentDirName(owner.writer.SegmentHour()))
	before, _ := filepath.Glob(filepath.Join(segDir, "chunk_*"))
	if len(before) == 0 {
		t.Fatal("the owner wrote no live chunks")
	}

	opts := DefaultOptions()
	opts.SealChunkEntries = 700
	opts.LiveSealInterval = 10 * time.Millisecond
	opts.LiveSealEntries = 1
	opts.Reader = true
	reader, err := NewStore(dir, opts)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { reader.Close() })
	if reader.writer.SegmentHour() != owner.writer.SegmentHour() {
		t.Skip("the wall-clock hour turned during the test")
	}
	if reader.liveStop != nil {
		t.Fatal("a reader started the live sealer")
	}
	time.Sleep(50 * time.Millisecond)
	after, _ := filepath.Glob(filepath.Join(segDir, "chunk_*"))
	if !slices.Equal(before, after) {
		t.Fatalf("the reader changed the owner's chunks: %v -> %v", before, after)
	}
	sameAnswers(t, "reader", liveAnswers(t, reader, base, nil), want)
}

// TestOrphanedHourWithLiveChunksReseals: a crash after a partial seal and a
// restart in a later hour leaves an orphaned active.wal beside uncommitted
// chunks. Recovery must seal the hour from its WAL, not trust the chunks.
func TestOrphanedHourWithLiveChunksReseals(t *testing.T) {
	dir := t.TempDir()
	s, base := liveStore(t, dir)
	written, err := s.Ingest(liveBatch(base, 0, 1600))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	hour := s.writer.SegmentHour()
	s.walCache.close()
	s.writer.Close()
	s.stopLiveSealer()

	sm, err := newSegmentManager(dir, 500)
	if err != nil {
		t.Fatal(err)
	}
	segDir := filepath.Join(dir, SegmentDirName(hour))
	sm.recoverDir(segDir, SegmentDirName(hour), hour+1)
	if err := sm.scan(); err != nil {
		t.Fatal(err)
	}
	segs := sm.AllSegments()
	if len(segs) != 1 || segs[0].Meta.EntryCount != len(written) {
		t.Fatalf("want the orphaned hour sealed with %d rows, got %+v", len(written), segs)
	}
	if n := len(segs[0].Meta.Chunks); n != 4 {
		t.Fatalf("want the reseal's 4 chunks of 500 rows, got %d", n)
	}
	files, _ := filepath.Glob(filepath.Join(segDir, "chunk_*.col"))
	if len(files) != 4 {
		t.Fatalf("stale live chunks were left beside the resealed ones: %v", files)
	}
}

// TestBackgroundLiveSealerChunksTheHour covers both triggers. The row count
// writes whole chunks of LiveSealEntries rows only, leaving the remainder in
// the WAL, so a busy hour is not cut into extra short chunks; the interval
// writes everything that is waiting.
func TestBackgroundLiveSealerChunksTheHour(t *testing.T) {
	for _, tc := range []struct {
		name               string
		interval           time.Duration
		entries            int
		wantRows, wantChks int
	}{
		{"by size", time.Hour, 200, 400, 2},
		{"by interval", 20 * time.Millisecond, 1 << 30, 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			opts.LiveSealInterval, opts.LiveSealEntries = tc.interval, tc.entries
			s, base := newClockedStoreOpts(t, opts)
			if _, err := s.Ingest(liveBatch(base, 0, 500)); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				if v := s.liveView(s.writer.SegmentHour()); v != nil && v.Meta.EntryCount == tc.wantRows {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the live hour never reached %d chunked rows", tc.wantRows)
				}
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			s.sealMu.Lock()
			s.sealMu.Unlock()
			v := s.liveView(s.writer.SegmentHour())
			if v.Meta.EntryCount != tc.wantRows || len(v.Meta.Chunks) != tc.wantChks {
				t.Fatalf("live prefix holds %d rows in %d chunks, want %d in %d",
					v.Meta.EntryCount, len(v.Meta.Chunks), tc.wantRows, tc.wantChks)
			}
		})
	}
}

// TestLiveSealCacheTrimFallsBackToTheFile: a query holding a snapshot taken
// before a partial seal must still see the rows the seal moved out of the WAL
// cache.
func TestLiveSealCacheTrimFallsBackToTheFile(t *testing.T) {
	s, base := liveStore(t, t.TempDir())
	if _, err := s.Ingest(liveBatch(base, 0, 400)); err != nil {
		t.Fatal(err)
	}
	stale := s.walPaths()
	var before []int64
	forEachWALEntry(s.walCache, stale, func(e *chunk.Entry) bool { before = append(before, e.ID); return true })
	if err := s.SealLiveChunks(); err != nil {
		t.Fatal(err)
	}
	var after []int64
	forEachWALEntry(s.walCache, stale, func(e *chunk.Entry) bool { after = append(after, e.ID); return true })
	if !slices.Equal(before, after) || len(after) != 400 {
		t.Fatalf("a pre-seal snapshot saw %d rows after the seal, %d before", len(after), len(before))
	}
	var tail int
	forEachWALEntry(s.walCache, s.walPaths(), func(*chunk.Entry) bool { tail++; return true })
	if tail != 0 {
		t.Fatalf("a fresh snapshot still scans %d chunked rows in the WAL", tail)
	}
}

// TestLiveSealKeepsRowsWithLaggingEventTimes: the WAL is scanned whatever the
// query window, so a live row whose event time is hours behind its arrival is
// found by a window around that time. Chunking the row must not lose it.
func TestLiveSealKeepsRowsWithLaggingEventTimes(t *testing.T) {
	s, base := liveStore(t, t.TempDir())
	rows := liveBatch(base, 0, 200)
	for i := range rows {
		if i%10 == 0 {
			rows[i].Ts = base.Add(-3 * time.Hour).Add(time.Duration(i) * time.Second).UnixMilli()
		}
	}
	if _, err := s.Ingest(rows); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	start, end := base.Add(-4*time.Hour), base.Add(-2*time.Hour)
	lagging := func() []chunk.Entry {
		res, err := s.Search(SearchParams{Start: &start, End: &end, Limit: 100})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		return res.Entries
	}
	before := lagging()
	if len(before) != 20 {
		t.Fatalf("WAL scan found %d lagging rows, want 20", len(before))
	}
	if err := s.SealLiveChunks(); err != nil {
		t.Fatalf("SealLiveChunks: %v", err)
	}
	if after := lagging(); !reflect.DeepEqual(after, before) {
		t.Fatalf("after a partial seal the window returns %d rows, want the same %d", len(after), len(before))
	}
}
