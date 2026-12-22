package main

import (
	"bytes"
	"context"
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

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/pause"
)

type runtimeJavDB struct {
	mu        sync.Mutex
	srv       *httptest.Server
	requests  map[string]int
	listAuth  bool
	runtimeOK bool
}

func newRuntimeJavDB(t *testing.T) (*runtimeJavDB, *httptest.Server) {
	t.Helper()
	f := &runtimeJavDB{requests: map[string]int{}, listAuth: true}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f, f.srv
}

func (f *runtimeJavDB) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests[r.URL.Path]++
	listAuth := f.listAuth
	f.mu.Unlock()

	switch r.URL.Path {
	case "/api/v2/devices":
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"runtime-device","device_secret":"runtime-secret"}}`))
	case "/api/v1/lists/simple":
		page := r.URL.Query().Get("page")
		if page == "" || page == "1" {
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[{"id":"k4EVE4","name":"want","privacy":"open","is_default":false,"movies_count":0}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[]}}`))
	case "/api/v1/movies/tags":
		if listAuth {
			_, _ = w.Write([]byte(`{"success":0,"action":"JWTVerificationError","message":"token invalid","data":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"movies":[]}}`))
	default:
		http.NotFound(w, r)
	}
}

func (f *runtimeJavDB) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[path]
}

func (f *runtimeJavDB) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.requests {
		total += n
	}
	return total
}

func newRuntimeQBT(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var logins atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "runtime-session"})
			_, _ = w.Write([]byte("Ok."))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &logins
}

func runtimeEnvLookup(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
}

type manualTicker struct{ ch chan time.Time }

func (t *manualTicker) Chan() <-chan time.Time { return t.ch }
func (t *manualTicker) Stop()                  {}

type manualClock struct {
	mu      sync.Mutex
	tickers []*manualTicker
	created chan struct{}
}

func newManualClock() *manualClock { return &manualClock{created: make(chan struct{}, 2)} }

func (c *manualClock) NewTicker(time.Duration) loopTicker {
	t := &manualTicker{ch: make(chan time.Time, 1)}
	c.mu.Lock()
	c.tickers = append(c.tickers, t)
	c.mu.Unlock()
	select {
	case c.created <- struct{}{}:
	default:
	}
	return t
}

// Tick advances every loop ticker by one explicit tick.
func (c *manualClock) Tick() {
	c.mu.Lock()
	tickers := append([]*manualTicker(nil), c.tickers...)
	c.mu.Unlock()
	now := time.Now()
	for _, t := range tickers {
		select {
		case t.ch <- now:
		default:
		}
	}
}

func TestRuntimeTerminalPauseKeepsProcessAliveAndRestartResets(t *testing.T) {
	oldHost, oldOut, oldQBT := javdbHost, logOutput, qbtURLOverride
	t.Cleanup(func() {
		javdbHost = oldHost
		logOutput = oldOut
		qbtURLOverride = oldQBT
	})

	javdb, javdbSrv := newRuntimeJavDB(t)
	qbtSrv, loginCount := newRuntimeQBT(t)
	javdbHost = javdbSrv.URL
	qbtURLOverride = qbtSrv.URL
	var buf bytes.Buffer
	logOutput = &buf

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	config := fmt.Sprintf(`javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
loop:
  poll: 15m
  subscription: 0
http:
  metrics_listen: %q
`, addr)
	args := []string{"-config", writeConfig(t, config)}
	env := validEnv()

	a, code := startup(args, runtimeEnvLookup(env))
	if code != 0 {
		t.Fatalf("startup code = %d, want 0; output:\n%s", code, buf.String())
	}
	if a.paused == nil || a.paused.Paused() {
		t.Fatal("fresh startup is paused, want not paused")
	}
	if got := testutil.ToFloat64(a.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("fresh jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := loginCount.Load(); got != 1 {
		t.Fatalf("startup qbt logins = %d, want 1", got)
	}

	rt := newRuntimeApp(a)
	clock := newManualClock()
	rounds := make(chan string, 4)
	rt.clock = clock
	rt.onRoundDone = func(loop string) { rounds <- loop }
	if err := rt.start(); err != nil {
		a.store.Close()
		t.Fatalf("start runtime: %v", err)
	}
	stopped := false
	defer func() {
		if !stopped {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			rt.stop(ctx)
			cancel()
		}
	}()

	select {
	case <-a.paused.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("runtime token failure did not trigger terminal pause")
	}
	select {
	case loop := <-rounds:
		if loop != "poll" {
			t.Fatalf("first completed loop = %q, want poll", loop)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poll loop did not finish the failing round")
	}
	if rt.ctx.Err() != nil {
		t.Fatal("runtime context cancelled on terminal pause; process must stay up")
	}
	if got := testutil.ToFloat64(a.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Errorf("jw_paused{token_invalid} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(a.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(a.metrics.LoopLastSuccess.WithLabelValues("poll")); got != 0 {
		t.Errorf("poll last success = %v, want 0", got)
	}

	// /metrics keeps serving after the pause; the process does not exit.
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("metrics endpoint after pause: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		`jw_paused{reason="token_invalid"} 1`,
		`jw_paused{reason="list_gone"} 0`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}

	lines := parseLogLines(buf.String())
	errorLogs := 0
	for _, line := range lines {
		if line["level"] != "error" {
			continue
		}
		errorLogs++
		if line["reason"] != pause.ReasonTokenInvalid {
			t.Errorf("pause error log reason = %v, want %q", line["reason"], pause.ReasonTokenInvalid)
		}
	}
	if errorLogs != 1 {
		t.Errorf("error logs = %d, want exactly 1; logs=%v", errorLogs, lines)
	}

	requestsAtPause := javdb.total()
	select {
	case <-clock.created:
	case <-time.After(3 * time.Second):
		t.Fatal("poll loop did not register its ticker")
	}
	// Advance one explicit tick: the paused loop must still send nothing upstream.
	clock.Tick()
	select {
	case <-rt.pollLoopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("poll loop did not stop after terminal pause")
	}
	if got := javdb.total(); got != requestsAtPause {
		t.Errorf("javdb requests after pause = %d, want %d (no upstream requests)", got, requestsAtPause)
	}
	if got := testutil.ToFloat64(a.metrics.LoopIterations.WithLabelValues("poll", "error")); got != 1 {
		t.Errorf("poll error iterations after explicit tick = %v, want 1", got)
	}
	if got := testutil.ToFloat64(a.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 0 {
		t.Errorf("poll ok iterations after explicit tick = %v, want 0", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	rt.stop(ctx)
	cancel()
	stopped = true

	// Restart: fresh process state clears jw_paused and reruns token, list and
	// qbt startup self-checks.
	listsBefore := javdb.count("/api/v1/lists/simple")
	loginsBefore := loginCount.Load()
	buf.Reset()
	a2, code := startup(args, runtimeEnvLookup(env))
	if code != 0 {
		t.Fatalf("restart startup code = %d, want 0; output:\n%s", code, buf.String())
	}
	defer a2.store.Close()
	if got := testutil.ToFloat64(a2.metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 0 {
		t.Errorf("restart jw_paused{token_invalid} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(a2.metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("restart jw_paused{list_gone} = %v, want 0", got)
	}
	if a2.paused.Paused() {
		t.Fatal("restart inherited terminal pause state, want fresh self-check")
	}
	if got := javdb.count("/api/v1/lists/simple"); got <= listsBefore {
		t.Errorf("restart did not re-run list probe: requests = %d, before = %d", got, listsBefore)
	}
	if got := loginCount.Load(); got <= loginsBefore {
		t.Errorf("restart did not re-run qbt login: logins = %d, before = %d", got, loginsBefore)
	}
	restartLogs := parseLogLines(buf.String())
	var sawListCheck, sawQBT bool
	for _, line := range restartLogs {
		if line["level"] == "info" && line["list_id"] == "k4EVE4" &&
			line["list_count"] == float64(1) && line["dry_run"] == false {
			sawListCheck = true
		}
		if line["level"] == "info" && line["field"] == "qbt" && line["dry_run"] == false {
			sawQBT = true
		}
	}
	if !sawListCheck || !sawQBT {
		t.Errorf("restart self-check logs missing: list=%v qbt=%v logs=%v", sawListCheck, sawQBT, restartLogs)
	}
}
