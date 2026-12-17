package opentrace

import (
	"context"
	"time"
)

// StartJob records a unit of background work (a queue job, a cron task) as
// one row with its duration, outcome, and the queries and HTTP calls made with
// the returned context. Call the returned function when the work ends:
//
//	ctx, done := ot.StartJob(ctx, "SendInvoice", jobID)
//	err := sendInvoice(ctx, id)
//	done(err)
func (c *Client) StartJob(ctx context.Context, name, id string) (context.Context, func(error)) {
	if !c.enabled {
		return ctx, func(error) {}
	}
	start := time.Now()
	info := &requestInfo{traceID: randomHex(16), spanID: randomHex(8)}
	if parent := infoFrom(ctx); parent != nil {
		info.traceID, info.parentSpanID = parent.traceID, parent.spanID
		info.userID, info.tenantID, _ = parent.snapshot()
	}
	ctx = context.WithValue(ctx, ctxKey{}, info)

	return ctx, func(err error) {
		userID, tenantID, _ := info.snapshot()
		e := entry{
			Ts:           start.UTC().Format(time.RFC3339Nano),
			Level:        "info",
			Message:      "job " + name,
			Kind:         "job",
			EventType:    "job.perform",
			TraceID:      info.traceID,
			SpanID:       info.spanID,
			ParentSpanID: info.parentSpanID,
			UserID:       userID,
			TenantID:     tenantID,
			JobClass:     name,
			JobID:        id,
			DurationMs:   float64(time.Since(start).Microseconds()) / 1000,
		}
		if err != nil {
			e.Level = "error"
			e.ErrorClass = errorClass(err)
			e.ErrorMessage = err.Error()
		}
		info.applyCalls(&e)
		c.enqueue(e)
	}
}
