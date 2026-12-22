// Package subscribe runs one complete round of the JavDB actress subscription
// loop.
package subscribe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/enqueue"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const (
	loopName             = "subscription"
	pagesPerSubscription = 3
	shanghaiZoneName     = "Asia/Shanghai"
)

// JavDB is the upstream surface a subscription round needs.
type JavDB interface {
	ActressWorks(ctx context.Context, actorID string, page int) ([]appapi.ActressWork, error)
	Detail(ctx context.Context, movieID string) (appapi.MovieDetail, error)
	TagVocabulary(ctx context.Context, tagType int) ([]appapi.Tag, error)
	Magnets(ctx context.Context, movieID string) ([]appapi.Magnet, error)
}

// MTeam is the optional private-tracker surface a subscription round needs.
type MTeam interface {
	Resolve(ctx context.Context, number string) (mteam.Torrent, error)
}

// QBT is the qBittorrent surface a subscription round needs.
type QBT interface {
	HasTorrent(ctx context.Context, infohash string) (bool, error)
	AddMagnet(ctx context.Context, magnetURL, category string) (alreadyExists bool, err error)
	AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (alreadyExists bool, err error)
}

// Store is the persistence surface a subscription round needs.
type Store interface {
	UpsertSubscription(ctx context.Context, actressActorID, note string, floorDate time.Time, enabled bool) (store.Subscription, error)
	ListSubscriptions(ctx context.Context) ([]store.Subscription, error)
	SetSubscriptionEnabled(ctx context.Context, id int64, enabled bool) error
	GetTask(ctx context.Context, movieID string) (store.Task, error)
	VersionByMovieID(ctx context.Context, movieID string) (store.Version, error)
	GetVersion(ctx context.Context, infohash string) (store.Version, error)
	CreateTaskIfAbsent(ctx context.Context, movieID, number string, subscriptionID *int64) (store.Task, bool, error)
	CreateVersion(ctx context.Context, v store.Version) (store.Version, error)
	UpdateVersionHandedOff(ctx context.Context, infohash string, listRemovalPending bool) (store.Version, error)
	RecordVersionTransientError(ctx context.Context, infohash, lastError string, nextAttemptAt time.Time) (store.Version, error)
	UpdateVersionFailed(ctx context.Context, infohash, lastError string) (store.Version, error)
	ListDuePendingVersions(ctx context.Context, now time.Time) ([]store.Version, error)
	InsertSkip(ctx context.Context, subscriptionID int64, movieID, number, title string, releaseDate *time.Time, reason string) (bool, error)
	PendingVersionStats(ctx context.Context) (count int, oldestCreatedAt *time.Time, err error)
	CountListRemovalsPending(ctx context.Context) (int, error)
}

// Options are the constructor inputs shared by production and test assembly.
type Options struct {
	Subscriptions []config.Subscription
	Category      string
	MaxPerRound   int
	DryRun        bool
	JavDB         JavDB
	MTeam         MTeam
	QBT           QBT
	Store         Store
	Metrics       *obs.Metrics
	Logger        *slog.Logger
	Now           func() time.Time
	Pause         *pause.Controller
}

// Loop executes the subscription loop's rounds.
type Loop struct {
	subscriptions []config.Subscription
	category      string
	maxPerRound   int
	dryRun        bool
	javdb         JavDB
	mteam         MTeam
	qbt           QBT
	store         Store
	metrics       *obs.Metrics
	logger        *slog.Logger
	nowFn         func() time.Time
	pause         *pause.Controller
	enqueuer      *enqueue.Enqueuer
	screen        *screenRules
}

// New constructs a subscription loop.
func New(opts Options) *Loop {
	l := &Loop{
		subscriptions: append([]config.Subscription(nil), opts.Subscriptions...),
		category:      opts.Category,
		maxPerRound:   opts.MaxPerRound,
		dryRun:        opts.DryRun,
		javdb:         opts.JavDB,
		mteam:         opts.MTeam,
		qbt:           opts.QBT,
		store:         opts.Store,
		metrics:       opts.Metrics,
		logger:        opts.Logger,
		nowFn:         opts.Now,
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
		ListRemovalPending: false,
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

func (l *Loop) itemLevel() slog.Level {
	if l.dryRun {
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

// Round runs one subscription round: sync yaml subscriptions into the
// database, then read the latest works for every enabled subscription. A
// terminal JavDB failure pauses both loops; transient failures fail only this
// round.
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
	var subs []store.Subscription
	var err error
	if l.dryRun {
		subs, err = l.resolveSubscriptionsDryRun(ctx)
		if err != nil {
			return err
		}
	} else {
		if err := l.syncSubscriptions(ctx); err != nil {
			return err
		}
		subs, err = l.store.ListSubscriptions(ctx)
		if err != nil {
			l.logger.Error("subscription list failed", "loop", loopName, "error", err.Error())
			return fmt.Errorf("subscription list: %w", err)
		}
	}

	type fetchedWork struct {
		sub  store.Subscription
		work appapi.ActressWork
	}
	seen := 0
	var fetched []fetchedWork
	for _, sub := range subs {
		if !sub.Enabled {
			continue
		}
		for page := 1; page <= pagesPerSubscription; page++ {
			if l.pause.Paused() {
				return nil
			}
			works, err := l.javdb.ActressWorks(ctx, sub.ActressActorID, page)
			if err != nil {
				l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
				if !appapi.IsAuthError(err) {
					l.logger.Error("subscription read works failed",
						"loop", loopName,
						"subscription_id", sub.ID,
						"actor_id", sub.ActressActorID,
						"page", page,
						"error_code", appapi.Classify(err),
						"error", err.Error(),
					)
				}
				return fmt.Errorf("subscription read works %s page %d: %w", sub.ActressActorID, page, err)
			}
			l.metrics.RecordUpstream("javdb", "ok")
			seen += len(works)
			for _, work := range works {
				fetched = append(fetched, fetchedWork{sub: sub, work: work})
			}
		}
	}

	handedOff := 0
	waitingForMagnet := 0
	skipped := 0
	detailAttempts := 0
	detailFailures := 0
	var lastDetailErr error
	remaining := 0
	if l.maxPerRound > 0 {
		remaining = l.maxPerRound
	}
	if l.pause.Paused() {
		return nil
	}
	retried, err := l.enqueuer.RetryDue(ctx, remaining)
	if err != nil {
		return err
	}
	handedOff = retried
	processed := map[string]bool{}
	screenResolved := false
	var screen *screenRules
	for _, item := range fetched {
		if l.pause.Paused() {
			return nil
		}
		if l.maxPerRound > 0 && handedOff >= l.maxPerRound {
			break
		}
		sub, work := item.sub, item.work
		if workBeforeFloor(work.ReleaseDate, sub.FloorDate) {
			l.logger.Log(ctx, l.itemLevel(), "subscription work before floor",
				"loop", loopName,
				"movie_id", work.MovieID,
				"number", work.Number,
				"release_date", dateKey(work.ReleaseDate),
				"floor_date", dateKey(sub.FloorDate),
				"dry_run", l.dryRun,
			)
			continue
		}
		if processed[work.MovieID] {
			continue
		}
		processed[work.MovieID] = true

		recorded, err := l.hasRecord(ctx, work.MovieID)
		if err != nil {
			return err
		}
		if recorded {
			l.logger.Log(ctx, l.itemLevel(), "subscription work already recorded",
				"loop", loopName,
				"movie_id", work.MovieID,
				"number", work.Number,
				"dry_run", l.dryRun,
			)
			continue
		}

		if !screenResolved {
			screenResolved = true
			screen, err = l.resolveScreen(ctx)
			if err != nil {
				return err
			}
		}
		if screen != nil {
			detailAttempts++
			detail, err := l.javdb.Detail(ctx, work.MovieID)
			if err != nil {
				l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
				if appapi.IsAuthError(err) {
					return fmt.Errorf("subscription read detail %s: %w", work.MovieID, err)
				}
				detailFailures++
				lastDetailErr = err
				l.logger.Error("subscription read detail failed",
					"loop", loopName,
					"subscription_id", sub.ID,
					"movie_id", work.MovieID,
					"number", work.Number,
					"error_code", appapi.Classify(err),
					"error", err.Error(),
				)
				continue
			}
			l.metrics.RecordUpstream("javdb", "ok")
			if reason := screen.match(detail.Tags); reason != "" {
				number := detail.Number
				if number == "" {
					number = work.Number
				}
				if l.dryRun {
					skipped++
					l.logger.Info("subscription dry-run would skip work",
						"loop", loopName,
						"subscription_id", sub.ID,
						"movie_id", work.MovieID,
						"number", number,
						"title", detail.Title,
						"reason", reason,
						"dry_run", true,
					)
					continue
				}
				releaseDate := detailReleaseDate(detail.ReleaseDate, work.ReleaseDate)
				inserted, err := l.store.InsertSkip(ctx, sub.ID, work.MovieID, number, detail.Title, releaseDate, reason)
				if err != nil {
					l.logger.Error("subscription record skip failed",
						"loop", loopName,
						"subscription_id", sub.ID,
						"movie_id", work.MovieID,
						"number", number,
						"reason", reason,
						"error", err.Error(),
					)
					return fmt.Errorf("subscription record skip %s: %w", work.MovieID, err)
				}
				skipped++
				if inserted {
					l.metrics.IncSkip(reason)
				}
				l.logger.Debug("subscription work skipped",
					"loop", loopName,
					"subscription_id", sub.ID,
					"movie_id", work.MovieID,
					"number", number,
					"title", detail.Title,
					"reason", reason,
				)
				continue
			}
		}

		outcome, err := l.enqueuer.Enqueue(ctx, enqueue.Candidate{
			MovieID:        work.MovieID,
			Number:         work.Number,
			SubscriptionID: &sub.ID,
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

	if detailAttempts > 0 && detailFailures == detailAttempts {
		return fmt.Errorf("subscription detail reads all failed (%d): %w", detailAttempts, lastDetailErr)
	}
	l.refreshBacklog(ctx)
	l.logger.Info("subscription round summary",
		"loop", loopName,
		"seen", seen,
		"handed_off", handedOff,
		"waiting_for_magnet", waitingForMagnet,
		"skipped", skipped,
		"dry_run", l.dryRun,
	)
	return nil
}

func (l *Loop) refreshBacklog(ctx context.Context) {
	pending, oldest, err := l.store.PendingVersionStats(ctx)
	if err != nil {
		l.logger.Warn("subscription pending stats failed", "loop", loopName, "error", err.Error())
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
		l.logger.Warn("subscription removal backlog failed", "loop", loopName, "error", err.Error())
		return
	}
	l.metrics.SetBacklog(pending, age, removals)
}

func (l *Loop) hasRecord(ctx context.Context, movieID string) (bool, error) {
	if _, err := l.store.GetTask(ctx, movieID); err == nil {
		return true, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		l.logger.Warn("subscription task check failed", "loop", loopName, "movie_id", movieID, "error", err.Error())
		return false, fmt.Errorf("subscription task check %s: %w", movieID, err)
	}
	if _, err := l.store.VersionByMovieID(ctx, movieID); err == nil {
		return true, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		l.logger.Warn("subscription version check failed", "loop", loopName, "movie_id", movieID, "error", err.Error())
		return false, fmt.Errorf("subscription version check %s: %w", movieID, err)
	}
	return false, nil
}

func workBeforeFloor(releaseDate, floorDate time.Time) bool {
	if releaseDate.IsZero() {
		return true
	}
	return dateKey(releaseDate) < dateKey(floorDate)
}

func dateKey(t time.Time) string {
	return t.Format("2006-01-02")
}

func (l *Loop) resolveSubscriptionsDryRun(ctx context.Context) ([]store.Subscription, error) {
	existing, err := l.store.ListSubscriptions(ctx)
	if err != nil {
		l.logger.Error("subscription list failed", "loop", loopName, "error", err.Error())
		return nil, fmt.Errorf("subscription list: %w", err)
	}
	byActor := make(map[string]store.Subscription, len(existing))
	for _, sub := range existing {
		byActor[sub.ActressActorID] = sub
	}
	today := shanghaiDate(l.nowFn())
	resolved := make([]store.Subscription, 0, len(l.subscriptions))
	for _, cfgSub := range l.subscriptions {
		if sub, ok := byActor[cfgSub.ID]; ok {
			sub.Enabled = true
			sub.Note = cfgSub.Note
			resolved = append(resolved, sub)
			continue
		}
		resolved = append(resolved, store.Subscription{
			ActressActorID: cfgSub.ID,
			Note:           cfgSub.Note,
			FloorDate:      today,
			Enabled:        true,
		})
	}
	return resolved, nil
}

func (l *Loop) syncSubscriptions(ctx context.Context) error {
	today := shanghaiDate(l.nowFn())
	configured := map[string]bool{}
	for _, sub := range l.subscriptions {
		if _, err := l.store.UpsertSubscription(ctx, sub.ID, sub.Note, today, true); err != nil {
			l.logger.Error("subscription sync upsert failed",
				"loop", loopName,
				"actor_id", sub.ID,
				"error", err.Error(),
			)
			return fmt.Errorf("subscription sync %s: %w", sub.ID, err)
		}
		configured[sub.ID] = true
	}
	existing, err := l.store.ListSubscriptions(ctx)
	if err != nil {
		l.logger.Error("subscription sync list failed", "loop", loopName, "error", err.Error())
		return fmt.Errorf("subscription sync list: %w", err)
	}
	for _, sub := range existing {
		if configured[sub.ActressActorID] || !sub.Enabled {
			continue
		}
		if err := l.store.SetSubscriptionEnabled(ctx, sub.ID, false); err != nil {
			l.logger.Error("subscription disable failed",
				"loop", loopName,
				"subscription_id", sub.ID,
				"actor_id", sub.ActressActorID,
				"error", err.Error(),
			)
			return fmt.Errorf("subscription disable %s: %w", sub.ActressActorID, err)
		}
	}
	return nil
}

func shanghaiDate(now time.Time) time.Time {
	loc, err := time.LoadLocation(shanghaiZoneName)
	if err != nil {
		loc = time.FixedZone(shanghaiZoneName, 8*60*60)
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
}

func (l *Loop) recordUpstreamError(upstream string, err error, permanent bool) {
	if permanent {
		l.metrics.RecordUpstream(upstream, "permanent")
		return
	}
	l.metrics.RecordUpstream(upstream, "transient")
}
