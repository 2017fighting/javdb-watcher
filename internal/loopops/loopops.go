// Package loopops holds helpers shared by the poll and subscription loops.
package loopops

import (
	"context"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/obs"
)

const (
	backoffBase = time.Minute
	backoffMax  = 30 * time.Minute
)

// Backoff returns the delay before the given 1-based attempt: one minute,
// doubling per attempt, capped at thirty minutes.
func Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := backoffBase
	for i := 1; i < attempt; i++ {
		if delay >= backoffMax/2 {
			return backoffMax
		}
		delay *= 2
	}
	if delay > backoffMax {
		return backoffMax
	}
	return delay
}

// RecordUpstreamError counts a failed upstream request as permanent or transient.
func RecordUpstreamError(metrics *obs.Metrics, upstream string, permanent bool) {
	if permanent {
		metrics.RecordUpstream(upstream, "permanent")
		return
	}
	metrics.RecordUpstream(upstream, "transient")
}

// BacklogStore is the persistence surface needed to refresh backlog metrics.
type BacklogStore interface {
	PendingVersionStats(ctx context.Context) (count int, oldestCreatedAt *time.Time, err error)
	CountListRemovalsPending(ctx context.Context) (int, error)
}

// RefreshBacklog refreshes pending add counts, the oldest pending age and the
// pending list-removal count for a loop.
func RefreshBacklog(ctx context.Context, store BacklogStore, metrics *obs.Metrics, logger *slog.Logger, loop string, now func() time.Time) {
	pending, oldest, err := store.PendingVersionStats(ctx)
	if err != nil {
		logger.Warn(loop+" pending stats failed", "loop", loop, "error", err.Error())
		return
	}
	age := time.Duration(0)
	if oldest != nil {
		age = now().Sub(*oldest)
		if age < 0 {
			age = 0
		}
	}
	removals, err := store.CountListRemovalsPending(ctx)
	if err != nil {
		logger.Warn(loop+" removal backlog failed", "loop", loop, "error", err.Error())
		return
	}
	metrics.SetBacklog(pending, age, removals)
}
