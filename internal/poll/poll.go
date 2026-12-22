// Package poll runs one complete round of the JavDB want-list loop.
package poll

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pin"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const (
	loopName = "poll"
)

// JavDB is the upstream surface a poll round needs.
type JavDB interface {
	AllListItems(ctx context.Context, listID string) ([]appapi.ListItem, error)
	Magnets(ctx context.Context, movieID string) ([]appapi.Magnet, error)
	RemoveFromList(ctx context.Context, listID, movieID string) error
}

// MTeam is the optional private-tracker surface a poll round needs.
type MTeam interface {
	Resolve(ctx context.Context, number string) (mteam.Torrent, error)
}

// QBT is the qBittorrent surface a poll round needs.
type QBT interface {
	HasTorrent(ctx context.Context, infohash string) (bool, error)
	AddMagnet(ctx context.Context, magnetURL, category string) (alreadyExists bool, err error)
	AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (alreadyExists bool, err error)
}

// Store is the persistence surface a poll round needs.
type Store interface {
	VersionByMovieID(ctx context.Context, movieID string) (store.Version, error)
	GetVersion(ctx context.Context, infohash string) (store.Version, error)
	CreateTaskIfAbsent(ctx context.Context, movieID, number string, subscriptionID *int64) (store.Task, bool, error)
	CreateVersion(ctx context.Context, v store.Version) (store.Version, error)
	UpdateVersionHandedOff(ctx context.Context, infohash string, listRemovalPending bool) (store.Version, error)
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
	JavDB       JavDB
	MTeam       MTeam
	QBT         QBT
	Store       Store
	Metrics     *obs.Metrics
	Logger      *slog.Logger
	Now         func() time.Time
}

// Loop executes the poll loop's rounds.
type Loop struct {
	listID      string
	category    string
	maxPerRound int
	javdb       JavDB
	mteam       MTeam
	qbt         QBT
	store       Store
	metrics     *obs.Metrics
	logger      *slog.Logger
	nowFn       func() time.Time
}

// New constructs a poll loop.
func New(opts Options) *Loop {
	l := &Loop{
		listID:      opts.ListID,
		category:    opts.Category,
		maxPerRound: opts.MaxPerRound,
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
	return l
}

// Round runs one poll round: first process due list removals left by earlier
// handoffs, then read every list page until empty, resolve each item without a
// version record, persist pending before adding, mark handed off on success,
// then emit one info summary.
func (l *Loop) Round(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			l.metrics.LoopIterations.WithLabelValues(loopName, "error").Inc()
			return
		}
		l.metrics.LoopIterations.WithLabelValues(loopName, "ok").Inc()
		l.metrics.RecordLoopSuccess(loopName, l.nowFn())
	}()

	if err := l.processListRemovals(ctx); err != nil {
		return err
	}
	l.refreshRemovalBacklog(ctx)

	items, err := l.javdb.AllListItems(ctx, l.listID)
	if err != nil {
		l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
		l.logger.Error("poll read list failed", "loop", loopName, "error_code", appapi.Classify(err), "error", err.Error())
		return fmt.Errorf("poll read list: %w", err)
	}
	l.metrics.RecordUpstream("javdb", "ok")

	seen := len(items)
	handedOff := 0
	waitingForMagnet := 0
	for _, item := range items {
		if l.maxPerRound > 0 && handedOff >= l.maxPerRound {
			break
		}
		if _, err := l.store.VersionByMovieID(ctx, item.MovieID); err == nil {
			l.logger.Debug("poll item already has a version",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
			)
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			l.logger.Error("poll read version failed", "loop", loopName, "movie_id", item.MovieID, "error", err.Error())
			return fmt.Errorf("poll read version for %s: %w", item.MovieID, err)
		}

		magnets, err := l.javdb.Magnets(ctx, item.MovieID)
		if err != nil {
			l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
			l.logger.Error("poll read magnets failed",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
				"error_code", appapi.Classify(err),
				"error", err.Error(),
			)
			return fmt.Errorf("poll read magnets %s: %w", item.MovieID, err)
		}
		l.metrics.RecordUpstream("javdb", "ok")

		selected, ok := selectMagnet(magnets)
		if !ok {
			waitingForMagnet++
			l.logger.Debug("poll item waiting for magnet",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
			)
			continue
		}

		source := store.SourceJavDBMagnet
		infohash := selected.Hash
		var payload []byte
		if l.mteam != nil {
			torrent, err := l.mteam.Resolve(ctx, item.Number)
			if err != nil {
				l.logger.Debug("poll M-Team unavailable; falling back to JavDB magnet",
					"loop", loopName,
					"movie_id", item.MovieID,
					"number", item.Number,
					"error_code", mteam.Classify(err),
					"error", err.Error(),
				)
			} else {
				source = store.SourceMTeamTorrent
				infohash = torrent.Infohash
				payload = torrent.Bytes
			}
		}

		if _, err := l.store.GetVersion(ctx, infohash); err == nil {
			l.logger.Debug("poll infohash already recorded",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
				"infohash", infohash,
			)
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			l.logger.Error("poll read version by infohash failed",
				"loop", loopName,
				"movie_id", item.MovieID,
				"infohash", infohash,
				"error", err.Error(),
			)
			return fmt.Errorf("poll read version %s: %w", infohash, err)
		}

		if _, _, err := l.store.CreateTaskIfAbsent(ctx, item.MovieID, item.Number, nil); err != nil {
			l.logger.Error("poll persist task failed", "loop", loopName, "movie_id", item.MovieID, "error", err.Error())
			return fmt.Errorf("poll persist task %s: %w", item.MovieID, err)
		}
		version, err := l.store.CreateVersion(ctx, store.Version{
			Infohash: infohash,
			MovieID:  item.MovieID,
			Source:   source,
			Payload:  payload,
		})
		if err != nil {
			l.logger.Error("poll persist pending version failed",
				"loop", loopName,
				"movie_id", item.MovieID,
				"infohash", infohash,
				"error", err.Error(),
			)
			return fmt.Errorf("poll persist version %s: %w", infohash, err)
		}
		l.logger.Debug("poll version persisted pending",
			"loop", loopName,
			"movie_id", item.MovieID,
			"number", item.Number,
			"infohash", version.Infohash,
			"source", version.Source,
		)

		alreadyExists, err := l.ensureAdded(ctx, infohash, item.Number, source, payload)
		if err != nil {
			l.recordUpstreamError("qbittorrent", err, qbittorrent.IsPermanent(err))
			l.logger.Error("poll add to qbittorrent failed",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
				"infohash", infohash,
				"category", l.category,
				"error", err.Error(),
			)
			return fmt.Errorf("poll add %s: %w", infohash, err)
		}
		if alreadyExists {
			l.logger.Info("poll infohash already in qbittorrent",
				"loop", loopName,
				"movie_id", item.MovieID,
				"number", item.Number,
				"infohash", infohash,
			)
		}

		if _, err := l.store.UpdateVersionHandedOff(ctx, version.Infohash, true); err != nil {
			l.logger.Error("poll mark version handed off failed",
				"loop", loopName,
				"movie_id", item.MovieID,
				"infohash", version.Infohash,
				"error", err.Error(),
			)
			return fmt.Errorf("poll mark handed off %s: %w", version.Infohash, err)
		}
		l.metrics.IncHandoff(loopName)
		handedOff++
		l.logger.Debug("poll item handed off",
			"loop", loopName,
			"movie_id", item.MovieID,
			"number", item.Number,
			"infohash", version.Infohash,
			"source", version.Source,
			"category", l.category,
		)
	}

	l.metrics.SetListWaiting(waitingForMagnet)
	l.refreshBacklog(ctx)
	l.logger.Info("poll round summary",
		"loop", loopName,
		"seen", seen,
		"handed_off", handedOff,
		"waiting_for_magnet", waitingForMagnet,
	)
	return nil
}

func (l *Loop) processListRemovals(ctx context.Context) error {
	versions, err := l.store.ListDueListRemovals(ctx, l.nowFn())
	if err != nil {
		l.logger.Error("poll list due removals failed", "loop", loopName, "error", err.Error())
		return fmt.Errorf("poll list due removals: %w", err)
	}
	for _, v := range versions {
		if err := l.javdb.RemoveFromList(ctx, l.listID, v.MovieID); err != nil {
			l.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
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

func (l *Loop) ensureAdded(ctx context.Context, infohash, number, source string, payload []byte) (bool, error) {
	exists, err := l.qbt.HasTorrent(ctx, infohash)
	if err != nil {
		return false, err
	}
	l.metrics.RecordUpstream("qbittorrent", "ok")
	if exists {
		return true, nil
	}
	var already bool
	if source == store.SourceMTeamTorrent {
		already, err = l.qbt.AddTorrent(ctx, infohash, payload, l.category)
	} else {
		already, err = l.qbt.AddMagnet(ctx, appapi.MagnetLink(infohash, number), l.category)
	}
	if err != nil {
		return false, err
	}
	l.metrics.RecordUpstream("qbittorrent", "ok")
	return already, nil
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

func selectMagnet(magnets []appapi.Magnet) (pin.Candidate, bool) {
	candidates := make([]pin.Candidate, 0, len(magnets))
	for _, magnet := range magnets {
		createdAt := ""
		if !magnet.CreatedAt.IsZero() {
			createdAt = magnet.CreatedAt.UTC().Format("2006-01-02")
		}
		candidates = append(candidates, pin.Candidate{
			Name:       magnet.Name,
			Hash:       magnet.Hash,
			Size:       magnet.SizeMiB,
			CNSub:      magnet.Cnsub,
			HD:         magnet.HD,
			FilesCount: 0,
			CreatedAt:  createdAt,
		})
	}
	return pin.Select(candidates)
}
