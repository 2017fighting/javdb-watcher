package subscribe_test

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
	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/storetest"
	"github.com/2017fighting/javdb-watcher/internal/subscribe"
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

func TestSubscriptionRoundDryRunZeroWritesIncludingFloorAndSkipAndInfoLogs(t *testing.T) {
	st, admin, schema := storetest.New(t)
	javdb := newFakeJavDB(t)
	qbt := newFakeQBT(t)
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

	hash1 := "1111111111111111111111111111111111111111"
	javdb.setActorPages("EvkJ", []map[string]string{
		{"id": "m-old", "number": "SUB-001", "release_date": "2026-12-21"},
		{"id": "m-skip", "number": "SUB-002", "release_date": "2026-12-22"},
		{"id": "m-good", "number": "SUB-003", "release_date": "2026-12-22"},
		{"id": "m-nomag", "number": "SUB-004", "release_date": "2026-12-22"},
	})
	javdb.setDetail("m-skip", map[string]any{
		"id":           "m-skip",
		"number":       "SUB-002",
		"title":        "Best Of Compilation",
		"release_date": "2026-12-22",
		"tags":         []map[string]any{{"id": "8", "name": "精選綜合"}},
	})
	javdb.setDetail("m-good", map[string]any{
		"id":           "m-good",
		"number":       "SUB-003",
		"title":        "Single Work",
		"release_date": "2026-12-22",
		"tags":         []map[string]any{{"id": "28", "name": "單體作品"}},
	})
	javdb.setDetail("m-nomag", map[string]any{
		"id":           "m-nomag",
		"number":       "SUB-004",
		"title":        "No Magnet Work",
		"release_date": "2026-12-22",
		"tags":         []map[string]any{{"id": "28", "name": "單體作品"}},
	})
	javdb.setMagnets("m-good", validMagnet(hash1, true, true, 2048, "2026-12-22"))

	var logBuf bytes.Buffer
	clock := fixedNow
	loop := subscribe.New(subscribe.Options{
		Subscriptions: []config.Subscription{{ActressActorID: "EvkJ", Note: "佳苗るか"}},
		Category:      "jav",
		MaxPerRound:   10,
		DryRun:        true,
		JavDB:         api,
		QBT:           qc,
		Store:         st,
		Metrics:       obs.New(),
		Logger:        newInfoJSONLogger(&logBuf),
		Now:           func() time.Time { return clock },
	})

	if err := loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}

	// Zero qBittorrent add requests.
	for _, r := range qbt.requests {
		if r.path == "/api/v2/torrents/add" {
			t.Fatalf("unexpected qbt add request in dry-run: %+v", r)
		}
	}

	// Zero business rows written to Postgres (including subscription floor_date & subscription_skip).
	for _, table := range []string{"subscription", "subscription_skip", "task", "version"} {
		if n := countTableRows(t, admin, schema, table); n != 0 {
			t.Errorf("table %s has %d rows after dry-run, want 0", table, n)
		}
	}

	// Per-item logs at info with dry_run=true, plus round summary.
	logs := parseJSONLogs(t, &logBuf)
	var sawOld, sawSkip, sawGood, sawNoMag, sawSummary bool
	for _, entry := range logs {
		if entry["level"] != "info" || entry["loop"] != "subscription" {
			continue
		}
		if entry["movie_id"] == "m-old" && entry["dry_run"] == true {
			sawOld = true
		}
		if entry["movie_id"] == "m-skip" && entry["dry_run"] == true &&
			entry["reason"] == store.SkipReasonCompilation {
			sawSkip = true
		}
		if entry["movie_id"] == "m-good" && entry["dry_run"] == true &&
			entry["infohash"] == hash1 && entry["source"] == store.SourceJavDBMagnet &&
			entry["category"] == "jav" {
			sawGood = true
		}
		if entry["movie_id"] == "m-nomag" && entry["dry_run"] == true {
			sawNoMag = true
		}
		if entry["seen"] == float64(4) && entry["handed_off"] == float64(1) &&
			entry["waiting_for_magnet"] == float64(1) && entry["skipped"] == float64(1) &&
			entry["dry_run"] == true {
			sawSummary = true
		}
	}
	if !sawOld {
		t.Errorf("missing info dry_run log for m-old; logs:\n%s", logBuf.String())
	}
	if !sawSkip {
		t.Errorf("missing info dry_run log for m-skip; logs:\n%s", logBuf.String())
	}
	if !sawGood {
		t.Errorf("missing info dry_run log for m-good; logs:\n%s", logBuf.String())
	}
	if !sawNoMag {
		t.Errorf("missing info dry_run log for m-nomag; logs:\n%s", logBuf.String())
	}
	if !sawSummary {
		t.Errorf("missing info summary log; logs:\n%s", logBuf.String())
	}
}

func TestSubscriptionRoundDryRunDoesNotDisableRemovedSubscription(t *testing.T) {
	st, _, _ := storetest.New(t)
	javdb := newFakeJavDB(t)
	qbt := newFakeQBT(t)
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

	floor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.UpsertSubscription(context.Background(), "OldActor", "removed from yaml", floor, true); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}

	var logBuf bytes.Buffer
	loop := subscribe.New(subscribe.Options{
		Subscriptions: nil,
		Category:      "jav",
		MaxPerRound:   10,
		DryRun:        true,
		JavDB:         api,
		QBT:           qc,
		Store:         st,
		Metrics:       obs.New(),
		Logger:        newInfoJSONLogger(&logBuf),
		Now:           func() time.Time { return fixedNow },
	})

	if err := loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}

	subs, err := st.ListSubscriptions(context.Background())
	if err != nil {
		t.Fatalf("ListSubscriptions: %v", err)
	}
	if len(subs) != 1 || !subs[0].Enabled {
		t.Fatalf("expected OldActor to remain enabled=true in dry-run, got %+v", subs)
	}
}
