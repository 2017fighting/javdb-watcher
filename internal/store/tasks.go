package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(&t.MovieID, &t.Number, &t.SubscriptionID, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	return t, err
}

// CreateTaskIfAbsent inserts a task unless one with the same movie_id exists.
// It returns the stored task and whether this call created it.
func (s *Store) CreateTaskIfAbsent(ctx context.Context, movieID, number string, subscriptionID *int64) (Task, bool, error) {
	t, err := scanTask(s.pool.QueryRow(ctx, `
		INSERT INTO task (movie_id, number, subscription_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (movie_id) DO NOTHING
		RETURNING movie_id, number, subscription_id, created_at
	`, movieID, number, subscriptionID))
	if err == nil {
		return t, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Task{}, false, fmt.Errorf("insert task: %w", err)
	}
	t, err = s.GetTask(ctx, movieID)
	if err != nil {
		return Task{}, false, err
	}
	return t, false, nil
}

func (s *Store) GetTask(ctx context.Context, movieID string) (Task, error) {
	t, err := scanTask(s.pool.QueryRow(ctx, `
		SELECT movie_id, number, subscription_id, created_at
		FROM task WHERE movie_id = $1
	`, movieID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Task{}, fmt.Errorf("get task: %w", err)
	}
	return t, err
}

func (s *Store) ListTasks(ctx context.Context, subscriptionID *int64) ([]Task, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if subscriptionID == nil {
		rows, err = s.pool.Query(ctx, `
			SELECT movie_id, number, subscription_id, created_at
			FROM task ORDER BY created_at, movie_id
		`)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT movie_id, number, subscription_id, created_at
			FROM task WHERE subscription_id = $1 ORDER BY created_at, movie_id
		`, *subscriptionID)
	}
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}
