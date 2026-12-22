package loopops_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/loopops"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
)

func newRoundOptions(loop string) (loopops.RoundOptions, *obs.Metrics, *pause.Controller) {
	metrics := obs.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctrl := pause.New(metrics, logger)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	return loopops.RoundOptions{
		Loop:    loop,
		Metrics: metrics,
		Pause:   ctrl,
		Now:     func() time.Time { return now },
	}, metrics, ctrl
}

func TestRoundRecordsOkIterationAndSuccessTimestamp(t *testing.T) {
	opts, metrics, ctrl := newRoundOptions("poll")
	called := false
	err := loopops.Round(context.Background(), opts, func(context.Context) error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("Round returned %v, want nil", err)
	}
	if !called {
		t.Fatal("run function was not called")
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "error")); got != 0 {
		t.Errorf("error iterations = %v, want 0", got)
	}
	want := float64(opts.Now().Unix())
	if got := testutil.ToFloat64(metrics.LoopLastSuccess.WithLabelValues("poll")); got != want {
		t.Errorf("last success = %v, want %v", got, want)
	}
	if ctrl.Paused() {
		t.Error("controller paused after successful round")
	}
}

func TestRoundSkipsRunWhenAlreadyPaused(t *testing.T) {
	opts, metrics, ctrl := newRoundOptions("poll")
	ctrl.Trigger("poll", pause.ReasonListGone, errors.New("gone"))
	called := false
	err := loopops.Round(context.Background(), opts, func(context.Context) error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("paused Round returned %v, want nil", err)
	}
	if called {
		t.Fatal("run function called while paused")
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 0 {
		t.Errorf("ok iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "error")); got != 0 {
		t.Errorf("error iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("last success = %v, want 0", got)
	}
}

func TestRoundCountsTransientErrorWithoutPause(t *testing.T) {
	opts, metrics, ctrl := newRoundOptions("subscription")
	boom := errors.New("upstream 502")
	err := loopops.Round(context.Background(), opts, func(context.Context) error {
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Round returned %v, want %v", err, boom)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("subscription", "error")); got != 1 {
		t.Errorf("error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 0 {
		t.Errorf("ok iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.LoopLastSuccess.WithLabelValues("subscription")); got != 0 {
		t.Errorf("last success = %v, want 0", got)
	}
	if ctrl.Paused() {
		t.Error("transient error paused the controller")
	}
}

func TestRoundTriggersTerminalPauseOnAuthError(t *testing.T) {
	opts, metrics, ctrl := newRoundOptions("poll")
	authErr := &appapi.AuthError{Action: "JWTVerificationError", Message: "expired"}
	err := loopops.Round(context.Background(), opts, func(context.Context) error {
		return authErr
	})
	if !errors.Is(err, authErr) {
		t.Fatalf("Round returned %v, want %v", err, authErr)
	}
	if got := testutil.ToFloat64(metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Errorf("paused{token_invalid} = %v, want 1", got)
	}
	if !ctrl.Paused() || ctrl.Reason() != pause.ReasonTokenInvalid {
		t.Errorf("controller paused=%v reason=%q, want paused with token_invalid", ctrl.Paused(), ctrl.Reason())
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 0 {
		t.Errorf("ok iterations = %v, want 0", got)
	}
}

func TestRoundLeavesCountersUnchangedWhenRunPausesAndReturnsNil(t *testing.T) {
	opts, metrics, ctrl := newRoundOptions("poll")
	err := loopops.Round(context.Background(), opts, func(context.Context) error {
		ctrl.Trigger("poll", pause.ReasonListGone, errors.New("gone"))
		return nil
	})
	if err != nil {
		t.Fatalf("Round returned %v, want nil", err)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 0 {
		t.Errorf("ok iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.LoopIterations.WithLabelValues("poll", "error")); got != 0 {
		t.Errorf("error iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("last success = %v, want 0", got)
	}
}

func TestItemLogLevel(t *testing.T) {
	if got := loopops.ItemLogLevel(true); got != slog.LevelInfo {
		t.Errorf("ItemLogLevel(dryRun=true) = %v, want info", got)
	}
	if got := loopops.ItemLogLevel(false); got != slog.LevelDebug {
		t.Errorf("ItemLogLevel(dryRun=false) = %v, want debug", got)
	}
}
