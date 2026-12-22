package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrations embed.FS

var migrateMu sync.Mutex

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("not found")

type Store struct {
	pool *pgxpool.Pool
}

// Open connects to Postgres within budget, retrying transient connection
// failures, then applies embedded migrations exactly once (forward only).
// Migration failures are returned immediately and are never retried.
func Open(ctx context.Context, dsn string, budget time.Duration) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database dsn: %w", err)
	}
	pool, err := connectWithRetry(ctx, cfg, budget)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, dsn); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{pool: pool}, nil
}

func connectWithRetry(ctx context.Context, cfg *pgxpool.Config, budget time.Duration) (*pgxpool.Pool, error) {
	deadline := time.Now().Add(budget)
	backoff := 100 * time.Millisecond
	var lastErr error
	for {
		pool, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
		if err == nil {
			pingCtx, cancel := context.WithDeadline(ctx, minTime(time.Now().Add(3*time.Second), deadline))
			err = pool.Ping(pingCtx)
			cancel()
			if err == nil {
				return pool, nil
			}
			pool.Close()
		}
		lastErr = err

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("postgres not reachable within %s: %w", budget, lastErr)
		}
		wait := backoff
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 2*time.Second {
			backoff = 2 * time.Second
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func migrate(ctx context.Context, dsn string) error {
	db, err := sqlOpen(dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	migrateMu.Lock()
	defer migrateMu.Unlock()

	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	goose.SetBaseFS(migrations)
	return goose.UpContext(ctx, db, "migrations")
}

// Close releases the connection pool.
func (s *Store) Close() {
	s.pool.Close()
}

// DSNSearchPath returns dsn with search_path set to schema, for per-test schemas.
func DSNSearchPath(dsn, schema string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return dsn + " search_path=" + schema, nil
}
