package poll_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/storetest"
)

func newInfoJSONLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.LevelKey {
				if level, ok := attr.Value.Any().(slog.Level); ok {
					attr.Value = slog.StringValue(strings.ToLower(level.String()))
				}
			}
			return attr
		},
	}))
}

func parseJSONLogs(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("parse log line %q: %v", line, err)
		}
		out = append(out, obj)
	}
	return out
}

func countTableRows(t *testing.T, admin *pgxpool.Pool, schema, table string) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(context.Background(), fmt.Sprintf(`SELECT count(*) FROM "%s".%s`, schema, table)).Scan(&n); err != nil {
		t.Fatalf("count %s.%s: %v", schema, table, err)
	}
	return n
}

func TestPollRoundDryRunZeroWritesAndInfoLogs(t *testing.T) {
	st, admin, schema := storetest.New(t)
	javdb := newFakeJavDB(t)
	qbt := newFakeQBT(t, "admin", "qbt-pass")
	api := &appapi.Client{
		Host:     javdb.srv.URL,
		Token:    testToken,
		Identity: appapi.DefaultIdentity(),
		Devices:  appapi.NewDeviceManager(),
		HTTP:     javdb.srv.Client(),
	}
	qc := qbittorrent.NewClient(qbt.srv.URL, "admin", "qbt-pass", qbt.srv.Client())
	if err := qc.Login(context.Background()); err != nil {
		t.Fatalf("qbt login: %v", err)
	}

	hash1 := "0123456789abcdef0123456789abcdef01234567"
	javdb.setItems([]map[string]string{
		{"id": "m-has-mag", "number": "ABCD-001"},
		{"id": "m-no-mag", "number": "ABCD-002"},
	})
	javdb.setMagnets("m-has-mag", validMagnet(hash1, true, true, 2048, "2026-12-22"))

	var logBuf bytes.Buffer
	metrics := obs.New()
	clock := fixedNow
	loop := poll.New(poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: 10,
		DryRun:      true,
		JavDB:       api,
		QBT:         qc,
		Store:       st,
		Metrics:     metrics,
		Logger:      newInfoJSONLogger(&logBuf),
		Now:         func() time.Time { return clock },
	})

	if err := loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}

	// Upstream reads still happened.
	var listReads, magnetReads, removeCalls int
	for _, r := range javdb.requests {
		switch {
		case r.path == "/api/v1/movies/tags":
			listReads++
		case strings.HasSuffix(r.path, "/magnets"):
			magnetReads++
		case strings.Contains(r.path, "/actions"):
			removeCalls++
		}
	}
	if listReads == 0 || magnetReads != 2 {
		t.Fatalf("expected upstream reads (list=%d, magnets=%d), want list>0 and magnets=2", listReads, magnetReads)
	}
	if removeCalls != 0 {
		t.Fatalf("removeCalls = %d, want 0", removeCalls)
	}

	// Zero qBittorrent add requests.
	for _, r := range qbt.requests {
		if r.path == "/api/v2/torrents/add" {
			t.Fatalf("unexpected qbt add request in dry-run: %+v", r)
		}
	}

	// Zero business rows written to Postgres.
	for _, table := range []string{"task", "version", "subscription", "subscription_skip"} {
		if n := countTableRows(t, admin, schema, table); n != 0 {
			t.Errorf("table %s has %d rows after dry-run, want 0", table, n)
		}
	}

	// Per-item logs promoted to info with dry_run=true, plus round summary.
	logs := parseJSONLogs(t, &logBuf)
	var sawHandoff, sawWaiting, sawSummary bool
	for _, entry := range logs {
		if entry["level"] != "info" {
			continue
		}
		if entry["loop"] != "poll" {
			continue
		}
		if entry["movie_id"] == "m-has-mag" && entry["dry_run"] == true &&
			entry["number"] == "ABCD-001" && entry["infohash"] == hash1 &&
			entry["source"] == store.SourceJavDBMagnet && entry["category"] == "jav" {
			sawHandoff = true
		}
		if entry["movie_id"] == "m-no-mag" && entry["dry_run"] == true &&
			entry["number"] == "ABCD-002" {
			sawWaiting = true
		}
		if entry["seen"] == float64(2) && entry["handed_off"] == float64(1) &&
			entry["waiting_for_magnet"] == float64(1) && entry["dry_run"] == true {
			sawSummary = true
		}
	}
	if !sawHandoff {
		t.Errorf("missing info dry_run log for m-has-mag; logs:\n%s", logBuf.String())
	}
	if !sawWaiting {
		t.Errorf("missing info dry_run log for m-no-mag; logs:\n%s", logBuf.String())
	}
	if !sawSummary {
		t.Errorf("missing info summary log; logs:\n%s", logBuf.String())
	}
}

func TestPollRoundDryRunDoesNotMutateExistingRemovalsOrRetries(t *testing.T) {
	st, _, _ := storetest.New(t)
	javdb := newFakeJavDB(t)
	qbt := newFakeQBT(t, "admin", "qbt-pass")
	api := &appapi.Client{
		Host:     javdb.srv.URL,
		Token:    testToken,
		Identity: appapi.DefaultIdentity(),
		Devices:  appapi.NewDeviceManager(),
		HTTP:     javdb.srv.Client(),
	}
	qc := qbittorrent.NewClient(qbt.srv.URL, "admin", "qbt-pass", qbt.srv.Client())
	if err := qc.Login(context.Background()); err != nil {
		t.Fatalf("qbt login: %v", err)
	}

	remHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	retryHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	seedVersion(t, st, "m-rem", "REM-001", remHash, store.StateHandedOff)
	if _, err := st.UpdateVersionHandedOff(context.Background(), remHash, true); err != nil {
		t.Fatalf("set list_removal_pending: %v", err)
	}
	seedVersion(t, st, "m-retry", "RET-001", retryHash, store.StatePending)
	javdb.setItems(nil)
	javdb.setMagnets("m-retry", validMagnet(retryHash, true, true, 1024, "2026-12-22"))

	var logBuf bytes.Buffer
	clock := fixedNow.Add(time.Hour)
	loop := poll.New(poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: 10,
		DryRun:      true,
		JavDB:       api,
		QBT:         qc,
		Store:       st,
		Metrics:     obs.New(),
		Logger:      newInfoJSONLogger(&logBuf),
		Now:         func() time.Time { return clock },
	})

	if err := loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}

	for _, r := range javdb.requests {
		if strings.Contains(r.path, "/actions") {
			t.Fatalf("unexpected JavDB remove call in dry-run: %+v", r)
		}
	}
	for _, r := range qbt.requests {
		if r.path == "/api/v2/torrents/add" {
			t.Fatalf("unexpected qbt add call in dry-run: %+v", r)
		}
	}

	remV, err := st.GetVersion(context.Background(), remHash)
	if err != nil {
		t.Fatalf("GetVersion remHash: %v", err)
	}
	if !remV.ListRemovalPending {
		t.Errorf("m-rem list_removal_pending = false, want true (unchanged)")
	}
	retryV, err := st.GetVersion(context.Background(), retryHash)
	if err != nil {
		t.Fatalf("GetVersion retryHash: %v", err)
	}
	if retryV.State != store.StatePending || retryV.Attempts != 0 {
		t.Errorf("m-retry state=%s attempts=%d, want pending/0 (unchanged)", retryV.State, retryV.Attempts)
	}

	logs := parseJSONLogs(t, &logBuf)
	var sawRem, sawRetry bool
	for _, entry := range logs {
		if entry["level"] != "info" || entry["dry_run"] != true {
			continue
		}
		if entry["movie_id"] == "m-rem" && entry["infohash"] == remHash {
			sawRem = true
		}
		if entry["movie_id"] == "m-retry" && entry["infohash"] == retryHash {
			sawRetry = true
		}
	}
	if !sawRem {
		t.Errorf("missing dry_run info log for pending list removal; logs:\n%s", logBuf.String())
	}
	if !sawRetry {
		t.Errorf("missing dry_run info log for pending retry; logs:\n%s", logBuf.String())
	}
}
