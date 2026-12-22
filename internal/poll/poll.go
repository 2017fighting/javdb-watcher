// Package poll runs one complete round of the JavDB want-list loop.
package poll

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/enqueue"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const loopName = "poll"

// JavDB is the upstream surface a poll round needs.
type JavDB interface {
	AllListItems(ctx context.Context, listID string) ([]appapi.ListItem, error)
	Magnets(ctx context.Context, movieID string) ([]appapi.Magnet, error)
	RemoveFromList(ctx context.Context, listID, movieID string) error
}

// MTeam is the optional private-tracker surface a poll round needs.
type MTeam = enqueue.MTeam

// QBT is the qBittorrent surface a poll round needs.
type QBT = enqueue.QBT

// Store is the persistence surface a poll round needs.
type Store interface {
	VersionByMovieID(ctx context.Context, movieID string) (store.Version, error)
	GetVersion(ctx context.Context, infohash string) (store.Version, error)
	CreateTaskIfAbsent(ctx context.Context, movieID, number string, subscriptionID *int64) (store.Task, bool, error)
	CreateVersion(ctx context.Context, v store.Version) (store.Version, error)
	UpdateVersionHandedOff(ctx context.Context, infohash string, listRemovalPending bool) (store.Version, error)
	RecordVersionTransientError(ctx context.Context, infohash, lastError string, nextAttemptAt time.Time) (store.Version, error)
	UpdateVersionFailed(ctx context.Context, infohash, lastError string) (store.Version, error)
	ListDuePendingVersions(ctx context.Context, now time.Time) ([]store.Version, error)
	GetTask(ctx context.Context, movieID string) (store.Task, error)
	PendingVersionStats(ctx context.Context) (count int, oldestCreatedAt *time.Time, err error)
	CountListRemovalsPending(ctx context.Context) (int, error)
	ListDueListRemovals(ctx context.Context, now time.Time) ([]store.Version, error)
	RecordListRemovalFailure(ctx context.Context, infohash, lastError string, nextAttemptAt time.Time) (store.Version, error)
	ClearVersionListRemoval(ctx context.Context, infohash string) error
}

// Options are the constructor inputs shared by production and test assembly.
type Options struct {
	ListID      string
	Category    string
	MaxPerRound int
	DryRun      bool
	JavDB       JavDB
	MTeam       MTeam
	QBT         QBT
	Store       Store
	Metrics     *obs.Metrics
	Logger      *slog.Logger
	Now         func() time.Time
	Pause       *pause.Controller
}

// Loop executes the poll loop's rounds.
type Loop struct {
	listID      string
	category    string
	maxPerRound int
	dryRun      bool
	javdb       JavDB
	mteam       MTeam
	qbt         QBT
	store       Store
	metrics     *obs.Metrics
	logger      *slog.Logger
	nowFn       func() time.Time
	pause       *pause.Controller
	listErrors  int
	enqueuer    *enqueue.Enqueuer
}

// New constructs a poll loop.
func New(opts Options) *Loop {
	l := &Loop{
		listID:      opts.ListID,
		category:    opts.Category,
		maxPerRound: opts.MaxPerRound,
		dryRun:      opts.DryRun,
		javdb:       opts.JavDB,
		mteam:       opts.MTeam,
		qbt:         opts.QBT,
		store:       opts.Store,
		metrics:     opts.Metrics,
		logger:      opts.Logger,
		nowFn:       opts.Now,
	}
	if l.metrics == nil {
		l.metrics = obs.New()
	}
	if l.logger == nil {
		l.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if l.nowFn == nil {
		l.nowFn = time.Now
	}
	l.pause = opts.Pause
	if l.pause == nil {
		l.pause = pause.New(l.metrics, l.logger)
	}
	l.enqueuer = enqueue.New(enqueue.Options{
		Loop:               loopName,
		ListRemovalPending: true,
		Category:           l.category,
		DryRun:             l.dryRun,
		JavDB:              l.javdb,
		MTeam:              l.mteam,
		QBT:                l.qbt,
		Store:              l.store,
		Metrics:            l.metrics,
		Logger:             l.logger,
		Now:                l.nowFn,
		Pause:              l.pause,
	})
	return l
}

// Round runs one poll round: read every list page until empty, resolve each
// item without a version record, persist pending before adding, mark handed
// off on success, then emit one info summary. A terminal JavDB failure pauses
// both loops; transient failures fail only this round.
func (l *Loop) Round(ctx context.Context) (err error) {
	if l.pause.Paused() {
		return nil
	}
	defer func() {
		if l.pause.Paused() && err == nil {
			return
		}
		if err != nil {
			l.metrics.LoopIterations.WithLabelValues(loopName, "error").Inc()
			if appapi.IsAuthError(err) {
				l.pause.Trigger(loopName, pause.ReasonTokenInvalid, err)
			}
			return
		}
		l.metrics.LoopIterations.WithLabelValues(loopName, "ok").Inc()
		l.metrics.RecordLoopSuccess(loopName, l.nowFn())
	}()
	return l.round(ctx)
}

func (l *Loop) round(ctx context.Context) error {
	if l.pause.Paused() {
		return nil
	}
	if err := l.processListRemovals(ctx); err != nil {
		return err
	}
	l.refreshRemovalBacklog(ctx)

	items, err := l.javdb.AllListItems(ctx, l.listID)
	if err != nil {
		l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
		if appapi.IsAuthError(err) {
			return fmt.Errorf("poll read list: %w", err)
		}
		l.listErrors++
		if l.listErrors >= 3 {
			pauseErr := fmt.Errorf("poll read list failed 3 consecutive rounds: %w", err)
			l.pause.Trigger(loopName, pause.ReasonListGone, pauseErr)
			return pauseErr
		}
		l.logger.Error("poll read list failed", "loop", loopName, "error_code", appapi.Classify(err), "error", err.Error(), "consecutive_failures", l.listErrors)
		return fmt.Errorf("poll read list: %w", err)
	}
	l.listErrors = 0
	l.metrics.RecordUpstream("javdb", "ok")

	seen := len(items)
	handedOff := 0
	waitingForMagnet := 0
	if err := l.retryDueVersions(ctx, &handedOff); err != nil {
		return err
	}
	for _, item := range items {
		if l.pause.Paused() {
			return nil
		}
		if l.maxPerRound > 0 && handedOff >= l.maxPerRound {
			break
		}
		outcome, err := l.enqueuer.Enqueue(ctx, enqueue.Candidate{
			MovieID: item.MovieID,
			Number:  item.Number,
		})
		if err != nil {
			return err
		}
		switch outcome {
		case enqueue.OutcomeHandedOff:
			handedOff++
		case enqueue.OutcomeWaitingForMagnet:
			waitingForMagnet++
		}
	}

	l.metrics.SetListWaiting(waitingForMagnet)
	l.refreshBacklog(ctx)
	l.logger.Info("poll round summary",
		"loop", loopName,
		"seen", seen,
		"handed_off", handedOff,
		"waiting_for_magnet", waitingForMagnet,
		"dry_run", l.dryRun,
	)
	return nil
}

func (l *Loop) retryDueVersions(ctx context.Context, handedOff *int) error {
	if l.maxPerRound > 0 && *handedOff >= l.maxPerRound {
		return nil
	}
	remaining := 0
	if l.maxPerRound > 0 {
		remaining = l.maxPerRound - *handedOff
	}
	n, err := l.enqueuer.RetryDue(ctx, remaining)
	if err != nil {
		return err
	}
	*handedOff += n
	return nil
}

func (l *Loop) processListRemovals(ctx context.Context) error {
	if l.pause.Paused() {
		return nil
	}
	versions, err := l.store.ListDueListRemovals(ctx, l.nowFn())
	if err != nil {
		l.logger.Error("poll list due removals failed", "loop", loopName, "error", err.Error())
		return fmt.Errorf("poll list due removals: %w", err)
	}
	for _, v := range versions {
		if l.pause.Paused() {
			return nil
		}
		if l.dryRun {
			l.logger.Info("poll dry-run would remove list item",
				"loop", loopName,
				"movie_id", v.MovieID,
				"infohash", v.Infohash,
				"dry_run", true,
			)
			continue
		}
		if err := l.javdb.RemoveFromList(ctx, l.listID, v.MovieID); err != nil {
			l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
			if appapi.IsAuthError(err) {
				return fmt.Errorf("poll remove list item %s: %w", v.MovieID, err)
			}
			next := l.nowFn().Add(removalBackoff(v.Attempts))
			if _, recErr := l.store.RecordListRemovalFailure(ctx, v.Infohash, err.Error(), next); recErr != nil {
				l.logger.Error("poll record list removal failure failed",
					"loop", loopName,
					"movie_id", v.MovieID,
					"infohash", v.Infohash,
					"error", recErr.Error(),
				)
				return fmt.Errorf("poll record list removal failure %s: %w", v.Infohash, recErr)
			}
			l.logger.Error("poll list removal failed",
				"loop", loopName,
				"movie_id", v.MovieID,
				"infohash", v.Infohash,
				"attempt", v.Attempts+1,
				"error_code", appapi.Classify(err),
				"error", err.Error(),
			)
			continue
		}
		l.metrics.RecordUpstream("javdb", "ok")
		if err := l.store.ClearVersionListRemoval(ctx, v.Infohash); err != nil {
			l.logger.Error("poll clear list removal failed",
				"loop", loopName,
				"movie_id", v.MovieID,
				"infohash", v.Infohash,
				"error", err.Error(),
			)
			return fmt.Errorf("poll clear list removal %s: %w", v.Infohash, err)
		}
		l.logger.Debug("poll list item removed",
			"loop", loopName,
			"movie_id", v.MovieID,
			"infohash", v.Infohash,
		)
	}
	return nil
}

// removalBackoff starts at 1m and doubles up to 30m for each prior failure.
func removalBackoff(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	delay := time.Minute
	for i := 0; i < attempts && delay < 30*time.Minute; i++ {
		delay *= 2
	}
	if delay > 30*time.Minute {
		delay = 30 * time.Minute
	}
	return delay
}

func (l *Loop) refreshRemovalBacklog(ctx context.Context) {
	removals, err := l.store.CountListRemovalsPending(ctx)
	if err != nil {
		l.logger.Warn("poll removal backlog failed", "loop", loopName, "error", err.Error())
		return
	}
	l.metrics.ListRemovalsPending.Set(float64(removals))
}

func (l *Loop) recordUpstreamError(upstream string, err error, permanent bool) {
	if permanent {
		l.metrics.RecordUpstream(upstream, "permanent")
		return
	}
	l.metrics.RecordUpstream(upstream, "transient")
}

func (l *Loop) refreshBacklog(ctx context.Context) {
	pending, oldest, err := l.store.PendingVersionStats(ctx)
	if err != nil {
		l.logger.Warn("poll pending stats failed", "loop", loopName, "error", err.Error())
		return
	}
	age := time.Duration(0)
	if oldest != nil {
		age = l.nowFn().Sub(*oldest)
		if age < 0 {
			age = 0
		}
	}
	removals, err := l.store.CountListRemovalsPending(ctx)
	if err != nil {
		l.logger.Warn("poll removal backlog failed", "loop", loopName, "error", err.Error())
		return
	}
	l.metrics.SetBacklog(pending, age, removals)
}
