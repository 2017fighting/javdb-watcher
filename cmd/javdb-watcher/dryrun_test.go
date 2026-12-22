package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/storetest"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newDryRunJavDB(t *testing.T, today string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var removeCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/devices":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"dr-dev","device_secret":"dr-sec"}}`))
		case r.URL.Path == "/api/v1/lists/simple":
			page := r.URL.Query().Get("page")
			if page == "" || page == "1" {
				_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[{"id":"k4EVE4","name":"want","privacy":"open","is_default":false,"movies_count":1}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[]}}`))
		case r.URL.Path == "/api/v1/movies/tags":
			page := r.URL.Query().Get("page")
			if r.URL.Query().Get("filter_by") == "0:a:EvkJ" {
				if page == "" || page == "1" {
					fmt.Fprintf(w, `{"success":1,"action":null,"message":null,"data":{"movies":[{"id":"m-sub-skip","number":"SUB-001","release_date":%q},{"id":"m-sub-ok","number":"SUB-002","release_date":%q}]}}`, today, today)
					return
				}
				_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"movies":[]}}`))
				return
			}
			if page == "" || page == "1" {
				_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"movies":[{"id":"m-poll-1","number":"POLL-001"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"movies":[]}}`))
		case r.URL.Path == "/api/v2/tags":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"tags":[{"id":"8","name":"精選綜合"},{"id":"10","name":"4 小時以上作品"},{"id":"28","name":"單體作品"}]}}`))
		case r.URL.Path == "/api/v4/movies/m-sub-skip":
			fmt.Fprintf(w, `{"success":1,"action":null,"message":null,"data":{"movie":{"id":"m-sub-skip","number":"SUB-001","title":"Compilation","release_date":%q,"tags":[{"id":"8","name":"精選綜合"}]}}}`, today)
		case r.URL.Path == "/api/v4/movies/m-sub-ok":
			fmt.Fprintf(w, `{"success":1,"action":null,"message":null,"data":{"movie":{"id":"m-sub-ok","number":"SUB-002","title":"Single","release_date":%q,"tags":[{"id":"28","name":"單體作品"}]}}}`, today)
		case r.URL.Path == "/api/v1/movies/m-poll-1/magnets":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"magnets":[{"name":"POLL-001","hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":2048,"cnsub":true,"hd":true,"date":"2026-12-22"}]}}`))
		case r.URL.Path == "/api/v1/movies/m-sub-ok/magnets":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"magnets":[{"name":"SUB-002","hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":2048,"cnsub":true,"hd":true,"date":"2026-12-22"}]}}`))
		case strings.Contains(r.URL.Path, "/actions"):
			removeCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &removeCalls
}

func newDryRunQBT(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var addCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "dr-session"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			addCalls.Add(1)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/properties":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &addCalls
}

func scrapeMetrics(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	return string(body)
}

func shanghaiToday() string {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("Asia/Shanghai", 8*60*60)
	}
	return time.Now().In(loc).Format("2006-01-02")
}

func TestRuntimeDryRunFlagMetricsZeroWritesAndInfoLogs(t *testing.T) {
	oldHost, oldOut, oldQBT := javdbHost, logOutput, qbtURLOverride
	t.Cleanup(func() {
		javdbHost = oldHost
		logOutput = oldOut
		qbtURLOverride = oldQBT
	})

	admin, schema, dsn := storetest.NewSchema(t)
	javdbSrv, removeCalls := newDryRunJavDB(t, shanghaiToday())
	qbtSrv, addCalls := newDryRunQBT(t)
	javdbHost = javdbSrv.URL
	qbtURLOverride = qbtSrv.URL
	var logBuf lockedBuffer
	logOutput = &logBuf

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgYAML := fmt.Sprintf(`javdb:
  list_id: k4EVE4
subscriptions:
  - id: EvkJ
    note: 佳苗るか
qbt:
  url: http://qbittorrent.example:8082
loop:
  poll: 15m
  subscription: 15m
http:
  metrics_listen: %q
`, addr)
	args := []string{"--dry-run", "-config", writeConfig(t, cfgYAML)}
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": dsn,
	}

	a, code := startup(args, runtimeEnvLookup(env))
	if code != 0 {
		t.Fatalf("startup(--dry-run) code = %d, want 0; output:\n%s", code, logBuf.String())
	}
	rt := newRuntimeApp(a)
	rt.clock = newManualClock()
	rounds := make(chan string, 4)
	rt.onRoundDone = func(loop string) { rounds <- loop }
	if err := rt.start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Wait until both loops finish their first round.
	finished := map[string]bool{}
	timeout := time.After(5 * time.Second)
	for len(finished) < 2 {
		select {
		case loop := <-rounds:
			finished[loop] = true
		case <-timeout:
			t.Fatalf("loops did not finish first round (finished=%v); logs:\n%s", finished, logBuf.String())
		}
	}
	metricsText := scrapeMetrics(t, addr)

	if !strings.Contains(metricsText, "jw_dry_run 1\n") {
		t.Errorf("expected jw_dry_run 1 in /metrics, got:\n%s", metricsText)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt.stop(stopCtx)

	if got := addCalls.Load(); got != 0 {
		t.Errorf("qbt add calls = %d, want 0", got)
	}
	if got := removeCalls.Load(); got != 0 {
		t.Errorf("javdb remove calls = %d, want 0", got)
	}

	// After exit, zero business rows remain in real Postgres.
	for _, table := range []string{"subscription", "subscription_skip", "task", "version"} {
		var n int
		if err := admin.QueryRow(context.Background(), fmt.Sprintf(`SELECT count(*) FROM "%s".%s`, schema, table)).Scan(&n); err != nil {
			t.Fatalf("count %s.%s: %v", schema, table, err)
		}
		if n != 0 {
			t.Errorf("table %s has %d rows after --dry-run exit, want 0", table, n)
		}
	}

	// Verify per-item info logs with dry_run=true and round summaries.
	var sawPollItem, sawSubSkip, sawSubItem, sawPollSummary, sawSubSummary bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["level"] != "info" {
			continue
		}
		if entry["loop"] == "poll" && entry["movie_id"] == "m-poll-1" && entry["dry_run"] == true {
			sawPollItem = true
		}
		if entry["loop"] == "subscription" && entry["movie_id"] == "m-sub-skip" && entry["dry_run"] == true {
			sawSubSkip = true
		}
		if entry["loop"] == "subscription" && entry["movie_id"] == "m-sub-ok" && entry["dry_run"] == true {
			sawSubItem = true
		}
		if entry["loop"] == "poll" && entry["seen"] == float64(1) && entry["dry_run"] == true {
			sawPollSummary = true
		}
		if entry["loop"] == "subscription" && entry["seen"] == float64(2) && entry["dry_run"] == true {
			sawSubSummary = true
		}
	}
	if !sawPollItem || !sawSubSkip || !sawSubItem || !sawPollSummary || !sawSubSummary {
		t.Errorf("missing expected info dry_run logs (pollItem=%v subSkip=%v subItem=%v pollSummary=%v subSummary=%v);\nlogs:\n%s",
			sawPollItem, sawSubSkip, sawSubItem, sawPollSummary, sawSubSummary, logBuf.String())
	}
}

func TestRuntimeNonDryRunSetsMetricZero(t *testing.T) {
	oldHost, oldOut, oldQBT := javdbHost, logOutput, qbtURLOverride
	t.Cleanup(func() {
		javdbHost = oldHost
		logOutput = oldOut
		qbtURLOverride = oldQBT
	})

	_, _, dsn := storetest.NewSchema(t)
	javdbSrv, _ := newDryRunJavDB(t, shanghaiToday())
	qbtSrv, _ := newDryRunQBT(t)
	javdbHost = javdbSrv.URL
	qbtURLOverride = qbtSrv.URL
	var logBuf lockedBuffer
	logOutput = &logBuf

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgYAML := fmt.Sprintf(`javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
loop:
  poll: 0
  subscription: 0
http:
  metrics_listen: %q
`, addr)
	args := []string{"-config", writeConfig(t, cfgYAML)}
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": dsn,
	}

	a, code := startup(args, runtimeEnvLookup(env))
	if code != 0 {
		t.Fatalf("startup code = %d, want 0; output:\n%s", code, logBuf.String())
	}
	rt := newRuntimeApp(a)
	if err := rt.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rt.stop(stopCtx)
	}()

	metricsText := scrapeMetrics(t, addr)
	if !strings.Contains(metricsText, "jw_dry_run 0\n") {
		t.Errorf("expected jw_dry_run 0 in /metrics, got:\n%s", metricsText)
	}
}
