package poll_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/storetest"
)

const testToken = "test-token"

var fixedNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

type recorded struct {
	method string
	path   string
	query  string
	body   string
	header http.Header
	form   url.Values
}

type fakeJavDB struct {
	mu       sync.Mutex
	srv      *httptest.Server
	items    map[int][]map[string]string
	magnets  map[string][]map[string]any
	requests []recorded
}

func newFakeJavDB(t *testing.T) *fakeJavDB {
	t.Helper()
	f := &fakeJavDB{
		items:   map[int][]map[string]string{},
		magnets: map[string][]map[string]any{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJavDB) setItems(pages ...[]map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = map[int][]map[string]string{}
	for i, page := range pages {
		f.items[i+1] = page
	}
}

func (f *fakeJavDB) setMagnets(movieID string, rows ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.magnets[movieID] = rows
}

func (f *fakeJavDB) record(r *http.Request) recorded {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.RawQuery,
		body:   string(body),
		header: r.Header.Clone(),
	}
	if form, err := url.ParseQuery(string(body)); err == nil {
		rec.form = form
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	f.mu.Unlock()
	return rec
}

func (f *fakeJavDB) handle(w http.ResponseWriter, r *http.Request) {
	rec := f.record(r)
	switch {
	case r.URL.Path == "/api/v2/devices":
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"fake-device","device_secret":"fake-secret"}}`))
	case r.URL.Path == "/api/v1/movies/tags":
		q := rec.form
		if rec.query != "" {
			q, _ = url.ParseQuery(rec.query)
		}
		if q.Get("filter_by") != "0:l:k4EVE4" {
			http.Error(w, "unexpected filter_by", http.StatusBadRequest)
			return
		}
		var page int
		_, _ = fmt.Sscanf(q.Get("page"), "%d", &page)
		f.mu.Lock()
		items := append([]map[string]string(nil), f.items[page]...)
		f.mu.Unlock()
		movies := make([]map[string]string, 0, len(items))
		for _, item := range items {
			movies = append(movies, item)
		}
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"movies": movies}})
	case strings.HasPrefix(r.URL.Path, "/api/v1/movies/") && strings.HasSuffix(r.URL.Path, "/magnets"):
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		movieID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/movies/"), "/magnets")
		f.mu.Lock()
		rows := append([]map[string]any(nil), f.magnets[movieID]...)
		f.mu.Unlock()
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"magnets": rows}})
	default:
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type fakeQBT struct {
	mu          sync.Mutex
	srv         *httptest.Server
	username    string
	password    string
	loginFail   bool
	existing    map[string]bool
	addResponse string
	requests    []recorded
	onAdd       func(form url.Values)
}

func newFakeQBT(t *testing.T, username, password string) *fakeQBT {
	t.Helper()
	f := &fakeQBT{
		username:    username,
		password:    password,
		existing:    map[string]bool{},
		addResponse: "Ok.",
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeQBT) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body), header: r.Header.Clone()}
	rec.form, _ = url.ParseQuery(string(body))
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	loginFail := f.loginFail
	existing := map[string]bool{}
	for k, v := range f.existing {
		existing[k] = v
	}
	addResponse := f.addResponse
	onAdd := f.onAdd
	f.mu.Unlock()

	switch r.URL.Path {
	case "/api/v2/auth/login":
		if rec.form.Get("username") != f.username || rec.form.Get("password") != f.password {
			loginFail = true
		}
		if loginFail {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Fails."))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "fake-session"})
		_, _ = w.Write([]byte("Ok."))
	case "/api/v2/torrents/properties":
		if !strings.Contains(rec.header.Get("cookie"), "SID=fake-session") {
			http.Error(w, "missing session cookie", http.StatusForbidden)
			return
		}
		hash := r.URL.Query().Get("hash")
		if existing[hash] {
			_, _ = w.Write([]byte(`{"hash":"` + hash + `"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Torrent not found"))
	case "/api/v2/torrents/add":
		if !strings.Contains(rec.header.Get("cookie"), "SID=fake-session") {
			http.Error(w, "missing session cookie", http.StatusForbidden)
			return
		}
		if onAdd != nil {
			onAdd(rec.form)
		}
		_, _ = w.Write([]byte(addResponse))
	default:
		http.Error(w, "unexpected path", http.StatusNotFound)
	}
}

type fixture struct {
	loop    *poll.Loop
	store   *store.Store
	javdb   *fakeJavDB
	qbt     *fakeQBT
	metrics *obs.Metrics
	logs    *bytes.Buffer
}

func newFixture(t *testing.T, maxPerRound int) *fixture {
	t.Helper()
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
	metrics := obs.New()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.LevelKey {
				if level, ok := attr.Value.Any().(slog.Level); ok {
					attr.Value = slog.StringValue(strings.ToLower(level.String()))
				}
			}
			return attr
		},
	}))
	loop := poll.New(poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: maxPerRound,
		JavDB:       api,
		QBT:         qc,
		Store:       st,
		Metrics:     metrics,
		Logger:      logger,
		Now:         func() time.Time { return fixedNow },
	})
	return &fixture{loop: loop, store: st, javdb: javdb, qbt: qbt, metrics: metrics, logs: &logs}
}

func (fx *fixture) javdbRequests() []recorded {
	fx.javdb.mu.Lock()
	defer fx.javdb.mu.Unlock()
	return append([]recorded(nil), fx.javdb.requests...)
}

func (fx *fixture) qbtRequests() []recorded {
	fx.qbt.mu.Lock()
	defer fx.qbt.mu.Unlock()
	return append([]recorded(nil), fx.qbt.requests...)
}

func (fx *fixture) logLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(fx.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("log line is not json: %q: %v", line, err)
		}
		out = append(out, obj)
	}
	return out
}

func validMagnet(hash string, cnsub, hd bool, size int64, createdAt string) map[string]any {
	return map[string]any{
		"hash":       hash,
		"cnsub":      cnsub,
		"hd":         hd,
		"size":       size,
		"created_at": createdAt,
	}
}

var (
	hashA = strings.Repeat("a", 40)
	hashB = strings.Repeat("b", 40)
)

func TestPollRoundHandsOffMagnetAndWaitsForMissingOne(t *testing.T) {
	fx := newFixture(t, 10)
	fx.javdb.setItems(
		[]map[string]string{
			{"id": "movieA", "number": "ABC-001"},
			{"id": "movieB", "number": "DEF-002"},
		},
		[]map[string]string{},
	)
	fx.javdb.setMagnets("movieA",
		validMagnet(strings.Repeat("F", 40), true, true, 99999, "2026-12-22"), // mixed case: rejected
		validMagnet(hashA, true, true, 6144, "2026-12-22"),
		validMagnet(hashB, false, true, 99999, "2026-12-22"),
	)
	fx.javdb.setMagnets("movieB")

	var sawPending bool
	fx.qbt.onAdd = func(form url.Values) {
		v, err := fx.store.VersionByMovieID(context.Background(), "movieA")
		if err == nil && v.State == store.StatePending && v.Source == store.SourceJavDBMagnet && !v.ListRemovalPending {
			sawPending = true
		}
		task, err := fx.store.GetTask(context.Background(), "movieA")
		if err == nil && task.SubscriptionID == nil && task.Number == "ABC-001" {
			// task precedes the version through its foreign key
		}
	}

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if !sawPending {
		t.Fatal("qbt add was not called after the pending version row was persisted")
	}

	// Pagination reads until the first empty page.
	var tagPages []string
	for _, req := range fx.javdbRequests() {
		if req.path == "/api/v1/movies/tags" {
			q, _ := url.ParseQuery(req.query)
			tagPages = append(tagPages, q.Get("page"))
		}
	}
	if strings.Join(tagPages, ",") != "1,2" {
		t.Fatalf("tag pages requested = %v, want [1 2]", tagPages)
	}

	// No-magnet item leaves zero rows.
	if _, err := fx.store.GetTask(context.Background(), "movieB"); err != store.ErrNotFound {
		t.Fatalf("movieB task err = %v, want ErrNotFound", err)
	}
	if _, err := fx.store.VersionByMovieID(context.Background(), "movieB"); err != store.ErrNotFound {
		t.Fatalf("movieB version err = %v, want ErrNotFound", err)
	}

	// Magnet item is handed off with list removal pending.
	got, err := fx.store.VersionByMovieID(context.Background(), "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if got.Infohash != hashA || got.State != store.StateHandedOff || !got.ListRemovalPending || got.Source != store.SourceJavDBMagnet {
		t.Fatalf("version = %+v", got)
	}

	// QBT request shape: login (fixture), properties, then add with only urls and category.
	addReqs := 0
	for _, req := range fx.qbtRequests() {
		if req.path != "/api/v2/torrents/add" {
			continue
		}
		addReqs++
		if req.method != http.MethodPost {
			t.Errorf("add method = %s", req.method)
		}
		if got, want := req.header.Get("content-type"), "application/x-www-form-urlencoded"; got != want {
			t.Errorf("add content-type = %q, want %q", got, want)
		}
		if len(req.form) != 2 {
			t.Errorf("add form keys = %v, want only category and urls", req.form)
		}
		if req.form.Get("category") != "jav" {
			t.Errorf("category = %q, want jav", req.form.Get("category"))
		}
		wantURL := appapi.MagnetLink(hashA, "ABC-001")
		if req.form.Get("urls") != wantURL {
			t.Errorf("urls = %q, want %q", req.form.Get("urls"), wantURL)
		}
		for _, forbidden := range []string{"savepath", "tags", "autoTMM"} {
			if req.form.Has(forbidden) {
				t.Errorf("add request must not carry %s: %v", forbidden, req.form)
			}
		}
	}
	if addReqs != 1 {
		t.Fatalf("qbt add requests = %d, want 1", addReqs)
	}

	// Metrics.
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("handoffs_total = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.ListItemsWaitingForMagnet); got != 1 {
		t.Errorf("waiting_for_magnet = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 1 {
		t.Errorf("list_removals_pending = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 0 {
		t.Errorf("add_pending_count = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("loop iterations ok = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("poll")); got != float64(fixedNow.Unix()) {
		t.Errorf("last success = %v, want %d", got, fixedNow.Unix())
	}

	// Logs: one info summary for the round, per-item detail at debug.
	lines := fx.logLines(t)
	infoCount := 0
	for _, line := range lines {
		if line["level"] == "error" {
			t.Errorf("unexpected error log: %v", line)
		}
		if line["level"] == "info" {
			infoCount++
		}
	}
	if infoCount != 1 {
		t.Fatalf("info log count = %d, want 1 summary; logs=%v", infoCount, lines)
	}
	for _, line := range lines {
		if line["level"] != "info" {
			continue
		}
		if line["seen"] != float64(2) || line["handed_off"] != float64(1) || line["waiting_for_magnet"] != float64(1) {
			t.Errorf("summary fields wrong: %v", line)
		}
	}
}
