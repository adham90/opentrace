package jobs

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// promptPickup is how quickly a woken worker must start a job. It is far below
// both the old 1s poll and the poll interval these tests configure, so only the
// enqueue wake-up can meet it.
const promptPickup = 500 * time.Millisecond

// TestWorker_EnqueueWakesWorker proves an enqueued job runs at once rather than
// on the next poll.
func TestWorker_EnqueueWakesWorker(t *testing.T) {
	db := setupTestDB(t)
	q := NewQueue(db)
	ctx := context.Background()

	ran := make(chan time.Time, 1)
	w := NewWorker(q, WithPollInterval(time.Hour), WithReapInterval(0))
	w.Register("wake.job", func(context.Context, json.RawMessage) error {
		ran <- time.Now()
		return nil
	})
	w.Start(ctx)
	defer w.Stop()

	// Let the startup drain finish so the worker is parked on its wait.
	time.Sleep(50 * time.Millisecond)

	enqueued := time.Now()
	if _, err := q.Enqueue(ctx, "wake.job", nil); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case at := <-ran:
		if d := at.Sub(enqueued); d > promptPickup {
			t.Errorf("job started %s after enqueue, want < %s", d, promptPickup)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("enqueued job never ran with a 1h poll interval")
	}
}

// TestWorker_FutureJobWakesAtRunAt proves a future-dated job runs when it comes
// due, not at the next (much later) poll.
func TestWorker_FutureJobWakesAtRunAt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping timing-dependent test in short mode")
	}
	db := setupTestDB(t)
	q := NewQueue(db)
	ctx := context.Background()

	ran := make(chan time.Time, 1)
	w := NewWorker(q, WithPollInterval(time.Hour), WithReapInterval(0))
	w.Register("later.job", func(context.Context, json.RawMessage) error {
		ran <- time.Now()
		return nil
	})
	w.Start(ctx)
	defer w.Stop()

	runAt := time.Now().Add(2 * time.Second).Truncate(time.Second)
	if _, err := q.EnqueueAt(ctx, "later.job", nil, runAt); err != nil {
		t.Fatalf("EnqueueAt: %v", err)
	}
	select {
	case at := <-ran:
		if at.Before(runAt) {
			t.Errorf("job ran at %s, before its run_at %s", at, runAt)
		}
		if late := at.Sub(runAt); late > 2*time.Second {
			t.Errorf("job ran %s after run_at, want it picked up when due", late)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("future-dated job never ran with a 1h poll interval")
	}
}

func TestQueue_NextRunAt(t *testing.T) {
	db := setupTestDB(t)
	q := NewQueue(db)
	ctx := context.Background()

	if _, ok, err := q.NextRunAt(ctx, "default"); err != nil || ok {
		t.Fatalf("empty queue: ok=%v err=%v, want none", ok, err)
	}
	later := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	sooner := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	for _, at := range []time.Time{later, sooner} {
		if _, err := q.EnqueueAt(ctx, "x", nil, at); err != nil {
			t.Fatalf("EnqueueAt: %v", err)
		}
	}
	next, ok, err := q.NextRunAt(ctx, "default")
	if err != nil || !ok || !next.Equal(sooner) {
		t.Errorf("NextRunAt = %s ok=%v err=%v, want %s", next, ok, err, sooner)
	}
}
