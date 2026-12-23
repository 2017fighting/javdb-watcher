package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/2017fighting/javdb-watcher/internal/store"
)

// dsnSearchPath returns dsn with search_path set to schema, for per-test schemas.
func dsnSearchPath(dsn, schema string) (string, error) {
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

// BaseDSN returns the real Postgres DSN used by tests. Tests never fake the
// database; if no server is reachable they fail.
func BaseDSN() string {
	for _, key := range []string{"JW_TEST_DATABASE_URL", "TEST_DATABASE_URL", "DATABASE_URL"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return "postgres://postgres@127.0.0.1:5433/app?sslmode=disable"
}

func randomSchema() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "test_" + hex.EncodeToString(b)
}

func createSchema() (admin *pgxpool.Pool, schema, dsn string, cleanup func(), err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	base := BaseDSN()
	admin, err = pgxpool.New(ctx, base)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("parse test postgres dsn: %w", err)
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		return nil, "", "", nil, fmt.Errorf("real Postgres required at %s: %w (start one or set JW_TEST_DATABASE_URL)", base, err)
	}

	schema = randomSchema()
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA "%s"`, schema)); err != nil {
		admin.Close()
		return nil, "", "", nil, fmt.Errorf("create test schema: %w", err)
	}
	dsn, err = dsnSearchPath(base, schema)
	if err != nil {
		_, _ = admin.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, schema))
		admin.Close()
		return nil, "", "", nil, err
	}
	cleanup = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, schema))
		admin.Close()
	}
	return admin, schema, dsn, cleanup, nil
}

// NewSchemaRaw creates an isolated schema for TestMain-style callers.
func NewSchemaRaw() (cleanup func(), dsn string, err error) {
	_, _, dsn, cleanup, err = createSchema()
	return cleanup, dsn, err
}

// NewSchema creates an isolated schema in the real test Postgres, drops it on
// cleanup, and returns the admin pool and a DSN bound to that schema.
func NewSchema(t *testing.T) (admin *pgxpool.Pool, schema, dsn string) {
	t.Helper()
	var cleanup func()
	var err error
	admin, schema, dsn, cleanup, err = createSchema()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return admin, schema, dsn
}

// New returns a Store opened and migrated in an isolated real-Postgres schema.
func New(t *testing.T) (st *store.Store, admin *pgxpool.Pool, schema string) {
	t.Helper()
	admin, schema, dsn := NewSchema(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	return st, admin, schema
}
