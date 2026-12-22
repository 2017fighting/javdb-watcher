// Package enqueue owns the shared source-selection, persistence and qBittorrent
// handoff path used by both the want-list poll loop and the subscription loop.
package enqueue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pin"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

// Outcome is what one enqueue attempt did with a candidate work.
type Outcome int

const (
	OutcomeHandedOff Outcome = iota
	OutcomeWaitingForMagnet
	OutcomeSkipped
)

// JavDB is the upstream surface needed to source a candidate.
type JavDB interface {
	Magnets(ctx context.Context, movieID string) ([]appapi.Magnet, error)
}

// MTeam is the optional private-tracker surface needed to source a candidate.
type MTeam interface {
	Resolve(ctx context.Context, number string) (mteam.Torrent, error)
}

// QBT is the qBittorrent surface needed to add a version.
type QBT interface {
	HasTorrent(ctx context.Context, infohash string) (bool, error)
	AddMagnet(ctx context.Context, magnetURL, category string) (alreadyExists bool, err error)
	AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (alreadyExists bool, err error)
}

// Store is the persistence surface needed to enqueue a candidate.
type Store interface {
	VersionByMovieID(ctx context.Context, movieID string) (store.Version, error)
	GetVersion(ctx context.Context, infohash string) (store.Version, error)
	CreateTaskIfAbsent(ctx context.Context, movieID, number string, subscriptionID *int64) (store.Task, bool, error)
	CreateVersion(ctx context.Context, v store.Version) (store.Version, error)
	UpdateVersionHandedOff(ctx context.Context, infohash string, listRemovalPending bool) (store.Version, error)
}

// Candidate is one work entering the shared source/persist/add path.
type Candidate struct {
	MovieID        string
	Number         string
	SubscriptionID *int64
}

// Options are the constructor inputs shared by production and test assembly.
type Options struct {
	Loop               string
	ListRemovalPending bool
	Category           string
	JavDB              JavDB
	MTeam              MTeam
	QBT                QBT
	Store              Store
	Metrics            *obs.Metrics
	Logger             *slog.Logger
}

// Enqueuer resolves one source, persists pending before adding, marks handed
// off on success, and records upstream metrics.
type Enqueuer struct {
	loop               string
	listRemovalPending bool
	category           string
	javdb              JavDB
	mteam              MTeam
	qbt                QBT
	store              Store
	metrics            *obs.Metrics
	logger             *slog.Logger
}

// New constructs an Enqueuer.
func New(opts Options) *Enqueuer {
	e := &Enqueuer{
		loop:               opts.Loop,
		listRemovalPending: opts.ListRemovalPending,
		category:           opts.Category,
		javdb:              opts.JavDB,
		mteam:              opts.MTeam,
		qbt:                opts.QBT,
		store:              opts.Store,
		metrics:            opts.Metrics,
		logger:             opts.Logger,
	}
	if e.metrics == nil {
		e.metrics = obs.New()
	}
	if e.logger == nil {
		e.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return e
}

// Enqueue runs the shared path for one candidate work.
func (e *Enqueuer) Enqueue(ctx context.Context, c Candidate) (Outcome, error) {
	if _, err := e.store.VersionByMovieID(ctx, c.MovieID); err == nil {
		e.logger.Debug(e.loop+" item already has a version",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
		)
		return OutcomeSkipped, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		e.logger.Error(e.loop+" read version failed", "loop", e.loop, "movie_id", c.MovieID, "error", err.Error())
		return OutcomeSkipped, fmt.Errorf("%s read version for %s: %w", e.loop, c.MovieID, err)
	}

	magnets, err := e.javdb.Magnets(ctx, c.MovieID)
	if err != nil {
		e.recordUpstreamError("javdb", err, appapi.IsPermanent(err))
		e.logger.Error(e.loop+" read magnets failed",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
			"error_code", appapi.Classify(err),
			"error", err.Error(),
		)
		return OutcomeSkipped, fmt.Errorf("%s read magnets %s: %w", e.loop, c.MovieID, err)
	}
	e.metrics.RecordUpstream("javdb", "ok")

	selected, ok := selectMagnet(magnets)
	if !ok {
		e.logger.Debug(e.loop+" item waiting for magnet",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
		)
		return OutcomeWaitingForMagnet, nil
	}

	source := store.SourceJavDBMagnet
	infohash := selected.Hash
	var payload []byte
	if e.mteam != nil {
		torrent, err := e.mteam.Resolve(ctx, c.Number)
		if err != nil {
			e.logger.Debug(e.loop+" M-Team unavailable; falling back to JavDB magnet",
				"loop", e.loop,
				"movie_id", c.MovieID,
				"number", c.Number,
				"error_code", mteam.Classify(err),
				"error", err.Error(),
			)
		} else {
			source = store.SourceMTeamTorrent
			infohash = torrent.Infohash
			payload = torrent.Bytes
		}
	}

	if _, err := e.store.GetVersion(ctx, infohash); err == nil {
		e.logger.Debug(e.loop+" infohash already recorded",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
			"infohash", infohash,
		)
		return OutcomeSkipped, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		e.logger.Error(e.loop+" read version by infohash failed",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"infohash", infohash,
			"error", err.Error(),
		)
		return OutcomeSkipped, fmt.Errorf("%s read version %s: %w", e.loop, infohash, err)
	}

	if _, _, err := e.store.CreateTaskIfAbsent(ctx, c.MovieID, c.Number, c.SubscriptionID); err != nil {
		e.logger.Error(e.loop+" persist task failed", "loop", e.loop, "movie_id", c.MovieID, "error", err.Error())
		return OutcomeSkipped, fmt.Errorf("%s persist task %s: %w", e.loop, c.MovieID, err)
	}
	version, err := e.store.CreateVersion(ctx, store.Version{
		Infohash: infohash,
		MovieID:  c.MovieID,
		Source:   source,
		Payload:  payload,
	})
	if err != nil {
		e.logger.Error(e.loop+" persist pending version failed",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"infohash", infohash,
			"error", err.Error(),
		)
		return OutcomeSkipped, fmt.Errorf("%s persist version %s: %w", e.loop, infohash, err)
	}
	e.logger.Debug(e.loop+" version persisted pending",
		"loop", e.loop,
		"movie_id", c.MovieID,
		"number", c.Number,
		"infohash", version.Infohash,
		"source", version.Source,
	)

	alreadyExists, err := e.ensureAdded(ctx, infohash, c.Number, source, payload)
	if err != nil {
		e.recordUpstreamError("qbittorrent", err, qbittorrent.IsPermanent(err))
		e.logger.Error(e.loop+" add to qbittorrent failed",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
			"infohash", infohash,
			"category", e.category,
			"error", err.Error(),
		)
		return OutcomeSkipped, fmt.Errorf("%s add %s: %w", e.loop, infohash, err)
	}
	if alreadyExists {
		e.logger.Info(e.loop+" infohash already in qbittorrent",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"number", c.Number,
			"infohash", infohash,
		)
	}

	if _, err := e.store.UpdateVersionHandedOff(ctx, version.Infohash, e.listRemovalPending); err != nil {
		e.logger.Error(e.loop+" mark version handed off failed",
			"loop", e.loop,
			"movie_id", c.MovieID,
			"infohash", version.Infohash,
			"error", err.Error(),
		)
		return OutcomeSkipped, fmt.Errorf("%s mark handed off %s: %w", e.loop, version.Infohash, err)
	}
	e.metrics.IncHandoff(e.loop)
	e.logger.Debug(e.loop+" item handed off",
		"loop", e.loop,
		"movie_id", c.MovieID,
		"number", c.Number,
		"infohash", version.Infohash,
		"source", version.Source,
		"category", e.category,
	)
	return OutcomeHandedOff, nil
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

func (e *Enqueuer) recordUpstreamError(upstream string, err error, permanent bool) {
	if permanent {
		e.metrics.RecordUpstream(upstream, "permanent")
		return
	}
	e.metrics.RecordUpstream(upstream, "transient")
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
