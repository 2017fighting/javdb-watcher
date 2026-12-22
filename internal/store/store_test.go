package store_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/storetest"
)

func TestFreshDatabaseHasSchemaConstraintsAndPartialIndexes(t *testing.T) {
	_, admin, schema := storetest.New(t)
	ctx := context.Background()

	var tables []string
	rows, err := admin.Query(ctx, `
		SELECT table_name FROM information_schema.tables
		WHERE table_schema = $1 AND table_type = 'BASE TABLE'
		ORDER BY table_name
	`, schema)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(tables, ",")
	for _, want := range []string{"subscription", "subscription_skip", "task", "version"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing table %q in %v", want, tables)
		}
	}

	// Check constraints and foreign keys.
	rows, err = admin.Query(ctx, `
		SELECT c.relname, con.conname, pg_get_constraintdef(con.oid)
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		WHERE con.connamespace = $1::regnamespace
	`, schema)
	if err != nil {
		t.Fatal(err)
	}
	type constraint struct{ table, name, def string }
	var constraints []constraint
	for rows.Next() {
		var c constraint
		if err := rows.Scan(&c.table, &c.name, &c.def); err != nil {
			t.Fatal(err)
		}
		c.def = strings.ReplaceAll(c.def, schema+".", "")
		constraints = append(constraints, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	hasConstraint := func(table, needle string) bool {
		for _, c := range constraints {
			if c.table == table && strings.Contains(c.def, needle) {
				return true
			}
		}
		return false
	}
	checks := []struct{ table, needle string }{
		{"version", "source"},
		{"version", "javdb_magnet"},
		{"version", "mteam_torrent"},
		{"version", "state"},
		{"version", "pending"},
		{"version", "handed_off"},
		{"version", "failed"},
		{"subscription_skip", "reason"},
		{"subscription_skip", "compilation"},
		{"subscription_skip", "long_form"},
		{"subscription", "UNIQUE (actress_actor_id)"},
		{"subscription_skip", "UNIQUE (subscription_id, movie_id)"},
		{"version", "REFERENCES task(movie_id)"},
		{"task", "REFERENCES subscription(id)"},
		{"subscription_skip", "REFERENCES subscription(id)"},
	}
	for _, c := range checks {
		if !hasConstraint(c.table, c.needle) {
			t.Errorf("missing constraint on %s containing %q; got %+v", c.table, c.needle, constraints)
		}
	}

	// Partial indexes.
	rows, err = admin.Query(ctx, `
		SELECT indexname, indexdef FROM pg_indexes
		WHERE schemaname = $1 AND tablename = 'version'
	`, schema)
	if err != nil {
		t.Fatal(err)
	}
	defs := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		defs[name] = def
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	foundPending, foundRemoval := false, false
	for _, def := range defs {
		if strings.Contains(def, "(state, next_attempt_at)") && strings.Contains(def, "WHERE (state = 'pending'") {
			foundPending = true
		}
		if strings.Contains(def, "(list_removal_pending)") && strings.Contains(def, "WHERE list_removal_pending") {
			foundRemoval = true
		}
	}
	if !foundPending {
		t.Errorf("missing partial pending index: %v", defs)
	}
	if !foundRemoval {
		t.Errorf("missing partial list_removal_pending index: %v", defs)
	}
}

func TestMigrationIsForwardOnlyAndIdempotent(t *testing.T) {
	_, _, dsn := storetest.NewSchema(t)
	ctx := context.Background()

	st1, err := store.Open(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := st1.UpsertSubscription(ctx, "Act1", "note", time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st1.CreateTaskIfAbsent(ctx, "movie1", "ABC-001", &sub.ID); err != nil {
		t.Fatal(err)
	}
	st1.Close()

	// Opening again runs goose Up only; existing rows survive.
	st2, err := store.Open(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer st2.Close()
	got, err := st2.GetTask(ctx, "movie1")
	if err != nil {
		t.Fatalf("data lost on re-open: %v", err)
	}
	if got.SubscriptionID == nil || *got.SubscriptionID != sub.ID {
		t.Fatalf("unexpected task after re-open: %+v", got)
	}
}

func TestRealPostgresStoreRoundTripAndUniqueness(t *testing.T) {
	st, _, _ := storetest.New(t)
	ctx := context.Background()

	sub, err := st.UpsertSubscription(ctx, "actor-1", "佳苗るか", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatal(err)
	}
	if sub.ID == 0 || sub.ActressActorID != "actor-1" || !sub.Enabled {
		t.Fatalf("bad inserted subscription: %+v", sub)
	}

	// Upsert updates note/enabled but never moves floor_date.
	sub2, err := st.UpsertSubscription(ctx, "actor-1", "新名字", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), false)
	if err != nil {
		t.Fatal(err)
	}
	if sub2.ID != sub.ID || sub2.Note != "新名字" || sub2.Enabled {
		t.Fatalf("upsert did not update note/enabled: %+v", sub2)
	}
	if got := sub2.FloorDate.Format("2006-01-02"); got != "2026-12-20" {
		t.Fatalf("floor_date moved to %s", got)
	}

	// Task is created once and preserved.
	task, created, err := st.CreateTaskIfAbsent(ctx, "movie-a", "ABC-123", &sub.ID)
	if err != nil || !created {
		t.Fatalf("create task: created=%v err=%v", created, err)
	}
	task2, created2, err := st.CreateTaskIfAbsent(ctx, "movie-a", "ZZZ-999", nil)
	if err != nil || created2 {
		t.Fatalf("second create: created=%v err=%v", created2, err)
	}
	if task2.Number != "ABC-123" || task2.SubscriptionID == nil || *task2.SubscriptionID != sub.ID {
		t.Fatalf("existing task changed: %+v vs %+v", task2, task)
	}

	// Version states and flags.
	payload := []byte("torrent-bytes")
	next := time.Now().Add(time.Minute)
	v, err := st.CreateVersion(ctx, store.Version{
		Infohash:      strings.Repeat("a", 40),
		MovieID:       "movie-a",
		Source:        store.SourceMTeamTorrent,
		NextAttemptAt: &next,
		Payload:       payload,
	})
	if err != nil {
		t.Fatalf("create version: %v", err)
	}
	if v.State != store.StatePending || v.Attempts != 0 || string(v.Payload) != "torrent-bytes" {
		t.Fatalf("bad version defaults: %+v", v)
	}

	v2, err := st.RecordVersionTransientError(ctx, v.Infohash, "timeout", time.Now().Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if v2.State != store.StatePending || v2.Attempts != 1 || v2.LastError != "timeout" || v2.NextAttemptAt == nil {
		t.Fatalf("bad transient update: %+v", v2)
	}
	if due, err := st.ListDuePendingVersions(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("future retry should not be due yet: due=%v err=%v", due, err)
	}
	if due, err := st.ListDuePendingVersions(ctx, time.Now().Add(3*time.Minute)); err != nil || len(due) != 1 {
		t.Fatalf("retry should be due later: due=%v err=%v", due, err)
	}

	v3, err := st.UpdateVersionHandedOff(ctx, v.Infohash, true)
	if err != nil {
		t.Fatal(err)
	}
	if v3.State != store.StateHandedOff || !v3.ListRemovalPending || v3.NextAttemptAt != nil {
		t.Fatalf("bad handed_off update: %+v", v3)
	}
	if pending, oldest, err := st.PendingVersionStats(ctx); err != nil || pending != 0 || oldest != nil {
		t.Fatalf("pending stats after handoff: n=%d oldest=%v err=%v", pending, oldest, err)
	}
	if n, err := st.CountListRemovalsPending(ctx); err != nil || n != 1 {
		t.Fatalf("removal pending count: n=%d err=%v", n, err)
	}
	if list, err := st.ListVersionsPendingListRemoval(ctx); err != nil || len(list) != 1 || list[0].MovieID != "movie-a" {
		t.Fatalf("pending removals: %v err=%v", list, err)
	}
	if err := st.ClearVersionListRemoval(ctx, v.Infohash); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountListRemovalsPending(ctx); err != nil || n != 0 {
		t.Fatalf("removal count after clear: n=%d err=%v", n, err)
	}

	// Failed terminal state rejects automatic retry.
	if _, err := st.RecordVersionTransientError(ctx, v.Infohash, "late", time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("handed_off version should not accept transient error, got %v", err)
	}
	v4, err := st.CreateVersion(ctx, store.Version{
		Infohash: strings.Repeat("b", 40),
		MovieID:  "movie-a",
		Source:   store.SourceJavDBMagnet,
	})
	if err != nil {
		t.Fatal(err)
	}
	failed, err := st.UpdateVersionFailed(ctx, v4.Infohash, "permanent")
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != store.StateFailed || failed.LastError != "permanent" || failed.NextAttemptAt != nil {
		t.Fatalf("bad failed update: %+v", failed)
	}

	// Check constraints are enforced by Postgres.
	for _, bad := range []store.Version{
		{Infohash: strings.Repeat("c", 40), MovieID: "movie-a", Source: "ed2k"},
		{Infohash: strings.Repeat("d", 40), MovieID: "movie-a", Source: store.SourceJavDBMagnet, State: "unknown"},
		{Infohash: strings.Repeat("e", 40), MovieID: "no-such-task", Source: store.SourceJavDBMagnet},
	} {
		if _, err := st.CreateVersion(ctx, bad); err == nil {
			t.Errorf("expected constraint violation for %+v", bad)
		}
	}

	// Skip uniqueness per (subscription, movie).
	rel := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	ok, err := st.InsertSkip(ctx, sub.ID, "movie-b", "DEF-456", "title", &rel, store.SkipReasonCompilation)
	if err != nil || !ok {
		t.Fatalf("insert skip: ok=%v err=%v", ok, err)
	}
	ok, err = st.InsertSkip(ctx, sub.ID, "movie-b", "DEF-456", "title", &rel, store.SkipReasonLongForm)
	if err != nil || ok {
		t.Fatalf("duplicate skip should be ignored: ok=%v err=%v", ok, err)
	}
	if _, err := st.InsertSkip(ctx, sub.ID, "movie-c", "GHI-789", "", nil, "bad_reason"); err == nil {
		t.Fatal("expected reason check constraint violation")
	}
	skips, err := st.ListSkips(ctx, sub.ID)
	if err != nil || len(skips) != 1 || skips[0].Reason != store.SkipReasonCompilation || skips[0].ReleaseDate == nil {
		t.Fatalf("bad skip list: %+v err=%v", skips, err)
	}
}

func TestConnectRetriesUntilPostgresRecovers(t *testing.T) {
	_, _, dsn := storetest.NewSchema(t)
	baseDSN := storetest.BaseDSN()

	proxyAddr, release, rejected := startDelayedProxy(t, postgresHostPort(t, baseDSN))
	defer release()

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse schema dsn: %v", err)
	}
	u.Host = proxyAddr
	proxyDSN := u.String()

	done := make(chan error, 1)
	go func() {
		st, err := store.Open(context.Background(), proxyDSN, 5*time.Second)
		if err == nil {
			st.Close()
		}
		done <- err
	}()

	select {
	case <-rejected:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("Open never attempted to connect before Postgres became available")
	}
	release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Open did not recover after Postgres became available: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Open hung after Postgres became available")
	}
}

func postgresHostPort(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse base dsn: %v", err)
	}
	return net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port)))
}

func startDelayedProxy(t *testing.T, target string) (addr string, release func(), rejected <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var ready atomic.Bool
	release = func() { ready.Store(true) }
	rejectedCh := make(chan struct{}, 1)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !ready.Load() {
				select {
				case rejectedCh <- struct{}{}:
				default:
				}
				_ = conn.Close()
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}(conn)
		}
	}()
	return ln.Addr().String(), release, rejectedCh
}

func TestConnectBudgetExhausted(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	_, err := store.Open(ctx, "postgres://postgres@127.0.0.1:1/app?sslmode=disable&connect_timeout=1", 300*time.Millisecond)
	if err == nil {
		t.Fatal("expected connect failure")
	}
	elapsed := time.Since(start)
	if elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("bounded retry elapsed %s, want ~300ms", elapsed)
	}
}
