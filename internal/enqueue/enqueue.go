// Package enqueue owns the shared source-selection, persistence, retry and
// qBittorrent handoff path used by both the WantWatch poll loop and the
// subscription loop.
package enqueue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/loopops"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/pin"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

// Outcome is what one enqueue attempt did with a todo.
type Outcome int

const (
	OutcomeHandedOff Outcome = iota
	OutcomeWaitingForMagnet
	OutcomeNoAction
	OutcomeNotHandedOff
)

// JavDB is the upstream surface needed to source a todo.
type JavDB interface {
	Magnets(ctx context.Context, movieID string) ([]appapi.Magnet, error)
}

// MTeam is the optional private-tracker surface needed to source a todo.
type MTeam interface {
	Resolve(ctx context.Context, number string) (mteam.Torrent, error)
}

// QBT is the qBittorrent surface needed to add a version.
type QBT interface {
	HasTorrent(ctx context.Context, infohash string) (bool, error)
	AddMagnet(ctx context.Context, magnetURL, category string) (alreadyExists bool, err error)
	AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (alreadyExists bool, err error)
}

// Store is the persistence surface needed to enqueue or retry a todo.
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
}

// Todo is one todo (a WantWatch item or a new subscription work) entering the
// shared source/persist/add path.
type Todo struct {
	MovieID        string
	Number         string
	SubscriptionID *int64
}

// Options are the constructor inputs shared by production and test assembly.
type Options struct {
	Loop               string
	ListRemovalPending bool
	Category           string
	DryRun             bool
	JavDB              JavDB
	MTeam              MTeam
	QBT                QBT
	Store              Store
	Metrics            *obs.Metrics
	Logger             *slog.Logger
	Now                func() time.Time
	Pause              *pause.Controller
}

// Enqueuer resolves one source, persists pending before adding, handles retry
// and failure states, marks handed off on success, and records upstream metrics.
type Enqueuer struct {
	loop               string
	listRemovalPending bool
	category           string
	dryRun             bool
	javdb              JavDB
	mteam              MTeam
	qbt                QBT
	store              Store
	metrics            *obs.Metrics
	logger             *slog.Logger
	nowFn              func() time.Time
	pause              *pause.Controller
}

// New constructs an Enqueuer.
func New(opts Options) *Enqueuer {
	e := &Enqueuer{
		loop:               opts.Loop,
		listRemovalPending: opts.ListRemovalPending,
		category:           opts.Category,
		dryRun:             opts.DryRun,
		javdb:              opts.JavDB,
		mteam:              opts.MTeam,
		qbt:                opts.QBT,
		store:              opts.Store,
		metrics:            opts.Metrics,
		logger:             opts.Logger,
		nowFn:              opts.Now,
		pause:              opts.Pause,
	}
	deps := loopops.Deps{Metrics: e.metrics, Logger: e.logger, Now: e.nowFn, Pause: e.pause}.WithDefaults()
	e.metrics, e.logger, e.nowFn, e.pause = deps.Metrics, deps.Logger, deps.Now, deps.Pause
	return e
}

// Enqueue runs the shared path for one todo.
func (e *Enqueuer) Enqueue(ctx context.Context, todo Todo) (Outcome, error) {
	if e.pause.Paused() {
		return OutcomeNoAction, nil
	}
	if _, err := e.store.VersionByMovieID(ctx, todo.MovieID); err == nil {
		e.logger.Log(ctx, loopops.ItemLogLevel(e.dryRun), "item already has a version",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"number", todo.Number,
			"dry_run", e.dryRun,
		)
		return OutcomeNoAction, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		e.logger.Error("read version failed",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return OutcomeNoAction, fmt.Errorf("%s read version for %s: %w", e.loop, todo.MovieID, err)
	}

	if e.pause.Paused() {
		return OutcomeNoAction, nil
	}
	magnets, err := e.javdb.Magnets(ctx, todo.MovieID)
	if err != nil {
		loopops.RecordUpstreamError(e.metrics, "javdb", appapi.IsPermanent(err))
		if appapi.IsAuthError(err) {
			return OutcomeNoAction, fmt.Errorf("%s read magnets %s: %w", e.loop, todo.MovieID, err)
		}
		e.logger.Error("read magnets failed",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"number", todo.Number,
			"error_code", appapi.Classify(err),
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return OutcomeNoAction, nil
	}
	e.metrics.RecordUpstream("javdb", "ok")

	selected, ok := selectMagnet(magnets)
	if !ok {
		e.logger.Log(ctx, loopops.ItemLogLevel(e.dryRun), "item waiting for magnet",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"number", todo.Number,
			"dry_run", e.dryRun,
		)
		return OutcomeWaitingForMagnet, nil
	}

	source := store.SourceJavDBMagnet
	infohash := selected.Hash
	var payload []byte
	if e.mteam != nil && !e.pause.Paused() {
		torrent, err := e.mteam.Resolve(ctx, todo.Number)
		if err != nil {
			e.logger.Log(ctx, loopops.ItemLogLevel(e.dryRun), "M-Team unavailable; falling back to JavDB magnet",
				"loop", e.loop,
				"movie_id", todo.MovieID,
				"number", todo.Number,
				"error_code", mteam.Classify(err),
				"error", err.Error(),
				"dry_run", e.dryRun,
			)
		} else {
			source = store.SourceMTeamTorrent
			infohash = torrent.Infohash
			payload = torrent.Bytes
		}
	}

	if _, err := e.store.GetVersion(ctx, infohash); err == nil {
		e.logger.Log(ctx, loopops.ItemLogLevel(e.dryRun), "infohash already recorded",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"number", todo.Number,
			"infohash", infohash,
			"dry_run", e.dryRun,
		)
		return OutcomeNoAction, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		e.logger.Error("read version by infohash failed",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"infohash", infohash,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return OutcomeNoAction, fmt.Errorf("%s read version %s: %w", e.loop, infohash, err)
	}

	if e.dryRun {
		e.logger.Info("dry-run would hand off item",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"number", todo.Number,
			"infohash", infohash,
			"source", source,
			"category", e.category,
			"dry_run", true,
		)
		return OutcomeHandedOff, nil
	}

	if _, _, err := e.store.CreateTaskIfAbsent(ctx, todo.MovieID, todo.Number, todo.SubscriptionID); err != nil {
		e.logger.Error("persist task failed",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return OutcomeNoAction, fmt.Errorf("%s persist task %s: %w", e.loop, todo.MovieID, err)
	}
	now := e.nowFn()
	version, err := e.store.CreateVersion(ctx, store.Version{
		Infohash:  infohash,
		MovieID:   todo.MovieID,
		Source:    source,
		Payload:   payload,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		e.logger.Error("persist pending version failed",
			"loop", e.loop,
			"movie_id", todo.MovieID,
			"infohash", infohash,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return OutcomeNoAction, fmt.Errorf("%s persist version %s: %w", e.loop, infohash, err)
	}
	e.logger.Debug("version persisted pending",
		"loop", e.loop,
		"movie_id", todo.MovieID,
		"number", todo.Number,
		"infohash", version.Infohash,
		"source", version.Source,
		"dry_run", e.dryRun,
	)

	handed, err := e.handoffVersion(ctx, version, todo.Number)
	if err != nil {
		return OutcomeNotHandedOff, fmt.Errorf("%s handoff %s: %w", e.loop, version.Infohash, err)
	}
	if !handed {
		return OutcomeNotHandedOff, nil
	}
	return OutcomeHandedOff, nil
}

// RetryDue retries pending versions owned by this loop whose backoff is due.
// It returns how many were handed off. maxHandoffs <= 0 means unlimited.
func (e *Enqueuer) RetryDue(ctx context.Context, maxHandoffs int) (int, error) {
	if e.pause.Paused() {
		return 0, nil
	}
	due, err := e.store.ListDuePendingVersions(ctx, e.nowFn())
	if err != nil {
		e.logger.Error("list due versions failed",
			"loop", e.loop,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return 0, fmt.Errorf("%s list due versions: %w", e.loop, err)
	}
	handedOff := 0
	for _, v := range due {
		if e.pause.Paused() {
			break
		}
		if maxHandoffs > 0 && handedOff >= maxHandoffs {
			break
		}
		task, err := e.store.GetTask(ctx, v.MovieID)
		if err != nil {
			e.logger.Error("read task for due version failed",
				"loop", e.loop,
				"movie_id", v.MovieID,
				"infohash", v.Infohash,
				"dry_run", e.dryRun,
				"error", err.Error(),
			)
			return handedOff, fmt.Errorf("%s due version task %s: %w", e.loop, v.MovieID, err)
		}
		if e.listRemovalPending {
			if task.SubscriptionID != nil {
				continue
			}
		} else if task.SubscriptionID == nil {
			continue
		}
		if v.Source == store.SourceJavDBMagnet {
			if e.pause.Paused() {
				break
			}
			magnets, err := e.javdb.Magnets(ctx, v.MovieID)
			if err != nil {
				loopops.RecordUpstreamError(e.metrics, "javdb", appapi.IsPermanent(err))
				if appapi.IsAuthError(err) {
					return handedOff, fmt.Errorf("%s retry magnets %s: %w", e.loop, v.MovieID, err)
				}
				e.logger.Error("re-read magnets for retry failed",
					"loop", e.loop,
					"movie_id", v.MovieID,
					"number", task.Number,
					"infohash", v.Infohash,
					"error_code", appapi.Classify(err),
					"dry_run", e.dryRun,
					"error", err.Error(),
				)
				continue
			}
			e.metrics.RecordUpstream("javdb", "ok")
			if !hasMagnetHash(magnets, v.Infohash) {
				reason := fmt.Sprintf("magnet %s no longer present upstream", v.Infohash)
				if e.dryRun {
					e.logger.Info("dry-run would mark version failed",
						"loop", e.loop,
						"movie_id", v.MovieID,
						"number", task.Number,
						"infohash", v.Infohash,
						"source", v.Source,
						"category", e.category,
						"attempt", v.Attempts+1,
						"error", reason,
						"dry_run", true,
					)
					continue
				}
				if err := e.markVersionFailed(ctx, v, task.Number, reason); err != nil {
					return handedOff, err
				}
				continue
			}
		}
		if e.dryRun {
			e.logger.Info("dry-run would retry handoff",
				"loop", e.loop,
				"movie_id", v.MovieID,
				"number", task.Number,
				"infohash", v.Infohash,
				"source", v.Source,
				"category", e.category,
				"attempt", v.Attempts+1,
				"dry_run", true,
			)
			handedOff++
			continue
		}
		handed, err := e.handoffVersion(ctx, v, task.Number)
		if err != nil {
			return handedOff, err
		}
		if handed {
			handedOff++
		}
	}
	return handedOff, nil
}

func (e *Enqueuer) handoffVersion(ctx context.Context, v store.Version, number string) (bool, error) {
	if e.pause.Paused() {
		return false, nil
	}
	alreadyExists, err := e.ensureAdded(ctx, v.Infohash, number, v.Source, v.Payload)
	if err != nil {
		loopops.RecordUpstreamError(e.metrics, "qbittorrent", qbittorrent.IsPermanent(err))
		if qbittorrent.IsLoginFailure(err) {
			// Login failure is a transient round-level skip: keep the version
			// pending with no backoff so the next round probes immediately.
			e.logger.Warn("qbittorrent login failed; skipping round",
				"loop", e.loop,
				"movie_id", v.MovieID,
				"number", number,
				"infohash", v.Infohash,
				"category", e.category,
				"dry_run", e.dryRun,
				"error", err.Error(),
			)
			return false, fmt.Errorf("%s qbittorrent login for %s: %w", e.loop, v.Infohash, err)
		}
		if rerr := e.recordAddFailure(ctx, v, number, err); rerr != nil {
			return false, rerr
		}
		return false, nil
	}
	if alreadyExists {
		e.logger.Info("infohash already in qbittorrent",
			"loop", e.loop,
			"movie_id", v.MovieID,
			"number", number,
			"infohash", v.Infohash,
			"dry_run", e.dryRun,
		)
	}

	if _, err := e.store.UpdateVersionHandedOff(ctx, v.Infohash, e.listRemovalPending); err != nil {
		e.logger.Error("mark version handed off failed",
			"loop", e.loop,
			"movie_id", v.MovieID,
			"infohash", v.Infohash,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return false, fmt.Errorf("%s mark handed off %s: %w", e.loop, v.Infohash, err)
	}
	e.metrics.IncHandoff(e.loop)
	e.logger.Debug("item handed off",
		"loop", e.loop,
		"movie_id", v.MovieID,
		"number", number,
		"infohash", v.Infohash,
		"source", v.Source,
		"category", e.category,
		"dry_run", e.dryRun,
	)
	return true, nil
}

func (e *Enqueuer) recordAddFailure(ctx context.Context, v store.Version, number string, err error) error {
	if qbittorrent.IsPermanent(err) {
		return e.markVersionFailed(ctx, v, number, err.Error())
	}
	attempt := v.Attempts + 1
	nextAttemptAt := e.nowFn().Add(loopops.Backoff(attempt))
	updated, uerr := e.store.RecordVersionTransientError(ctx, v.Infohash, err.Error(), nextAttemptAt)
	if uerr != nil {
		e.logger.Error("record version transient failure failed",
			"loop", e.loop,
			"movie_id", v.MovieID,
			"number", number,
			"infohash", v.Infohash,
			"dry_run", e.dryRun,
			"error", uerr.Error(),
		)
		return fmt.Errorf("record transient failure %s: %w", v.Infohash, uerr)
	}
	e.logger.Warn("version add failed, will retry",
		"loop", e.loop,
		"movie_id", v.MovieID,
		"number", number,
		"infohash", v.Infohash,
		"source", v.Source,
		"category", e.category,
		"attempt", updated.Attempts,
		"next_attempt_at", updated.NextAttemptAt,
		"dry_run", e.dryRun,
		"error", err.Error(),
	)
	return nil
}

func (e *Enqueuer) markVersionFailed(ctx context.Context, v store.Version, number, reason string) error {
	if _, err := e.store.UpdateVersionFailed(ctx, v.Infohash, reason); err != nil {
		e.logger.Error("mark version failed failed",
			"loop", e.loop,
			"movie_id", v.MovieID,
			"number", number,
			"infohash", v.Infohash,
			"dry_run", e.dryRun,
			"error", err.Error(),
		)
		return fmt.Errorf("mark version failed %s: %w", v.Infohash, err)
	}
	e.logger.Error("version failed permanently",
		"loop", e.loop,
		"movie_id", v.MovieID,
		"number", number,
		"infohash", v.Infohash,
		"source", v.Source,
		"category", e.category,
		"attempt", v.Attempts+1,
		"dry_run", e.dryRun,
		"error", reason,
	)
	return nil
}

func hasMagnetHash(magnets []appapi.Magnet, hash string) bool {
	for _, m := range magnets {
		if m.Hash == hash {
			return true
		}
	}
	return false
}

func (e *Enqueuer) ensureAdded(ctx context.Context, infohash, number, source string, payload []byte) (bool, error) {
	exists, err := e.qbt.HasTorrent(ctx, infohash)
	if err != nil {
		return false, err
	}
	e.metrics.RecordUpstream("qbittorrent", "ok")
	if exists {
		return true, nil
	}
	var already bool
	if source == store.SourceMTeamTorrent {
		already, err = e.qbt.AddTorrent(ctx, infohash, payload, e.category)
	} else {
		already, err = e.qbt.AddMagnet(ctx, appapi.MagnetLink(infohash, number), e.category)
	}
	if err != nil {
		return false, err
	}
	e.metrics.RecordUpstream("qbittorrent", "ok")
	return already, nil
}

func selectMagnet(magnets []appapi.Magnet) (pin.Candidate, bool) {
	candidates := make([]pin.Candidate, 0, len(magnets))
	for _, magnet := range magnets {
		candidates = append(candidates, pin.Candidate{
			Name:      magnet.Name,
			Hash:      magnet.Hash,
			Size:      magnet.SizeMiB,
			CNSub:     magnet.Cnsub,
			HD:        magnet.HD,
			CreatedAt: magnet.CreatedAt,
		})
	}
	return pin.Select(candidates)
}
