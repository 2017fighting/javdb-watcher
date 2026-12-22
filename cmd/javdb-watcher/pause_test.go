package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	case "/api/v2/tags":
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"tags":[]}}`))
	default:
		http.NotFound(w, r)
	}
}

func (f *runtimeJavDB) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[path]
}

func (f *runtimeJavDB) setListAuth(allow bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAuth = allow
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

func TestRuntimeTerminalPauseKeepsProcessAliveAndRestartResets(t *testing.T) {
	javdb, javdbSrv := newRuntimeJavDB(t)
	qbtSrv, loginCount := newRuntimeQBT(t)

	config := `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
loop:
  poll: 15m
  subscription: 0
http:
  metrics_listen: "127.0.0.1:0"
`
	path := writeConfig(t, editConfig(t, config, map[string]map[string]string{
		"qbt": {"url": qbtSrv.URL},
	}))
	args := []string{"-config", path}
	env := validEnv()
	env["JW_JAVDB_HOST"] = javdbSrv.URL

	p := startBinary(t, args, env)
	addr := waitForStarted(t, p)
	if got := loginCount.Load(); got != 1 {
		t.Fatalf("startup qbt logins = %d, want 1", got)
	}

	metricsText := waitForMetrics(t, addr, "terminal token pause", func(body string) bool {
		return strings.Contains(body, `jw_paused{reason="token_invalid"} 1`) &&
			strings.Contains(body, `jw_loop_iterations_total{loop="poll",result="error"} 1`)
	})
	if !p.alive() {
		t.Fatalf("process exited on terminal pause, want it to stay up; output:\n%s", p.out.String())
	}
	for _, want := range []string{
		`jw_paused{reason="token_invalid"} 1`,
		`jw_paused{reason="list_gone"} 0`,
		`jw_loop_last_success_timestamp_seconds{loop="poll"} 0`,
	} {
		if !strings.Contains(metricsText, want) {
			t.Errorf("metrics missing %q:\n%s", want, metricsText)
		}
	}

	// /metrics keeps serving after the pause; the process does not exit.
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("metrics endpoint after pause: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", resp.StatusCode)
	}

	var lines []map[string]any
	waitFor(t, 3*time.Second, "pause error log", func() bool {
		lines = parseLogLines(p.out.String())
		for _, line := range lines {
			if line["level"] == "error" {
				return true
			}
		}
		return false
	})
	lines = parseLogLines(p.out.String())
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
	metricsAfterPause := scrapeMetrics(t, addr)
	if !strings.Contains(metricsAfterPause, `jw_paused{reason="token_invalid"} 1`) {
		t.Errorf("jw_paused{token_invalid} no longer 1 after pause:\n%s", metricsAfterPause)
	}
	if !strings.Contains(metricsAfterPause, `jw_loop_iterations_total{loop="poll",result="ok"} 0`) {
		t.Errorf("poll ok iterations changed after pause:\n%s", metricsAfterPause)
	}
	if got := javdb.total(); got != requestsAtPause {
		t.Errorf("javdb requests after pause = %d, want %d (no upstream requests)", got, requestsAtPause)
	}

	p.stop()

	// Restart: fresh process state clears jw_paused and reruns token, list and
	// qbt startup self-checks.
	listsBefore := javdb.count("/api/v1/lists/simple")
	loginsBefore := loginCount.Load()
	javdb.setListAuth(false)
	p2 := startBinary(t, args, env)
	addr2 := waitForStarted(t, p2)
	restartMetrics := waitForMetrics(t, addr2, "fresh restart metrics", func(body string) bool {
		return strings.Contains(body, `jw_paused{reason="token_invalid"} 0`) &&
			strings.Contains(body, `jw_paused{reason="list_gone"} 0`)
	})
	if strings.Contains(restartMetrics, `jw_paused{reason="token_invalid"} 1`) ||
		strings.Contains(restartMetrics, `jw_paused{reason="list_gone"} 1`) {
		t.Errorf("restart inherited terminal pause state, want fresh self-check:\n%s", restartMetrics)
	}
	if got := javdb.count("/api/v1/lists/simple"); got <= listsBefore {
		t.Errorf("restart did not re-run list probe: requests = %d, before = %d", got, listsBefore)
	}
	if got := loginCount.Load(); got <= loginsBefore {
		t.Errorf("restart did not re-run qbt login: logins = %d, before = %d", got, loginsBefore)
	}
	restartLogs := parseLogLines(p2.out.String())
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
	p2.stop()
}
