// Package pause carries the process-wide terminal pause state shared by both
// loops. A terminal dependency failure stops every loop without exiting the
// process; only a restart clears it.
package pause

import (
	"io"
	"log/slog"
	"sync"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/obs"
)

const (
	// ReasonTokenInvalid is the JavDB token/credential failure reason.
	ReasonTokenInvalid = "token_invalid"
	// ReasonListGone is the WantWatch list disappearing upstream reason.
	ReasonListGone = "list_gone"
)

// Controller is the shared terminal pause state. Trigger is idempotent: the
// first terminal failure wins, sets jw_paused, logs exactly one error, and
// closes Done so both loops can stop.
type Controller struct {
	mu      sync.Mutex
	paused  bool
	reason  string
	done    chan struct{}
	metrics *obs.Metrics
	logger  *slog.Logger
}

// New builds a terminal pause controller bound to a metrics registry and logger.
func New(metrics *obs.Metrics, logger *slog.Logger) *Controller {
	if metrics == nil {
		metrics = obs.New()
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Controller{
		done:    make(chan struct{}),
		metrics: metrics,
		logger:  logger,
	}
}

// Paused reports whether a terminal pause has been triggered.
func (c *Controller) Paused() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// Reason returns the terminal pause reason, or "" when not paused.
func (c *Controller) Reason() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

// Done is closed once a terminal pause is triggered.
func (c *Controller) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.done
}

// Trigger records a terminal pause from the named loop. It returns true only
// for the call that actually entered the paused state; later calls are ignored
// so the error is logged once and the original reason is preserved.
func (c *Controller) Trigger(loop, reason string, err error) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if c.paused {
		c.mu.Unlock()
		return false
	}
	c.paused = true
	c.reason = reason
	c.mu.Unlock()

	c.metrics.SetPaused(reason, true)
	attrs := []any{"loop", loop, "reason", reason, "paused", true}
	if err != nil {
		attrs = append(attrs, "error", err.Error(), "error_code", appapi.Classify(err))
	}
	c.logger.Error("runtime paused by terminal dependency failure", attrs...)
	close(c.done)
	return true
}
