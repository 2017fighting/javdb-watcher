package poll_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

func (f *fakeJavDB) setListFailures(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listFailures = n
}

func (f *fakeJavDB) setMagnetAuthFailures(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.magnetAuthFailures = n
}

func (fx *fixture) rebuildLoop() {
	fx.loop = poll.New(fx.opts)
}

func countErrorLines(lines []map[string]any) int {
	n := 0
	for _, line := range lines {
		if line["level"] == "error" {
			n++
		}
	}
	return n
}

func countPauseErrorLines(lines []map[string]any, reason, errorCode string) int {
	n := 0
	for _, line := range lines {
		if line["level"] == "error" && line["loop"] == "poll" &&
			line["reason"] == reason && line["paused"] == true &&
			line["error_code"] == errorCode {
			n++
		}
	}
	return n
}

func TestPollTokenInvalidPausesLoopsOnceAndStopsUpstream(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10)
	fx.javdb.setItems(
		[]map[string]string{{"id": "movieA", "number": "ABC-001"}},
		[]map[string]string{},
	)
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnetAuthFailures(1)

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with invalid runtime token = nil, want error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Errorf("jw_paused{token_invalid} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 0 {
		t.Errorf("poll ok iterations = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("poll last success = %v, want 0 before any success", got)
	}
	// Paused is set, so the VMRule condition (stall AND jw_paused == 0) is false.
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Fatal("paused must be 1 so JavdbWatcherLoopStalled is suppressed")
	}
	lines := fx.logLines(t)
	if got := countErrorLines(lines); got != 1 {
		t.Fatalf("error logs at pause = %d, want exactly 1; logs=%v", got, lines)
	}

	requestsBefore := len(fx.javdbRequests())
	qbtBefore := len(fx.qbtRequests())
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("paused Round returned %v, want nil", err)
	}
	if got := len(fx.javdbRequests()); got != requestsBefore {
		t.Errorf("javdb requests after pause = %d, want %d (no upstream calls)", got, requestsBefore)
	}
	if got := len(fx.qbtRequests()); got != qbtBefore {
		t.Errorf("qbt requests after pause = %d, want %d (no upstream calls)", got, qbtBefore)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations after paused round = %v, want 1 (loop stopped)", got)
	}
	if got := countErrorLines(fx.logLines(t)); got != 1 {
		t.Errorf("error logs after paused round = %d, want 1 (logged once)", got)
	}
}

func TestPollListGoneAfterThreeConsecutiveReadFailures(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10)
	fx.javdb.setListFailures(3)

	for round := 1; round <= 3; round++ {
		if err := fx.loop.Round(ctx); err == nil {
			t.Fatalf("Round %d with list read failure = nil, want error", round)
		}
		wantPaused := 0.0
		if round == 3 {
			wantPaused = 1
		}
		if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != wantPaused {
			t.Errorf("round %d jw_paused{list_gone} = %v, want %v", round, got, wantPaused)
		}
		if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != float64(round) {
			t.Errorf("round %d poll error iterations = %v, want %d", round, got, round)
		}
		if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
			t.Errorf("round %d poll last success = %v, want 0", round, got)
		}
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
	lines := fx.logLines(t)
	if got := countPauseErrorLines(lines, pause.ReasonListGone, appapi.CodeProtocol); got != 1 {
		t.Fatalf("pause error logs = %d, want 1; logs=%v", got, lines)
	}

	requestsBefore := len(fx.javdbRequests())
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("paused Round returned %v, want nil", err)
	}
	if got := len(fx.javdbRequests()); got != requestsBefore {
		t.Errorf("javdb requests after list_gone pause = %d, want %d", got, requestsBefore)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 3 {
		t.Errorf("poll error iterations after paused round = %v, want 3", got)
	}
	if got := countPauseErrorLines(fx.logLines(t), pause.ReasonListGone, appapi.CodeProtocol); got != 1 {
		t.Errorf("pause error logs after paused round = %d, want 1", got)
	}
}

func TestPollListReadFailureCounterResetsOnSuccess(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10)
	fx.javdb.setListFailures(2)

	for i := 0; i < 2; i++ {
		if err := fx.loop.Round(ctx); err == nil {
			t.Fatal("list read failure round = nil, want error")
		}
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Fatalf("jw_paused{list_gone} = %v after 2 failures, want 0", got)
	}
	// A successful empty read resets the consecutive-failure counter.
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("poll ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != float64(fixedNow.Unix()) {
		t.Errorf("poll last success = %v, want %d", got, fixedNow.Unix())
	}

	fx.javdb.setListFailures(2)
	for i := 0; i < 2; i++ {
		if err := fx.loop.Round(ctx); err == nil {
			t.Fatal("list read failure round = nil, want error")
		}
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v after reset and 2 more failures, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 4 {
		t.Errorf("poll error iterations = %v, want 4", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != float64(fixedNow.Unix()) {
		t.Errorf("poll last success after failures = %v, want unchanged %d", got, fixedNow.Unix())
	}
}

type failingPollStore struct {
	poll.Store
	mu             sync.Mutex
	failListRemove int
}

func (s *failingPollStore) ListDueListRemovals(ctx context.Context, now time.Time) ([]store.Version, error) {
	s.mu.Lock()
	if s.failListRemove > 0 {
		s.failListRemove--
		s.mu.Unlock()
		return nil, errors.New("postgres temporarily unavailable")
	}
	s.mu.Unlock()
	return s.Store.ListDueListRemovals(ctx, now)
}

func TestPollPostgresTransientSkipRecoversNextRoundWithoutPause(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10)
	fs := &failingPollStore{Store: fx.store, failListRemove: 1}
	fx.opts.Store = fs
	fx.rebuildLoop()

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with unavailable Postgres = nil, want error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("poll last success = %v, want 0", got)
	}
	if got := len(fx.javdbRequests()); got != 0 {
		t.Errorf("javdb requests while Postgres failed = %d, want 0 (round skipped)", got)
	}

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("poll ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != float64(fixedNow.Unix()) {
		t.Errorf("poll last success = %v, want %d", got, fixedNow.Unix())
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v after recovery, want 0", got)
	}
}

type loginFailingQBT struct {
	mu   sync.Mutex
	fail bool
	adds int
}

func (q *loginFailingQBT) HasTorrent(ctx context.Context, infohash string) (bool, error) {
	return false, nil
}

func (q *loginFailingQBT) AddMagnet(ctx context.Context, magnetURL, category string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.adds++
	if q.fail {
		q.fail = false
		return false, &qbittorrent.Error{Op: "login", Message: "Fails.", Permanent: false}
	}
	return false, nil
}

func (q *loginFailingQBT) AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (bool, error) {
	return false, nil
}

func TestPollQBTLoginFailureSkipsRoundThenRecoversWithoutPause(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10)
	qbt := &loginFailingQBT{fail: true}
	fx.opts.QBT = qbt
	fx.rebuildLoop()
	fx.javdb.setItems(
		[]map[string]string{{"id": "movieA", "number": "ABC-001"}},
		[]map[string]string{},
	)
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err == nil {
		t.Fatal("Round with qbt login failure = nil, want skipped round error")
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("poll last success = %v, want 0", got)
	}
	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("pending version: %v", err)
	}
	if v.State != store.StatePending || v.Attempts != 0 || v.NextAttemptAt != nil {
		t.Fatalf("version after login failure = %+v, want pending with attempts=0 and immediate retry", v)
	}

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("poll ok iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != float64(fixedNow.Unix()) {
		t.Errorf("poll last success = %v, want %d", got, fixedNow.Unix())
	}
	v, err = fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("handed-off version: %v", err)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending {
		t.Fatalf("version after recovery = %+v, want handed_off with list removal pending", v)
	}
	if got := testutil.ToFloat64(fx.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("jw_paused{token_invalid} = %v after recovery, want 0", got)
	}
}
