package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// waitForCount polls until n reaches want or the deadline passes.
func waitForCount(t *testing.T, n *atomic.Int32, want int32, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for n.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("count = %d after %s, want >= %d", n.Load(), within, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPeriodic_FiresAtStartThenOnInterval(t *testing.T) {
	var runs atomic.Int32
	p := NewPeriodic()
	p.Add(PeriodicTask{Name: "tick", Interval: 20 * time.Millisecond, Run: func(context.Context) error {
		runs.Add(1)
		return nil
	}})
	p.Start(context.Background())
	defer p.Stop()

	waitForCount(t, &runs, 3, 2*time.Second)
}

// TestPeriodic_FiresOnceAtStartup pins the restart guarantee: a task whose
// interval is far longer than the process lives still runs once.
func TestPeriodic_FiresOnceAtStartup(t *testing.T) {
	var runs atomic.Int32
	p := NewPeriodic()
	p.Add(PeriodicTask{Name: "daily", Interval: 24 * time.Hour, Run: func(context.Context) error {
		runs.Add(1)
		return nil
	}})
	p.Start(context.Background())
	waitForCount(t, &runs, 1, 2*time.Second)
	p.Stop()
	if got := runs.Load(); got != 1 {
		t.Errorf("runs = %d, want exactly 1", got)
	}
}

// TestPeriodic_SurvivesPanicAndError proves one bad run neither kills the
// process nor stops the task's later ticks, and leaves other tasks running.
func TestPeriodic_SurvivesPanicAndError(t *testing.T) {
	var panicky, failing, healthy atomic.Int32
	p := NewPeriodic()
	p.Add(PeriodicTask{Name: "panicky", Interval: 10 * time.Millisecond, Run: func(context.Context) error {
		panicky.Add(1)
		panic("boom")
	}})
	p.Add(PeriodicTask{Name: "failing", Interval: 10 * time.Millisecond, Run: func(context.Context) error {
		failing.Add(1)
		return errors.New("nope")
	}})
	p.Add(PeriodicTask{Name: "healthy", Interval: 10 * time.Millisecond, Run: func(context.Context) error {
		healthy.Add(1)
		return nil
	}})
	p.Start(context.Background())
	defer p.Stop()

	waitForCount(t, &panicky, 3, 2*time.Second)
	waitForCount(t, &failing, 3, 2*time.Second)
	waitForCount(t, &healthy, 3, 2*time.Second)
}

func TestPeriodic_StopWaitsForInFlightRun(t *testing.T) {
	started := make(chan struct{})
	var finished atomic.Bool
	p := NewPeriodic()
	p.Add(PeriodicTask{Name: "slow", Interval: time.Hour, Run: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		finished.Store(true)
		return ctx.Err()
	}})
	p.Start(context.Background())
	<-started
	p.Stop()
	if !finished.Load() {
		t.Error("Stop returned before the in-flight run finished")
	}
	p.Stop()
}

func TestPeriodic_IgnoresTaskWithoutInterval(t *testing.T) {
	p := NewPeriodic()
	p.Add(PeriodicTask{Name: "zero", Run: func(context.Context) error { return nil }})
	if len(p.tasks) != 0 {
		t.Errorf("tasks = %d, want 0", len(p.tasks))
	}
}
