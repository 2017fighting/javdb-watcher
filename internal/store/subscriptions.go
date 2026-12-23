package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const subscriptionColumns = `id, actress_actor_id, note, floor_date, enabled, created_at`

func scanSubscription(row pgx.Row) (Subscription, error) {
	var sub Subscription
	err := row.Scan(&sub.ID, &sub.ActressActorID, &sub.Note, &sub.FloorDate, &sub.Enabled, &sub.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	return sub, err
}

func dateParam(t time.Time) string {
	return t.Format("2006-01-02")
}

// UpsertSubscription inserts a subscription with floor_date, or updates only
// note and enabled for an existing actress_actor_id. floor_date never moves.
func (s *Store) UpsertSubscription(ctx context.Context, actressActorID, note string, floorDate time.Time, enabled bool) (Subscription, error) {
	sub, err := scanSubscription(s.pool.QueryRow(ctx, `
		INSERT INTO subscription (actress_actor_id, note, floor_date, enabled)
		VALUES ($1, $2, $3::date, $4)
		ON CONFLICT (actress_actor_id) DO UPDATE
		SET note = EXCLUDED.note, enabled = EXCLUDED.enabled
		RETURNING `+subscriptionColumns,
		actressActorID, note, dateParam(floorDate), enabled,
	))
	if err != nil {
		return Subscription{}, fmt.Errorf("upsert subscription: %w", err)
	}
	return sub, nil
}

func (s *Store) GetSubscriptionByActorID(ctx context.Context, actressActorID string) (Subscription, error) {
	sub, err := scanSubscription(s.pool.QueryRow(ctx, `
		SELECT `+subscriptionColumns+` FROM subscription WHERE actress_actor_id = $1
	`, actressActorID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Subscription{}, fmt.Errorf("get subscription: %w", err)
	}
	return sub, err
}

func (s *Store) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+subscriptionColumns+` FROM subscription ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}
	defer rows.Close()

	var subs []Subscription
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (s *Store) SetSubscriptionEnabled(ctx context.Context, id int64, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE subscription SET enabled = $2 WHERE id = $1`, id, enabled)
	if err != nil {
		return fmt.Errorf("set subscription enabled: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
