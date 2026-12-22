package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const versionColumns = `infohash, movie_id, source, state, attempts, last_error,
	next_attempt_at, list_removal_pending, payload, created_at, updated_at`

func scanVersion(row pgx.Row) (Version, error) {
	var v Version
	err := row.Scan(
		&v.Infohash, &v.MovieID, &v.Source, &v.State, &v.Attempts, &v.LastError,
		&v.NextAttemptAt, &v.ListRemovalPending, &v.Payload, &v.CreatedAt, &v.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, ErrNotFound
	}
	return v, err
}

func (s *Store) CreateVersion(ctx context.Context, v Version) (Version, error) {
	if v.State == "" {
		v.State = StatePending
	}
	if !v.CreatedAt.IsZero() && v.UpdatedAt.IsZero() {
		v.UpdatedAt = v.CreatedAt
	}
	createdAt := nullableTime(v.CreatedAt)
	updatedAt := nullableTime(v.UpdatedAt)
	got, err := scanVersion(s.pool.QueryRow(ctx, `
		INSERT INTO version (infohash, movie_id, source, state, attempts, last_error,
			next_attempt_at, list_removal_pending, payload, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, COALESCE($10, now()), COALESCE($11, now()))
		RETURNING `+versionColumns,
		v.Infohash, v.MovieID, v.Source, v.State, v.Attempts, v.LastError,
		v.NextAttemptAt, v.ListRemovalPending, v.Payload, createdAt, updatedAt,
	))
	if err != nil {
		return Version{}, fmt.Errorf("insert version: %w", err)
	}
	return got, nil
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (s *Store) GetVersion(ctx context.Context, infohash string) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		SELECT `+versionColumns+` FROM version WHERE infohash = $1
	`, infohash))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Version{}, fmt.Errorf("get version: %w", err)
	}
	return v, err
}

func (s *Store) VersionByMovieID(ctx context.Context, movieID string) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		SELECT `+versionColumns+` FROM version
		WHERE movie_id = $1 ORDER BY created_at, infohash LIMIT 1
	`, movieID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Version{}, fmt.Errorf("get version by movie: %w", err)
	}
	return v, err
}

func (s *Store) ListDuePendingVersions(ctx context.Context, now time.Time) ([]Version, error) {
	return s.queryVersions(ctx, `
		SELECT `+versionColumns+` FROM version
		WHERE state = 'pending' AND (next_attempt_at IS NULL OR next_attempt_at <= $1)
		ORDER BY created_at, infohash
	`, now)
}

func (s *Store) ListVersionsPendingListRemoval(ctx context.Context) ([]Version, error) {
	return s.queryVersions(ctx, `
		SELECT `+versionColumns+` FROM version
		WHERE list_removal_pending
		ORDER BY created_at, infohash
	`)
}

// ListDueListRemovals returns handed-off list versions whose pending removal
// is due at now. A pending version never qualifies even if its flag was set
// by mistake: deletion always follows a successful handoff.
func (s *Store) ListDueListRemovals(ctx context.Context, now time.Time) ([]Version, error) {
	return s.queryVersions(ctx, `
		SELECT `+versionColumns+` FROM version
		WHERE list_removal_pending AND state = 'handed_off'
			AND (next_attempt_at IS NULL OR next_attempt_at <= $1)
		ORDER BY created_at, infohash
	`, now)
}

func (s *Store) queryVersions(ctx context.Context, query string, args ...any) ([]Version, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list versions: %w", err)
	}
	defer rows.Close()

	var versions []Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

// UpdateVersionHandedOff marks a version handed off. listRemovalPending is
// true only for want-list handoffs; subscription handoffs pass false so they
// never produce a list removal.
func (s *Store) UpdateVersionHandedOff(ctx context.Context, infohash string, listRemovalPending bool) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		UPDATE version
		SET state = 'handed_off', list_removal_pending = $2,
			next_attempt_at = NULL, updated_at = now()
		WHERE infohash = $1
		RETURNING `+versionColumns,
		infohash, listRemovalPending,
	))
	if errors.Is(err, ErrNotFound) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, fmt.Errorf("mark version handed off: %w", err)
	}
	return v, nil
}

func (s *Store) UpdateVersionFailed(ctx context.Context, infohash, lastError string) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		UPDATE version
		SET state = 'failed', last_error = $2, next_attempt_at = NULL, updated_at = now()
		WHERE infohash = $1
		RETURNING `+versionColumns,
		infohash, lastError,
	))
	if errors.Is(err, ErrNotFound) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, fmt.Errorf("mark version failed: %w", err)
	}
	return v, nil
}

func (s *Store) RecordVersionTransientError(ctx context.Context, infohash, lastError string, nextAttemptAt time.Time) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		UPDATE version
		SET attempts = attempts + 1, last_error = $2, next_attempt_at = $3, updated_at = now()
		WHERE infohash = $1 AND state = 'pending'
		RETURNING `+versionColumns,
		infohash, lastError, nextAttemptAt,
	))
	if errors.Is(err, ErrNotFound) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, fmt.Errorf("record transient error: %w", err)
	}
	return v, nil
}

func (s *Store) RecordListRemovalFailure(ctx context.Context, infohash, lastError string, nextAttemptAt time.Time) (Version, error) {
	v, err := scanVersion(s.pool.QueryRow(ctx, `
		UPDATE version
		SET attempts = attempts + 1, last_error = $2, next_attempt_at = $3, updated_at = now()
		WHERE infohash = $1 AND list_removal_pending AND state = 'handed_off'
		RETURNING `+versionColumns,
		infohash, lastError, nextAttemptAt,
	))
	if errors.Is(err, ErrNotFound) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, fmt.Errorf("record list removal failure: %w", err)
	}
	return v, nil
}

func (s *Store) ClearVersionListRemoval(ctx context.Context, infohash string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE version
		SET list_removal_pending = false, next_attempt_at = NULL, updated_at = now()
		WHERE infohash = $1
	`, infohash)
	if err != nil {
		return fmt.Errorf("clear list removal: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) PendingVersionStats(ctx context.Context) (count int, oldestCreatedAt *time.Time, err error) {
	var n int64
	err = s.pool.QueryRow(ctx, `
		SELECT count(*), min(created_at) FROM version WHERE state = 'pending'
	`).Scan(&n, &oldestCreatedAt)
	if err != nil {
		return 0, nil, fmt.Errorf("pending version stats: %w", err)
	}
	return int(n), oldestCreatedAt, nil
}

func (s *Store) CountListRemovalsPending(ctx context.Context) (int, error) {
	var n int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM version WHERE list_removal_pending
	`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count list removals pending: %w", err)
	}
	return int(n), nil
}
