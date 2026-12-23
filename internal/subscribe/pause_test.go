package subscribe_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/subscribe"
)

func countErrorLinesSubscribe(lines []map[string]any) int {
	n := 0
	for _, line := range lines {
		if line["level"] == "error" {
			n++
		}
	}
	return n
}

func TestSubscriptionTokenInvalidPausesSharedLoopsOnce(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	shared := pause.New(fx.metrics, fx.logger)
	fx.opts.Pause = shared
	fx.restartLoop()
	fx.javdb.setActorPages("actorA",
		[]map[string]string{{"id": "movieA", "number": "ABC-001", "release_date": "2026-12-22"}},
		[]map[string]string{},
		[]map[string]string{},
	)
	fx.javdb.setDetailAuthFailures(1)

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with invalid runtime token = nil, want error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Errorf("jw_paused{token_invalid} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "error")); got != 1 {
		t.Errorf("subscription error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 0 {
		t.Errorf("subscription ok iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != 0 {
		t.Errorf("subscription last success = %v, want 0", got)
	}
	lines := fx.logLines(t)
	if got := countErrorLinesSubscribe(lines); got != 1 {
		t.Fatalf("error logs at pause = %d, want exactly 1; logs=%v", got, lines)
	}

	// Subscription stops itself on the next call.
	requestsBefore := len(fx.javdbRequests())
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("paused subscription Round returned %v, want nil", err)
	}
	if got := len(fx.javdbRequests()); got != requestsBefore {
		t.Errorf("javdb requests after pause = %d, want %d", got, requestsBefore)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "error")); got != 1 {
		t.Errorf("subscription error iterations after paused round = %v, want 1", got)
	}
	if got := countErrorLinesSubscribe(fx.logLines(t)); got != 1 {
		t.Errorf("error logs after paused round = %d, want 1", got)
	}

	// The poll loop sharing the controller stops too and sends no upstream requests.
	pollLoop := poll.New(poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: 10,
		JavDB:       fx.api,
		QBT:         fx.qc,
		Store:       fx.store,
		Metrics:     fx.metrics,
		Logger:      fx.logger,
		Now:         fx.opts.Now,
		Pause:       shared,
	})
	if err := pollLoop.Round(ctx); err != nil {
		t.Fatalf("paused poll Round returned %v, want nil", err)
	}
	if got := len(fx.javdbRequests()); got != requestsBefore {
		t.Errorf("javdb requests after shared pause poll call = %d, want %d (both loops stop)", got, requestsBefore)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 0 {
		t.Errorf("poll iterations after shared pause = %v, want 0", got)
	}
}

type failingSubscribeStore struct {
	subscribe.Store
	mu         sync.Mutex
	failUpsert int
}

func (s *failingSubscribeStore) UpsertSubscription(ctx context.Context, actressActorID, note string, floorDate time.Time, enabled bool) (store.Subscription, error) {
	s.mu.Lock()
	if s.failUpsert > 0 {
		s.failUpsert--
		s.mu.Unlock()
		return store.Subscription{}, errors.New("postgres temporarily unavailable")
	}
	s.mu.Unlock()
	return s.Store.UpsertSubscription(ctx, actressActorID, note, floorDate, enabled)
}

func TestSubscriptionPostgresTransientSkipRecoversNextRoundWithoutPause(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fs := &failingSubscribeStore{Store: fx.store, failUpsert: 1}
	fx.opts.Store = fs
	fx.restartLoop()

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with unavailable Postgres = nil, want error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "error")); got != 1 {
		t.Errorf("subscription error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != 0 {
		t.Errorf("subscription last success = %v, want 0", got)
	}
	if got := len(fx.javdbRequests()); got != 0 {
		t.Errorf("javdb requests while Postgres failed = %d, want 0 (round skipped)", got)
	}

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 1 {
		t.Errorf("subscription ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != float64(fixedNow.Unix()) {
		t.Errorf("subscription last success = %v, want %d", got, fixedNow.Unix())
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v after recovery, want 0", got)
	}
}

func TestSubscriptionAllDetailsFailSkipsRoundThenRecovers(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA",
		[]map[string]string{
			{"id": "movieA", "number": "ABC-001", "release_date": "2026-12-22"},
			{"id": "movieB", "number": "ABC-002", "release_date": "2026-12-22"},
		},
		[]map[string]string{},
		[]map[string]string{},
	)
	fx.javdb.setDetailFailures(2)

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with every detail failing = nil, want error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "error")); got != 1 {
		t.Errorf("subscription error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != 0 {
		t.Errorf("subscription last success = %v, want 0", got)
	}
	if _, err := fx.store.GetTask(ctx, "movieA"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("movieA task err after all-detail fail = %v, want ErrNotFound", err)
	}

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 1 {
		t.Errorf("subscription ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != float64(fixedNow.Unix()) {
		t.Errorf("subscription last success = %v, want %d", got, fixedNow.Unix())
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v after recovery, want 0", got)
	}
}

func TestSubscriptionPartialDetailFailureStillCompletesRound(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA",
		[]map[string]string{
			{"id": "movieA", "number": "ABC-001", "release_date": "2026-12-22"},
			{"id": "movieB", "number": "ABC-002", "release_date": "2026-12-22"},
		},
		[]map[string]string{},
		[]map[string]string{},
	)
	fx.javdb.setDetailFailures(1)

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round with one detail failure = %v, want nil (not a whole-round outage)", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 1 {
		t.Errorf("subscription ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
}
