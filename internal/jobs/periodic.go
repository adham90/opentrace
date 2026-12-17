package jobs

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/adham90/opentrace/internal/safe"
)

// PeriodicTask is housekeeping that runs on an in-process timer. Nothing about
// it is persisted: a restart simply runs it again at startup, which is all
// purely internal upkeep (cleanup, retention, aggregation) needs.
type PeriodicTask struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error
}

// Periodic runs PeriodicTasks, each on its own goroutine: once at Start, then
// every Interval. Runs of one task never overlap. A run that errors or panics
// is logged and the task carries on at its next tick.
//
// Firing at Start matters: a process restarted more often than a task's
// interval (a 6h retention on a service redeployed hourly) would otherwise
// never reach its first tick.
type Periodic struct {
	tasks  []PeriodicTask
	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// NewPeriodic creates an empty Periodic.
func NewPeriodic() *Periodic {
	return &Periodic{}
}

// Add registers a task. Must be called before Start; a task with a
// non-positive interval is ignored.
func (p *Periodic) Add(task PeriodicTask) {
	if task.Interval <= 0 || task.Run == nil {
		slog.Warn("ignoring periodic task without an interval or body", "task", task.Name)
		return
	}
	p.tasks = append(p.tasks, task)
}

// Start launches every registered task.
func (p *Periodic) Start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)
	for _, task := range p.tasks {
		p.wg.Add(1)
		go p.loop(ctx, task)
	}
}

// Stop cancels every task and waits for in-flight runs to return.
func (p *Periodic) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

func (p *Periodic) loop(ctx context.Context, task PeriodicTask) {
	defer p.wg.Done()

	runPeriodic(ctx, task)

	ticker := time.NewTicker(task.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPeriodic(ctx, task)
		}
	}
}

// runPeriodic runs one pass of task with panic isolation.
func runPeriodic(ctx context.Context, task PeriodicTask) {
	err := safe.Call("periodic:"+task.Name, func() error { return task.Run(ctx) })
	if err != nil && ctx.Err() == nil {
		slog.Warn("periodic task failed", "task", task.Name, "error", err)
	}
}
