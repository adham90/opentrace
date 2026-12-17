package watcher

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adham90/opentrace/internal/safe"
	"github.com/adham90/opentrace/pkg/store"
)

const (
	// activeWatchMaxAge is how old the in-memory snapshot may grow before a
	// read schedules a background reload. Every write made through the cache
	// refreshes it at once, so this only bounds how long a write from another
	// process sharing the database (a stdio `opentrace mcp`) stays invisible.
	activeWatchMaxAge = time.Minute

	// activeWatchRetryAfter is how soon a failed reload is retried.
	activeWatchRetryAfter = 5 * time.Second

	// activeWatchRefreshTimeout bounds one background reload.
	activeWatchRefreshTimeout = 10 * time.Second
)

// ActiveWatchCache is a store.WatchStore that keeps the active watches in
// memory, so the ingest path can match incoming logs against them without a
// SQLite query per batch.
//
// Every method that changes a watch's status, definition or existence goes
// through the cache and reloads the snapshot before returning, so a watch
// created through it is matched on the very next batch. UpdateAfterCheck
// patches the snapshot in place instead: it runs on every evaluation and only
// moves the check bookkeeping the stream evaluator gates on. Writes made
// outside this process are picked up by a background reload once the snapshot
// is older than activeWatchMaxAge; a read never waits on SQLite.
type ActiveWatchCache struct {
	store.WatchStore

	// writeMu serialises writes and reloads, so a reload can never publish a
	// snapshot older than a write that has already returned.
	writeMu    sync.Mutex
	snap       atomic.Pointer[activeWatchSnapshot]
	refreshing atomic.Bool
}

// activeWatchSnapshot is an immutable published list of active watches.
type activeWatchSnapshot struct {
	watches  []store.Watch
	loadedAt time.Time
}

// NewActiveWatchCache wraps inner. The snapshot is empty until the first
// Refresh (or the background reload the first Active call schedules).
func NewActiveWatchCache(inner store.WatchStore) *ActiveWatchCache {
	return &ActiveWatchCache{WatchStore: inner}
}

// Active returns the active watches. The slice is shared: callers must treat
// it and the watches in it as read-only. It never blocks on the database; a
// stale or missing snapshot schedules a background reload.
func (c *ActiveWatchCache) Active() []store.Watch {
	s := c.snap.Load()
	if s == nil || time.Since(s.loadedAt) > activeWatchMaxAge {
		c.refreshAsync()
	}
	if s == nil {
		return nil
	}
	return s.watches
}

// Refresh reloads the snapshot from the wrapped store.
func (c *ActiveWatchCache) Refresh(ctx context.Context) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.reloadLocked(ctx)
}

func (c *ActiveWatchCache) refreshAsync() {
	if !c.refreshing.CompareAndSwap(false, true) {
		return
	}
	safe.Go("watcher.activeWatchRefresh", func() {
		defer c.refreshing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), activeWatchRefreshTimeout)
		defer cancel()
		_ = c.Refresh(ctx)
	})
}

// reloadLocked lists the active watches and publishes them. On failure the
// previous snapshot is kept and marked for a retry soon. Caller holds writeMu.
func (c *ActiveWatchCache) reloadLocked(ctx context.Context) error {
	watches, err := c.WatchStore.List(ctx, store.ListWatchParams{Status: store.WatchStatusActive})
	if err != nil {
		slog.Warn("active watch cache: reload failed", "error", err)
		var prev []store.Watch
		if s := c.snap.Load(); s != nil {
			prev = s.watches
		}
		c.snap.Store(&activeWatchSnapshot{
			watches:  prev,
			loadedAt: time.Now().Add(activeWatchRetryAfter - activeWatchMaxAge),
		})
		return err
	}
	c.snap.Store(&activeWatchSnapshot{watches: watches, loadedAt: time.Now()})
	return nil
}

// Create creates the watch and reloads the snapshot.
func (c *ActiveWatchCache) Create(ctx context.Context, params store.CreateWatchParams) (*store.Watch, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	w, err := c.WatchStore.Create(ctx, params)
	if err == nil {
		_ = c.reloadLocked(ctx)
	}
	return w, err
}

// UpdateStatus changes the watch's status and reloads the snapshot.
func (c *ActiveWatchCache) UpdateStatus(ctx context.Context, id string, status store.WatchStatus) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	err := c.WatchStore.UpdateStatus(ctx, id, status)
	if err == nil {
		_ = c.reloadLocked(ctx)
	}
	return err
}

// UpdateBaseline stores the watch's baseline and reloads the snapshot.
func (c *ActiveWatchCache) UpdateBaseline(ctx context.Context, id string, baseline *store.WatchBaseline) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	err := c.WatchStore.UpdateBaseline(ctx, id, baseline)
	if err == nil {
		_ = c.reloadLocked(ctx)
	}
	return err
}

// Delete deletes the watch and reloads the snapshot.
func (c *ActiveWatchCache) Delete(ctx context.Context, id string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	err := c.WatchStore.Delete(ctx, id)
	if err == nil {
		_ = c.reloadLocked(ctx)
	}
	return err
}

// ExpireWatches expires past-due watches and reloads the snapshot when any
// were expired.
func (c *ActiveWatchCache) ExpireWatches(ctx context.Context) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	n, err := c.WatchStore.ExpireWatches(ctx)
	if err == nil && n > 0 {
		_ = c.reloadLocked(ctx)
	}
	return n, err
}

// UpdateAfterCheck records a check and patches the cached watch's check
// bookkeeping, which is what the stream evaluator's re-check gate reads.
func (c *ActiveWatchCache) UpdateAfterCheck(ctx context.Context, id string, value float64, breaches int, nextCheck time.Time) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.WatchStore.UpdateAfterCheck(ctx, id, value, breaches, nextCheck); err != nil {
		return err
	}
	s := c.snap.Load()
	if s == nil {
		return nil
	}
	for i := range s.watches {
		if s.watches[i].ID != id {
			continue
		}
		now := time.Now().UTC()
		next := nextCheck.UTC()
		watches := make([]store.Watch, len(s.watches))
		copy(watches, s.watches)
		w := &watches[i]
		w.CurrentValue = &value
		w.ConsecutiveBreaches = breaches
		w.LastCheckedAt = &now
		w.NextCheckAt = &next
		w.UpdatedAt = now
		c.snap.Store(&activeWatchSnapshot{watches: watches, loadedAt: s.loadedAt})
		break
	}
	return nil
}
