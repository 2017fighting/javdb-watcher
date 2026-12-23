package store

import (
	"context"
	"fmt"
	"time"
)

// InsertSkip records a subscription skip unless one already exists for
// (subscription_id, movie_id). It reports whether a new row was inserted.
func (s *Store) InsertSkip(ctx context.Context, subscriptionID int64, movieID, number, title string, releaseDate *time.Time, reason string) (bool, error) {
	var releaseParam any
	if releaseDate != nil {
		releaseParam = dateParam(*releaseDate)
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO subscription_skip (subscription_id, movie_id, number, title, release_date, reason)
		VALUES ($1, $2, $3, $4, $5::date, $6)
		ON CONFLICT (subscription_id, movie_id) DO NOTHING
	`, subscriptionID, movieID, number, title, releaseParam, reason)
	if err != nil {
		return false, fmt.Errorf("insert skip: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) ListSkips(ctx context.Context, subscriptionID int64) ([]SubscriptionSkip, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, subscription_id, movie_id, number, title, release_date, reason, skipped_at
		FROM subscription_skip
		WHERE subscription_id = $1
		ORDER BY skipped_at, id
	`, subscriptionID)
	if err != nil {
		return nil, fmt.Errorf("list skips: %w", err)
	}
	defer rows.Close()

	var skips []SubscriptionSkip
	for rows.Next() {
		var sk SubscriptionSkip
		if err := rows.Scan(
			&sk.ID, &sk.SubscriptionID, &sk.MovieID, &sk.Number, &sk.Title,
			&sk.ReleaseDate, &sk.Reason, &sk.SkippedAt,
		); err != nil {
			return nil, err
		}
		skips = append(skips, sk)
	}
	return skips, rows.Err()
}
