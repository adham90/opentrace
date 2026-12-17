package watcher

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adham90/opentrace/pkg/store"
)

// countingWatchStore counts List calls on the wrapped store.
type countingWatchStore struct {
	store.WatchStore
	lists atomic.Int32
}

func (c *countingWatchStore) List(ctx context.Context, p store.ListWatchParams) ([]store.Watch, error) {
	c.lists.Add(1)
	return c.WatchStore.List(ctx, p)
}

// newCachedStream wires a stream evaluator the way main does: one cache shared
// by the evaluator, the stream and every writer.
func newCachedStream(t *testing.T) (*WatchStreamEvaluator, *ActiveWatchCache, *countingWatchStore, store.LogStore) {
	t.Helper()
	ws, logStore := setupWatchTestDB(t)
	counting := &countingWatchStore{WatchStore: ws}
	cache := NewActiveWatchCache(counting)
	if err := cache.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	evaluator := NewWatchEvaluator(NewWatchMetrics(logStore), cache)
	stream := NewWatchStreamEvaluator(context.Background(), cache, evaluator, nil, nil)
	return stream, cache, counting, logStore
}

func batchFor(service string) []store.LogEntry {
	return []store.LogEntry{{Service: service, Level: "info", Message: "ok", Timestamp: time.Now().UTC()}}
}

// TestWatchStreamEvaluator_NoListPerBatch pins that the ingest path matches
// batches against memory: no watch listing per batch, with or without
// matching watches.
func TestWatchStreamEvaluator_NoListPerBatch(t *testing.T) {
	stream, cache, counting, logStore := newCachedStream(t)
	ctx := context.Background()
	insertTestLogs(t, logStore, "api", 10, "info")

	if _, err := cache.Create(ctx, store.CreateWatchParams{
		ConditionsJSON: condJSONWithService("error_rate", "gt", 0.99, "api"),
		Service:        "api",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	before := counting.lists.Load()

	const batches = 50
	for i := 0; i < batches; i++ {
		stream.OnLogsReceived(batchFor("api"))
		stream.OnLogsReceived(batchFor("billing"))
		stream.evalWG.Wait()
	}

	if got := counting.lists.Load() - before; got != 0 {
		t.Errorf("List called %d times across %d batches, want 0", got, 2*batches)
	}
}

// TestWatchStreamEvaluator_NewWatchEvaluatedOnNextBatch proves a watch created
// through the cache is in the snapshot the very next batch is matched against.
func TestWatchStreamEvaluator_NewWatchEvaluatedOnNextBatch(t *testing.T) {
	stream, cache, _, logStore := newCachedStream(t)
	ctx := context.Background()
	insertTestLogs(t, logStore, "api", 10, "info")

	stream.OnLogsReceived(batchFor("api"))
	stream.evalWG.Wait()

	w, err := cache.Create(ctx, store.CreateWatchParams{
		ConditionsJSON: condJSONWithService("error_rate", "gt", 0.99, "api"),
		Service:        "api",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	stream.OnLogsReceived(batchFor("api"))
	stream.evalWG.Wait()

	runs, err := cache.ListRuns(ctx, w.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs after next batch = %d, want 1", len(runs))
	}

	// The evaluation's UpdateAfterCheck is mirrored into the snapshot, so the
	// half-interval gate holds back an immediate re-check.
	stream.OnLogsReceived(batchFor("api"))
	stream.evalWG.Wait()
	runs, _ = cache.ListRuns(ctx, w.ID, 10)
	if len(runs) != 1 {
		t.Errorf("runs after a back-to-back batch = %d, want 1 (gated by last_checked_at)", len(runs))
	}
}

// TestActiveWatchCache_WritesRefreshSnapshot covers each in-process writer.
func TestActiveWatchCache_WritesRefreshSnapshot(t *testing.T) {
	_, cache, _, _ := newCachedStream(t)
	ctx := context.Background()

	w, err := cache.Create(ctx, store.CreateWatchParams{
		ConditionsJSON: condJSON("error_rate", "gt", 0.5),
		Service:        "api",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := len(cache.Active()); got != 1 {
		t.Fatalf("active after Create = %d, want 1", got)
	}

	next := time.Now().Add(time.Minute)
	if err := cache.UpdateAfterCheck(ctx, w.ID, 0.25, 1, next); err != nil {
		t.Fatalf("UpdateAfterCheck: %v", err)
	}
	got := cache.Active()[0]
	if got.LastCheckedAt == nil || got.ConsecutiveBreaches != 1 || got.CurrentValue == nil || *got.CurrentValue != 0.25 {
		t.Errorf("snapshot not patched after check: %+v", got)
	}

	if err := cache.UpdateStatus(ctx, w.ID, store.WatchStatusTriggered); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if got := len(cache.Active()); got != 0 {
		t.Errorf("active after trigger = %d, want 0", got)
	}

	if err := cache.UpdateStatus(ctx, w.ID, store.WatchStatusActive); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if err := cache.Delete(ctx, w.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := len(cache.Active()); got != 0 {
		t.Errorf("active after Delete = %d, want 0", got)
	}
}

// TestActiveWatchCache_StaleSnapshotReloadsInBackground proves a write made
// behind the cache's back (another process) is picked up once the snapshot
// ages out, without the read itself blocking on the store.
func TestActiveWatchCache_StaleSnapshotReloadsInBackground(t *testing.T) {
	_, cache, counting, _ := newCachedStream(t)
	ctx := context.Background()

	if _, err := counting.WatchStore.Create(ctx, store.CreateWatchParams{
		ConditionsJSON: condJSON("error_rate", "gt", 0.5),
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := len(cache.Active()); got != 0 {
		t.Fatalf("fresh snapshot saw an out-of-band write: %d watches", got)
	}

	s := cache.snap.Load()
	cache.snap.Store(&activeWatchSnapshot{watches: s.watches, loadedAt: time.Now().Add(-2 * activeWatchMaxAge)})
	_ = cache.Active()

	deadline := time.Now().Add(2 * time.Second)
	for len(cache.Active()) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("stale snapshot was not reloaded in the background")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
