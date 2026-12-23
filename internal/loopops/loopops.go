// Package loopops holds helpers shared by the poll and subscription loops.
package loopops

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
)

// Deps holds the process-wide collaborators shared by the loop constructors.
type Deps struct {
	Metrics *obs.Metrics
	Logger  *slog.Logger
	Now     func() time.Time
	Pause   *pause.Controller
}

// WithDefaults fills every nil collaborator so callers and tests may pass only
// what they care about.
func (d Deps) WithDefaults() Deps {
	if d.Metrics == nil {
		d.Metrics = obs.New()
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Pause == nil {
		d.Pause = pause.New(d.Metrics, d.Logger)
	}
	return d
}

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

// RoundOptions are the loop-level inputs the shared Round wrapper needs.
type RoundOptions struct {
	Loop    string
	Metrics *obs.Metrics
	Pause   *pause.Controller
	Now     func() time.Time
}

// Round runs one loop round under the shared pause guard and metrics wrapper.
// A paused loop skips the round entirely. An error counts an error iteration and
// triggers the terminal pause on an auth error; success counts an ok iteration
// and records the last-success timestamp. When the round itself paused the loop
// and returned nil, neither iteration counter changes.
func Round(ctx context.Context, opts RoundOptions, run func(context.Context) error) (err error) {
	if opts.Pause.Paused() {
		return nil
	}
	defer func() {
		if opts.Pause.Paused() && err == nil {
			return
		}
		if err != nil {
			opts.Metrics.LoopIterations.WithLabelValues(opts.Loop, "error").Inc()
			if appapi.IsAuthError(err) {
				opts.Pause.Trigger(opts.Loop, pause.ReasonTokenInvalid, err)
			}
			return
		}
		opts.Metrics.LoopIterations.WithLabelValues(opts.Loop, "ok").Inc()
		opts.Metrics.RecordLoopSuccess(opts.Loop, opts.Now())
	}()
	return run(ctx)
}

// ItemLogLevel returns the per-item log level for a loop: info in dry-run mode
// so every would-be action is visible, debug otherwise.
func ItemLogLevel(dryRun bool) slog.Level {
	if dryRun {
		return slog.LevelInfo
	}
	return slog.LevelDebug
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
