package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// SkipOverlapping wraps a Runner so one schedule never has two occurrences in
// flight. A 30-second schedule on a job that sometimes runs a minute would
// otherwise queue faster than the worker drains, and the backlog outlives the
// slow run that caused it.
type SkipOverlapping struct {
	inner  Runner
	queue  OccurrenceQueue
	clock  func() time.Time
	logger *slog.Logger
}

// NewSkipOverlapping wraps inner with the overlap guard; a nil logger means
// slog.Default. The clock is what dates the lease check, so a schedule is never
// held back by a lease that ran out.
func NewSkipOverlapping(inner Runner, queue OccurrenceQueue, logger *slog.Logger) *SkipOverlapping {
	if logger == nil {
		logger = slog.Default()
	}

	return &SkipOverlapping{inner: inner, queue: queue, clock: time.Now, logger: logger}
}

// Fire drops this occurrence when the schedule's previous one has not finished,
// and otherwise delegates. A queue read that fails fires anyway: a duplicate run
// is cheaper than a fire lost to a transient store error.
func (r *SkipOverlapping) Fire(ctx context.Context, sched *Schedule) error {
	pending, err := r.queue.OccurrencePending(ctx, sched.ID, r.clock())
	if err != nil {
		r.logger.Error("scheduler overlap check", "schedule", sched.ID, "error", err)
	}

	if pending {
		r.logger.Info("skipping fire; the previous occurrence is still in flight",
			"schedule", sched.ID, "workflow", sched.WorkflowName, "fire", sched.NextFire)

		return nil
	}

	if err := r.inner.Fire(ctx, sched); err != nil {
		return fmt.Errorf("fire workflow %s: %w", sched.WorkflowName, err)
	}

	return nil
}
