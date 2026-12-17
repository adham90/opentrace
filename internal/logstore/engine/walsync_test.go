package engine

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
)

// countingHandle counts fsyncs on the WAL file.
type countingHandle struct {
	*os.File
	syncs atomic.Int64
}

func (h *countingHandle) Sync() error {
	h.syncs.Add(1)
	return h.File.Sync()
}

// syncCountingStore opens a clocked store with the given WAL sync interval and
// counts the fsyncs its WAL file receives.
func syncCountingStore(t *testing.T, interval time.Duration) (*Store, time.Time, *countingHandle) {
	t.Helper()
	opts := DefaultOptions()
	opts.WALSyncInterval = interval
	s, base := newClockedStoreOpts(t, opts)
	s.writer.mu.Lock()
	h := &countingHandle{File: s.writer.walFile.(*os.File)}
	s.writer.walFile = h
	s.writer.mu.Unlock()
	return s, base, h
}

func syncedAndWritten(w *WALWriter) (synced, written int64) {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()
	return w.syncedBytes, atomic.LoadInt64(&w.writtenBytes)
}

func ingestOne(t *testing.T, s *Store, base time.Time, msg string) {
	t.Helper()
	if _, err := s.Ingest([]chunk.Entry{{Ts: base.UnixMilli(), Level: "info", Service: "api", Message: msg}}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
}

// TestAlwaysSyncFsyncsEveryRequest pins the default: one fsync per sequential
// ingest request, and nothing acknowledged is left unsynced.
func TestAlwaysSyncFsyncsEveryRequest(t *testing.T) {
	s, base, h := syncCountingStore(t, 0)
	for i := range 5 {
		ingestOne(t, s, base, "always")
		if got := h.syncs.Load(); got != int64(i+1) {
			t.Fatalf("after %d requests: %d fsyncs", i+1, got)
		}
	}
	if synced, written := syncedAndWritten(s.writer); synced != written {
		t.Fatalf("acknowledged %d bytes, synced %d", written, synced)
	}
}

// TestIntervalSyncDefersFsyncToTheFlusher: with an interval, a request returns
// without an fsync, and the flusher makes everything durable within the
// interval.
func TestIntervalSyncDefersFsyncToTheFlusher(t *testing.T) {
	s, base, h := syncCountingStore(t, 50*time.Millisecond)
	for range 20 {
		ingestOne(t, s, base, "interval")
	}
	if got := h.syncs.Load(); got > 2 {
		t.Fatalf("20 requests caused %d fsyncs; interval mode must not fsync per request", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		synced, written := syncedAndWritten(s.writer)
		if synced == written {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flusher never synced: %d of %d bytes", synced, written)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestIntervalSyncStillFsyncsOnSealAndClose: the bounded loss window applies
// to the live tail only. Rotation for a seal and shutdown must fsync whatever
// the flusher has not reached.
func TestIntervalSyncStillFsyncsOnSealAndClose(t *testing.T) {
	s, base, h := syncCountingStore(t, time.Hour)
	ingestOne(t, s, base, "before seal")
	if synced, written := syncedAndWritten(s.writer); synced >= written || h.syncs.Load() != 0 {
		t.Fatalf("the hour-long interval synced early: %d/%d bytes, %d fsyncs", synced, written, h.syncs.Load())
	}
	s.writer.now = func() time.Time { return base.Add(time.Hour) }
	if err := s.SealCurrentHour(); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if h.syncs.Load() == 0 {
		t.Fatal("rotation for the seal did not fsync the unsynced tail")
	}

	ingestOne(t, s, base.Add(time.Hour), "before close")
	s.writer.mu.Lock()
	h2 := &countingHandle{File: s.writer.walFile.(*os.File)}
	s.writer.walFile = h2
	s.writer.mu.Unlock()
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if h2.syncs.Load() == 0 {
		t.Fatal("Close did not fsync the unsynced tail")
	}
	start, end := base.Add(-time.Minute), base.Add(2*time.Hour)
	reopened, err := NewStore(s.dataDir, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	res, err := reopened.Search(SearchParams{Start: &start, End: &end, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("want both entries after reopen, got %d", len(res.Entries))
	}
}
