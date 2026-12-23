package poll_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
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
	method    string
	path      string
	query     string
	body      string
	header    http.Header
	form      url.Values
	multipart *multipart.Form
}

type fakeJavDB struct {
	mu                 sync.Mutex
	srv                *httptest.Server
	items              map[int][]map[string]string
	magnets            map[string][]map[string]any
	removeFailures     int
	listFailures       int
	magnetAuthFailures int
	magnetFailures     map[string]int
	requests           []recorded
}

func newFakeJavDB(t *testing.T) *fakeJavDB {
	t.Helper()
	f := &fakeJavDB{
		items:          map[int][]map[string]string{},
		magnets:        map[string][]map[string]any{},
		magnetFailures: map[string]int{},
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

func (f *fakeJavDB) setMagnetFailures(movieID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.magnetFailures[movieID] = n
}

func (f *fakeJavDB) setRemoveFailures(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeFailures = n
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
		if got := r.Header.Get("authorization"); got != "" {
			http.Error(w, "device registration carried authorization "+got, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"fake-device","device_secret":"fake-secret"}}`))
	case r.URL.Path == "/api/v1/movies/tags":
		if got := r.Header.Get("authorization"); got != "" {
			http.Error(w, "list-items read carried authorization "+got, http.StatusBadRequest)
			return
		}
		q := rec.form
		if rec.query != "" {
			q, _ = url.ParseQuery(rec.query)
		}
		if q.Get("filter_by") != "0:l:k4EVE4" {
			http.Error(w, "unexpected filter_by", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if f.listFailures > 0 {
			f.listFailures--
			f.mu.Unlock()
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		var page int
		_, _ = fmt.Sscanf(q.Get("page"), "%d", &page)
		items := append([]map[string]string(nil), f.items[page]...)
		f.mu.Unlock()
		movies := make([]map[string]string, 0, len(items))
		for _, item := range items {
			movies = append(movies, item)
		}
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"movies": movies}})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/lists/") && strings.HasSuffix(r.URL.Path, "/movie_actions"):
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		fail := f.removeFailures > 0
		if fail {
			f.removeFailures--
		}
		f.mu.Unlock()
		if fail {
			http.Error(w, "removal failed", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": nil})
	case strings.HasPrefix(r.URL.Path, "/api/v1/movies/") && strings.HasSuffix(r.URL.Path, "/magnets"):
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		if f.magnetAuthFailures > 0 {
			f.magnetAuthFailures--
			f.mu.Unlock()
			writeJSON(w, map[string]any{"success": 0, "action": "JWTVerificationError", "message": "token invalid", "data": nil})
			return
		}
		movieID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/movies/"), "/magnets")
		if f.magnetFailures[movieID] > 0 {
			f.magnetFailures[movieID]--
			f.mu.Unlock()
			http.Error(w, "magnets upstream unavailable", http.StatusServiceUnavailable)
			return
		}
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

func verifyV2Signature(t *testing.T, req recorded, deviceID, secret string) {
	t.Helper()
	digest := sha256.Sum256([]byte(req.body))
	msg := strings.Join([]string{
		appapi.SignatureVersion,
		req.method,
		req.path,
		req.query,
		hex.EncodeToString(digest[:]),
		req.header.Get("x-jd-ts"),
		req.header.Get("x-jd-nonce"),
		deviceID,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(msg))
	if got, want := req.header.Get("x-jd-sign"), hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Errorf("x-jd-sign = %q, want %q", got, want)
	}
}

type fakeQBT struct {
	mu          sync.Mutex
	srv         *httptest.Server
	username    string
	password    string
	loginFail   bool
	existing    map[string]bool
	addStatus   int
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
	if contentType := r.Header.Get("Content-Type"); strings.HasPrefix(contentType, "multipart/form-data") {
		if _, params, err := mime.ParseMediaType(contentType); err == nil && params["boundary"] != "" {
			form, err := multipart.NewReader(strings.NewReader(string(body)), params["boundary"]).ReadForm(1 << 20)
			if err == nil {
				rec.multipart = form
			}
		}
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	loginFail := f.loginFail
	existing := map[string]bool{}
	for k, v := range f.existing {
		existing[k] = v
	}
	addStatus := f.addStatus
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
		if addStatus != 0 {
			w.WriteHeader(addStatus)
		}
		_, _ = w.Write([]byte(addResponse))
	default:
		http.Error(w, "unexpected path", http.StatusNotFound)
	}
}

type fixture struct {
	loop    *poll.Loop
	opts    poll.Options
	mteam   *fakePollMTeam
	store   *store.Store
	javdb   *fakeJavDB
	qbt     *fakeQBT
	metrics *obs.Metrics
	logs    *bytes.Buffer
	clock   *time.Time
}

func (fx *fixture) setNow(t time.Time) {
	*fx.clock = t
}

func (fx *fixture) advance(d time.Duration) {
	*fx.clock = fx.clock.Add(d)
}

func (f *fakeQBT) setAdd(status int, response string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addStatus = status
	f.addResponse = response
}

func (f *fakeQBT) setExisting(hash string, exists bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if exists {
		f.existing[hash] = true
		return
	}
	delete(f.existing, hash)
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
	clock := fixedNow
	opts := poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: maxPerRound,
		JavDB:       api,
		QBT:         qc,
		Store:       st,
		Metrics:     metrics,
		Logger:      logger,
		Now:         func() time.Time { return clock },
	}
	loop := poll.New(opts)
	return &fixture{loop: loop, opts: opts, store: st, javdb: javdb, qbt: qbt, metrics: metrics, logs: &logs, clock: &clock}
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

func TestPollMagnetReadFailureSkipsItemAndContinuesRound(t *testing.T) {
	fx := newFixture(t, 10)
	fx.javdb.setItems(
		[]map[string]string{
			{"id": "movieBad", "number": "BAD-001"},
			{"id": "movieGood", "number": "GOOD-001"},
		},
		[]map[string]string{},
	)
	fx.javdb.setMagnetFailures("movieBad", 1)
	fx.javdb.setMagnets("movieGood", validMagnet(hashA, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if _, err := fx.store.VersionByMovieID(context.Background(), "movieBad"); err != store.ErrNotFound {
		t.Errorf("movieBad version err = %v, want ErrNotFound", err)
	}
	v, err := fx.store.VersionByMovieID(context.Background(), "movieGood")
	if err != nil {
		t.Fatalf("movieGood version: %v", err)
	}
	if v.State != store.StateHandedOff {
		t.Errorf("movieGood state = %s, want handed_off", v.State)
	}
	if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("javdb", "transient")); got != 1 {
		t.Errorf("javdb transient upstream requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("poll", "ok")); got != 1 {
		t.Errorf("poll ok iterations = %v, want 1", got)
	}
}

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

	// QBT request order: login (fixture), properties, then add.
	var qbtPaths []string
	for _, req := range fx.qbtRequests() {
		qbtPaths = append(qbtPaths, req.path)
	}
	wantQbtPaths := "/api/v2/auth/login,/api/v2/torrents/properties,/api/v2/torrents/add"
	if strings.Join(qbtPaths, ",") != wantQbtPaths {
		t.Fatalf("qbt request paths = %v, want %s", qbtPaths, wantQbtPaths)
	}

	// QBT request shape: add carries only urls and category.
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
	sawHandedOffDebug, sawWaitingDebug := false, false
	for _, line := range lines {
		if line["level"] != "debug" {
			continue
		}
		if line["loop"] == "poll" && line["movie_id"] == "movieA" &&
			line["number"] == "ABC-001" && line["infohash"] == hashA &&
			line["source"] == store.SourceJavDBMagnet && line["category"] == "jav" &&
			line["dry_run"] == false {
			sawHandedOffDebug = true
		}
		if line["loop"] == "poll" && line["movie_id"] == "movieB" &&
			line["number"] == "DEF-002" && line["dry_run"] == false {
			sawWaitingDebug = true
		}
	}
	if !sawHandedOffDebug || !sawWaitingDebug {
		t.Errorf("missing per-item debug logs: handedOff=%v waiting=%v; logs=%v", sawHandedOffDebug, sawWaitingDebug, lines)
	}
}

func seedVersion(t *testing.T, st *store.Store, movieID, number, hash, state string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.CreateTaskIfAbsent(ctx, movieID, number, nil); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := st.CreateVersion(ctx, store.Version{
		Infohash: hash,
		MovieID:  movieID,
		Source:   store.SourceJavDBMagnet,
		State:    state,
	}); err != nil {
		t.Fatalf("seed version: %v", err)
	}
}

func countRows(t *testing.T, st *store.Store) (tasks []store.Task, versions int) {
	t.Helper()
	tasks, err := st.ListTasks(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	for _, task := range tasks {
		if _, err := st.VersionByMovieID(context.Background(), task.MovieID); err == nil {
			versions++
		} else if err != store.ErrNotFound {
			t.Fatalf("version by movie %s: %v", task.MovieID, err)
		}
	}
	return tasks, versions
}

func magnetsCalls(fx *fixture) map[string]int {
	out := map[string]int{}
	for _, req := range fx.javdbRequests() {
		if strings.HasPrefix(req.path, "/api/v1/movies/") && strings.HasSuffix(req.path, "/magnets") {
			movieID := strings.TrimSuffix(strings.TrimPrefix(req.path, "/api/v1/movies/"), "/magnets")
			out[movieID]++
		}
	}
	return out
}

func addRequests(fx *fixture) []recorded {
	var out []recorded
	for _, req := range fx.qbtRequests() {
		if req.path == "/api/v2/torrents/add" {
			out = append(out, req)
		}
	}
	return out
}

func TestPollRoundSkipsItemsWithAVersionAndBudgetsOnlyHandoffs(t *testing.T) {
	fx := newFixture(t, 2)
	ctx := context.Background()

	seedVersion(t, fx.store, "existing", "EX-001", hashA, store.StateFailed)

	fx.javdb.setItems([]map[string]string{
		{"id": "existing", "number": "EX-001"},
		{"id": "noMagnet1", "number": "NM-001"},
		{"id": "handoffA", "number": "HA-001"},
		{"id": "noMagnet2", "number": "NM-002"},
		{"id": "handoffB", "number": "HB-001"},
		{"id": "handoffC", "number": "HC-001"},
	}, []map[string]string{})
	hashOne := strings.Repeat("1", 40)
	hashTwo := strings.Repeat("2", 40)
	fx.javdb.setMagnets("existing", validMagnet(hashB, true, true, 9000, "2026-12-22"))
	fx.javdb.setMagnets("handoffA", validMagnet(hashOne, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("handoffB", validMagnet(hashTwo, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("handoffC", validMagnet(strings.Repeat("c", 40), true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}

	// Existing version item was skipped without even asking for magnets.
	if got := magnetsCalls(fx)["existing"]; got != 0 {
		t.Errorf("existing item magnet calls = %d, want 0", got)
	}
	if got, err := fx.store.VersionByMovieID(ctx, "existing"); err != nil {
		t.Fatal(err)
	} else if got.Infohash != hashA || got.State != store.StateFailed {
		t.Errorf("existing version changed: %+v", got)
	}

	// Two handed off; the third magnet item waits for its turn.
	if got := len(addRequests(fx)); got != 2 {
		t.Errorf("qbt add requests = %d, want 2", got)
	}
	for _, movieID := range []string{"handoffA", "handoffB"} {
		v, err := fx.store.VersionByMovieID(ctx, movieID)
		if err != nil {
			t.Fatalf("%s version: %v", movieID, err)
		}
		if v.State != store.StateHandedOff || !v.ListRemovalPending {
			t.Errorf("%s version = %+v, want handed_off with removal pending", movieID, v)
		}
	}
	if _, err := fx.store.VersionByMovieID(ctx, "handoffC"); err != store.ErrNotFound {
		t.Errorf("handoffC version err = %v, want ErrNotFound (budget reached)", err)
	}
	if got := testutil.ToFloat64(fx.metrics.ListItemsWaitingForMagnet); got != 2 {
		t.Errorf("waiting_for_magnet = %v, want 2 (no-magnet items only)", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 2 {
		t.Errorf("handoffs_total = %v, want 2", got)
	}
	for _, line := range fx.logLines(t) {
		if line["level"] == "info" {
			if line["seen"] != float64(6) || line["handed_off"] != float64(2) || line["waiting_for_magnet"] != float64(2) {
				t.Errorf("summary fields wrong: %v", line)
			}
		}
	}

	// Round 2: handoffA now advertises a second infohash; the existing
	// version record still prevents a second version or add.
	fx.javdb.setMagnets("handoffA", validMagnet(strings.Repeat("d", 40), true, true, 100, "2026-12-22"))
	beforeAdds := len(addRequests(fx))
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 2: %v", err)
	}
	if got := len(addRequests(fx)) - beforeAdds; got != 0 {
		// handoffC is now eligible in round 2; only count adds for handoffA.
		for _, req := range addRequests(fx)[beforeAdds:] {
			if strings.Contains(req.form.Get("urls"), strings.Repeat("d", 40)) {
				t.Errorf("second infohash for an existing movie was added: %v", req.form)
			}
		}
	}
	v, err := fx.store.VersionByMovieID(ctx, "handoffA")
	if err != nil {
		t.Fatal(err)
	}
	if v.Infohash != hashOne {
		t.Errorf("handoffA infohash changed to %s", v.Infohash)
	}
}

func TestPollRoundAllNoMagnetChecksAllItemsEveryRound(t *testing.T) {
	fx := newFixture(t, 10)
	items := make([]map[string]string, 0, 50)
	for i := 0; i < 50; i++ {
		items = append(items, map[string]string{
			"id":     fmt.Sprintf("m%02d", i),
			"number": fmt.Sprintf("NUM-%02d", i),
		})
	}
	fx.javdb.setItems(items, []map[string]string{})

	for round := 1; round <= 2; round++ {
		if err := fx.loop.Round(context.Background()); err != nil {
			t.Fatalf("Round %d: %v", round, err)
		}
		requests := 0
		for _, req := range fx.javdbRequests() {
			if strings.HasSuffix(req.path, "/magnets") {
				requests++
			}
		}
		if requests != round*50 {
			t.Fatalf("round %d magnet requests = %d, want %d", round, requests, round*50)
		}
		if got := testutil.ToFloat64(fx.metrics.ListItemsWaitingForMagnet); got != 50 {
			t.Errorf("round %d waiting_for_magnet = %v, want 50", round, got)
		}
		if got := len(addRequests(fx)); got != 0 {
			t.Errorf("round %d qbt adds = %d, want 0", round, got)
		}
		tasks, _ := countRows(t, fx.store)
		if len(tasks) != 0 {
			t.Errorf("round %d rows written: %+v", round, tasks)
		}
	}
}

func TestPollRoundBudgetCapsHandoffsAtMaxPerRound(t *testing.T) {
	fx := newFixture(t, 10)
	items := make([]map[string]string, 0, 50)
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("m%02d", i)
		items = append(items, map[string]string{"id": id, "number": fmt.Sprintf("NUM-%02d", i)})
		fx.javdb.setMagnets(id, validMagnet(fmt.Sprintf("%040x", i+1), true, true, 100, "2026-12-22"))
	}
	fx.javdb.setItems(items, []map[string]string{})

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if got := len(addRequests(fx)); got != 10 {
		t.Fatalf("qbt add requests = %d, want 10", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 10 {
		t.Errorf("handoffs_total = %v, want 10", got)
	}
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("m%02d", i)
		_, err := fx.store.VersionByMovieID(context.Background(), id)
		if i < 10 {
			if err != nil {
				t.Errorf("%s should be handed off: %v", id, err)
			}
		} else if err != store.ErrNotFound {
			t.Errorf("%s should be untouched: err=%v", id, err)
		}
	}
	for _, line := range fx.logLines(t) {
		if line["level"] == "info" && line["seen"] != float64(50) {
			t.Errorf("summary seen = %v, want 50", line["seen"])
		}
	}
}

func TestPollRoundInvalidMagnetCandidatesCreateNoRows(t *testing.T) {
	fx := newFixture(t, 10)
	fx.javdb.setItems([]map[string]string{
		{"id": "movieBad", "number": "BAD-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieBad",
		map[string]any{"hash": "ed2k://|file|KV-328.mp4|123456|ABCDEF|/", "cnsub": true, "hd": true, "size": 100},
		validMagnet(strings.Repeat("F", 40), true, true, 100, "2026-12-22"),
		validMagnet(strings.Repeat("a", 39), true, true, 100, "2026-12-22"),
	)
	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if tasks, versions := countRows(t, fx.store); len(tasks) != 0 || versions != 0 {
		t.Errorf("invalid magnet candidates created rows: tasks=%v versions=%d", tasks, versions)
	}
	if got := testutil.ToFloat64(fx.metrics.ListItemsWaitingForMagnet); got != 1 {
		t.Errorf("waiting_for_magnet = %v, want 1", got)
	}
	if got := len(addRequests(fx)); got != 0 {
		t.Errorf("qbt adds = %d, want 0", got)
	}
}

func TestPollRoundDuplicateInfohashAcrossMoviesHandsOffOnce(t *testing.T) {
	fx := newFixture(t, 10)
	fx.javdb.setItems([]map[string]string{
		{"id": "movieOne", "number": "ONE-001"},
		{"id": "movieTwo", "number": "TWO-002"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieOne", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("movieTwo", validMagnet(hashA, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if got := len(addRequests(fx)); got != 1 {
		t.Fatalf("qbt adds = %d, want 1", got)
	}
	if _, err := fx.store.VersionByMovieID(context.Background(), "movieTwo"); err != store.ErrNotFound {
		t.Errorf("movieTwo version err = %v, want ErrNotFound", err)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("handoffs_total = %v, want 1", got)
	}
}

func TestPollRoundRetriesTransientAddAfterBackoffAndTracksPendingAge(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "ABC-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.qbt.setAdd(http.StatusServiceUnavailable, "service unavailable")

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round with transient add failure: %v", err)
	}

	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v.State != store.StatePending || v.Attempts != 1 || v.LastError == "" {
		t.Fatalf("transient failure version = %+v, want pending attempts=1 with last_error", v)
	}
	wantNext := fixedNow.Add(time.Minute)
	if v.NextAttemptAt == nil || !v.NextAttemptAt.Equal(wantNext) {
		t.Fatalf("next_attempt_at = %v, want %s", v.NextAttemptAt, wantNext)
	}
	if got := len(addRequests(fx)); got != 1 {
		t.Fatalf("qbt add requests = %d, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 1 {
		t.Errorf("add_pending_count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingOldestAge); got != 0 {
		t.Errorf("oldest age = %v, want 0 immediately after failure", got)
	}
	for _, line := range fx.logLines(t) {
		if line["level"] == "error" {
			t.Errorf("transient failure must not log error: %v", line)
		}
	}

	// Before next_attempt_at the version is not retried, while its age grows.
	fx.advance(30 * time.Second)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round before due time: %v", err)
	}
	if got := len(addRequests(fx)); got != 1 {
		t.Errorf("qbt add requests before due = %d, want 1 (no retry)", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 1 {
		t.Errorf("add_pending_count before due = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingOldestAge); got != 30 {
		t.Errorf("oldest age after 30s = %v, want 30", got)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "movieA"); err != nil {
		t.Fatal(err)
	} else if v.Attempts != 1 || v.NextAttemptAt == nil || !v.NextAttemptAt.Equal(wantNext) {
		t.Errorf("version changed before due: %+v", v)
	}

	// At due time the retry succeeds and pending metrics reset to zero.
	fx.advance(30 * time.Second)
	fx.qbt.setAdd(0, "Ok.")
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round at due time: %v", err)
	}
	v, err = fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatal(err)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending || v.Attempts != 1 {
		t.Errorf("version after retry = %+v, want handed_off with removal pending and attempts 1", v)
	}
	if got := len(addRequests(fx)); got != 2 {
		t.Errorf("qbt add requests after retry = %d, want 2", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 0 {
		t.Errorf("add_pending_count after success = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingOldestAge); got != 0 {
		t.Errorf("oldest age after success = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("handoffs_total = %v, want 1", got)
	}
}

func TestPollRoundTransientBackoffDoublesAndCapsAt30m(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "ABC-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.qbt.setAdd(http.StatusServiceUnavailable, "service unavailable")

	delays := []time.Duration{
		time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		16 * time.Minute,
		30 * time.Minute,
		30 * time.Minute,
	}
	for i, delay := range delays {
		roundAt := *fx.clock
		if err := fx.loop.Round(ctx); err != nil {
			t.Fatalf("Round for attempt %d: %v", i+1, err)
		}
		attempts := i + 1
		v, err := fx.store.VersionByMovieID(ctx, "movieA")
		if err != nil {
			t.Fatalf("version after attempt %d: %v", attempts, err)
		}
		if v.State != store.StatePending || v.Attempts != attempts || v.LastError == "" {
			t.Fatalf("version after attempt %d = %+v", attempts, v)
		}
		wantNext := roundAt.Add(delay)
		if v.NextAttemptAt == nil || !v.NextAttemptAt.Equal(wantNext) {
			t.Fatalf("attempt %d next_attempt_at = %v, want round time %s + %s", attempts, v.NextAttemptAt, roundAt, delay)
		}
		if got := len(addRequests(fx)); got != attempts {
			t.Fatalf("qbt add requests after attempt %d = %d, want %d", attempts, got, attempts)
		}

		fx.advance(delay - time.Second)
		if err := fx.loop.Round(ctx); err != nil {
			t.Fatalf("Round before due for attempt %d: %v", attempts, err)
		}
		if got := len(addRequests(fx)); got != attempts {
			t.Fatalf("retried before due after attempt %d: adds = %d, want %d", attempts, got, attempts)
		}
		if got, err := fx.store.VersionByMovieID(ctx, "movieA"); err != nil {
			t.Fatal(err)
		} else if got.Attempts != attempts || got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(wantNext) {
			t.Fatalf("version changed before due for attempt %d: %+v", attempts, got)
		}
		fx.advance(time.Second)
	}
}

func TestPollRoundMarksVersionFailedOnPermanentQBTReject(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "ABC-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.qbt.setAdd(http.StatusOK, "Fails.")

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round with permanent qbt reject: %v", err)
	}

	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v.State != store.StateFailed || v.LastError == "" || v.NextAttemptAt != nil {
		t.Fatalf("permanent reject version = %+v, want failed with last_error and no next attempt", v)
	}
	if v.Attempts != 0 {
		t.Errorf("permanent reject attempts = %d, want 0", v.Attempts)
	}
	if got := len(addRequests(fx)); got != 1 {
		t.Fatalf("qbt add requests = %d, want 1", got)
	}
	errorLogs := 0
	for _, line := range fx.logLines(t) {
		if line["level"] != "error" {
			continue
		}
		errorLogs++
		if line["movie_id"] != "movieA" || line["infohash"] != hashA || line["error"] == "" {
			t.Errorf("permanent error log missing fields: %v", line)
		}
	}
	if errorLogs != 1 {
		t.Errorf("error logs = %d, want exactly 1; logs=%v", errorLogs, fx.logLines(t))
	}
	if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 0 {
		t.Errorf("add_pending_count = %v, want 0 for failed version", got)
	}

	// A failed version is never retried automatically.
	fx.advance(time.Hour)
	fx.qbt.setAdd(0, "Ok.")
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round after failure: %v", err)
	}
	if got := len(addRequests(fx)); got != 1 {
		t.Errorf("qbt add requests after failure = %d, want 1 (no automatic retry)", got)
	}
	if got, err := fx.store.VersionByMovieID(ctx, "movieA"); err != nil {
		t.Fatal(err)
	} else if got.State != store.StateFailed {
		t.Errorf("failed version changed to %q", got.State)
	}
}

func TestPollRoundMarksVersionFailedWhenMagnetDisappearsUpstream(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "ABC-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.qbt.setAdd(http.StatusServiceUnavailable, "service unavailable")

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("initial Round: %v", err)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "movieA"); err != nil {
		t.Fatalf("pending version: %v", err)
	} else if v.State != store.StatePending || v.Attempts != 1 {
		t.Fatalf("first round version = %+v, want pending attempts=1", v)
	}
	addsBefore := len(addRequests(fx))

	// The selected infohash is gone from upstream magnets before the retry.
	fx.javdb.setMagnets("movieA", validMagnet(hashB, true, true, 100, "2026-12-22"))
	fx.qbt.setAdd(0, "Ok.")
	fx.advance(time.Minute)

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("retry Round: %v", err)
	}

	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("version after magnet disappearance: %v", err)
	}
	if v.State != store.StateFailed || v.LastError == "" || v.NextAttemptAt != nil {
		t.Fatalf("version after magnet disappearance = %+v, want failed with last_error", v)
	}
	if got := len(addRequests(fx)); got != addsBefore {
		t.Errorf("qbt add requests after magnet disappearance = %d, want %d (no add attempt)", got, addsBefore)
	}
	errorLogs := 0
	for _, line := range fx.logLines(t) {
		if line["level"] != "error" {
			continue
		}
		errorLogs++
		if line["movie_id"] != "movieA" || line["infohash"] != hashA || line["error"] == "" {
			t.Errorf("magnet disappearance error log missing fields: %v", line)
		}
	}
	if errorLogs != 1 {
		t.Errorf("error logs = %d, want exactly 1; logs=%v", errorLogs, fx.logLines(t))
	}

	fx.advance(time.Hour)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round after failure: %v", err)
	}
	if got := len(addRequests(fx)); got != addsBefore {
		t.Errorf("failed version retried: adds = %d, want %d", got, addsBefore)
	}
	if got, err := fx.store.VersionByMovieID(ctx, "movieA"); err != nil {
		t.Fatal(err)
	} else if got.State != store.StateFailed {
		t.Errorf("failed version changed to %q", got.State)
	}
}

func TestPollRoundTreatsExistingInfohashAsSuccessWithoutExtraWrites(t *testing.T) {
	checkHandedOff := func(t *testing.T, fx *fixture) {
		t.Helper()
		ctx := context.Background()
		v, err := fx.store.VersionByMovieID(ctx, "movieA")
		if err != nil {
			t.Fatalf("version: %v", err)
		}
		if v.State != store.StateHandedOff || !v.ListRemovalPending || v.Attempts != 0 {
			t.Fatalf("existing infohash version = %+v, want handed_off with removal pending and no attempts", v)
		}
		sawInfo := false
		for _, line := range fx.logLines(t) {
			if line["level"] == "error" {
				t.Errorf("unexpected error log: %v", line)
			}
			if line["level"] == "info" && line["infohash"] == hashA && line["movie_id"] == "movieA" {
				sawInfo = true
			}
		}
		if !sawInfo {
			t.Errorf("missing info log for already-present infohash; logs=%v", fx.logLines(t))
		}
		for _, req := range fx.qbtRequests() {
			switch req.path {
			case "/api/v2/auth/login", "/api/v2/torrents/properties", "/api/v2/torrents/add":
			default:
				t.Errorf("unexpected qbt request path %q; only existence check or add may be sent", req.path)
			}
		}
		if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
			t.Errorf("handoffs_total = %v, want 1", got)
		}
		if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 1 {
			t.Errorf("list_removals_pending = %v, want 1", got)
		}
		if got := testutil.ToFloat64(fx.metrics.AddPendingCount); got != 0 {
			t.Errorf("add_pending_count = %v, want 0", got)
		}
	}

	newExistingFixture := func(t *testing.T) *fixture {
		t.Helper()
		fx := newFixture(t, 10)
		fx.javdb.setItems([]map[string]string{
			{"id": "movieA", "number": "ABC-001"},
		}, []map[string]string{})
		fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))
		return fx
	}

	t.Run("properties reports infohash already present", func(t *testing.T) {
		fx := newExistingFixture(t)
		fx.qbt.setExisting(hashA, true)
		if err := fx.loop.Round(context.Background()); err != nil {
			t.Fatalf("Round: %v", err)
		}
		if got := len(addRequests(fx)); got != 0 {
			t.Errorf("qbt add requests = %d, want 0 when properties already reports the hash", got)
		}
		checkHandedOff(t, fx)
	})

	t.Run("add response reports infohash already present", func(t *testing.T) {
		fx := newExistingFixture(t)
		fx.qbt.setAdd(http.StatusOK, "Torrent already exists")
		if err := fx.loop.Round(context.Background()); err != nil {
			t.Fatalf("Round: %v", err)
		}
		adds := addRequests(fx)
		if len(adds) != 1 {
			t.Fatalf("qbt add requests = %d, want 1", len(adds))
		}
		for _, forbidden := range []string{"savepath", "tags", "autoTMM", "category_change"} {
			if adds[0].form.Has(forbidden) {
				t.Errorf("add request carried %s: %v", forbidden, adds[0].form)
			}
		}
		checkHandedOff(t, fx)
	})
}

func removalRequests(fx *fixture) []recorded {
	var out []recorded
	for _, req := range fx.javdbRequests() {
		if strings.HasSuffix(req.path, "/movie_actions") {
			out = append(out, req)
		}
	}
	return out
}

func TestPollRoundRemovesListItemOnlyAfterHandoffAndRetriesWithBackoff(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "ABC-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 100, "2026-12-22"))

	// Round 1 hands off to qbt. No removal request may happen in the same
	// round, because the handoff only just succeeded.
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	if got := len(removalRequests(fx)); got != 0 {
		t.Fatalf("round 1 removal requests = %d, want 0 (delete only after handoff)", got)
	}
	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending {
		t.Fatalf("version after round 1 = %+v, want handed_off with removal pending", v)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 1 {
		t.Fatalf("list_removals_pending after round 1 = %v, want 1", got)
	}

	// Round 2: deletion fails. The flag stays and the next attempt backs off 1m.
	fx.setNow(fixedNow.Add(15 * time.Minute))
	fx.javdb.setRemoveFailures(1)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 2: %v", err)
	}
	removals := removalRequests(fx)
	if len(removals) != 1 {
		t.Fatalf("round 2 removal requests = %d, want 1", len(removals))
	}
	if removals[0].method != http.MethodPost || removals[0].path != "/api/v1/lists/k4EVE4/movie_actions" {
		t.Errorf("removal request = %s %s", removals[0].method, removals[0].path)
	}
	if got := removals[0].form["name"]; len(got) != 1 || got[0] != "remove" {
		t.Errorf("removal form name = %v, want [remove]", got)
	}
	if removals[0].form.Get("movie_id") != "movieA" {
		t.Errorf("removal movie_id = %q, want movieA", removals[0].form.Get("movie_id"))
	}
	v, err = fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatal(err)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending {
		t.Fatalf("version after failed removal = %+v, want handed_off with flag kept", v)
	}
	if v.NextAttemptAt == nil {
		t.Fatal("failed removal did not set next_attempt_at")
	}
	if got, want := v.NextAttemptAt.Sub(*fx.clock), time.Minute; got != want {
		t.Errorf("first removal backoff = %v, want %v", got, want)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 1 {
		t.Errorf("list_removals_pending after failed removal = %v, want 1", got)
	}

	// Round 3 before the backoff is due: no removal attempt, only list read.
	fx.setNow(fixedNow.Add(15*time.Minute + 30*time.Second))
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 3: %v", err)
	}
	if got := len(removalRequests(fx)); got != 1 {
		t.Fatalf("removal requests before backoff due = %d, want still 1", got)
	}

	// Round 4 at exactly the due time: removal succeeds before the list read.
	fx.setNow(fixedNow.Add(15*time.Minute + time.Minute))
	before := len(fx.javdbRequests())
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 4: %v", err)
	}
	after := fx.javdbRequests()[before:]
	if len(after) < 2 {
		t.Fatalf("round 4 javdb requests = %+v, want removal then list read", after)
	}
	if !strings.HasSuffix(after[0].path, "/movie_actions") {
		t.Errorf("first javdb request of round 4 = %q, want removal before list read", after[0].path)
	}
	if after[1].path != "/api/v1/movies/tags" {
		t.Errorf("second javdb request of round 4 = %q, want list read after removal", after[1].path)
	}
	v, err = fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatal(err)
	}
	if v.ListRemovalPending || v.NextAttemptAt != nil {
		t.Fatalf("version after successful removal = %+v, want cleared flag and no next attempt", v)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 0 {
		t.Errorf("list_removals_pending after successful removal = %v, want 0", got)
	}
}

func TestListRemovalNeverSendsRequestBeforeHandoffState(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	// Seed a corrupted row: pending state but removal flag set. The guard
	// must still refuse to send any deletion request.
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, "moviePending", "PEN-001", nil); err != nil {
		t.Fatal(err)
	}
	nextAttempt := fixedNow.Add(time.Hour)
	if _, err := fx.store.CreateVersion(ctx, store.Version{
		Infohash:           hashA,
		MovieID:            "moviePending",
		Source:             store.SourceJavDBMagnet,
		State:              store.StatePending,
		NextAttemptAt:      &nextAttempt,
		ListRemovalPending: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if got := len(removalRequests(fx)); got != 0 {
		t.Fatalf("removal requests before handoff = %d, want 0", got)
	}
	v, err := fx.store.VersionByMovieID(ctx, "moviePending")
	if err != nil {
		t.Fatal(err)
	}
	if v.State != store.StatePending || !v.ListRemovalPending {
		t.Fatalf("pending version changed: %+v", v)
	}
}

func TestListRemovalBackoffDoesNotConsumeAddAttempts(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, "movieA", "ABC-001", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.CreateVersion(ctx, store.Version{
		Infohash: hashA,
		MovieID:  "movieA",
		Source:   store.SourceJavDBMagnet,
		State:    store.StatePending,
		Attempts: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.UpdateVersionHandedOff(ctx, hashA, true); err != nil {
		t.Fatal(err)
	}
	fx.javdb.setRemoveFailures(1)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}
	got, err := fx.store.GetVersion(ctx, hashA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempts != 3 {
		t.Errorf("attempts after removal failure = %d, want 3 (add attempts untouched)", got.Attempts)
	}
	if got.ListRemovalAttempts != 1 {
		t.Errorf("list_removal_attempts = %d, want 1", got.ListRemovalAttempts)
	}
	if got.NextAttemptAt == nil || got.NextAttemptAt.Sub(fixedNow) != time.Minute {
		t.Errorf("first removal backoff = %v, want 1m", got.NextAttemptAt)
	}
}

func TestListRemovalFailureRetriesUnlimitedWithCappedBackoff(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	seedVersion(t, fx.store, "movieA", "ABC-001", hashA, store.StatePending)
	if _, err := fx.store.UpdateVersionHandedOff(ctx, hashA, true); err != nil {
		t.Fatal(err)
	}
	fx.javdb.setRemoveFailures(8)

	wantDelays := []time.Duration{
		time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute,
	}
	now := fixedNow
	for attempt, wantDelay := range wantDelays {
		fx.setNow(now)
		if err := fx.loop.Round(ctx); err != nil {
			t.Fatalf("Round %d: %v", attempt+1, err)
		}
		v, err := fx.store.VersionByMovieID(ctx, "movieA")
		if err != nil {
			t.Fatal(err)
		}
		if v.State != store.StateHandedOff || !v.ListRemovalPending {
			t.Fatalf("attempt %d left version %+v, want still handed_off and pending", attempt+1, v)
		}
		if v.NextAttemptAt == nil {
			t.Fatalf("attempt %d did not record backoff", attempt+1)
		}
		if got := v.NextAttemptAt.Sub(now); got != wantDelay {
			t.Errorf("attempt %d backoff = %v, want %v", attempt+1, got, wantDelay)
		}
		if got := len(removalRequests(fx)); got != attempt+1 {
			t.Errorf("attempt %d removal requests = %d, want %d", attempt+1, got, attempt+1)
		}
		if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 1 {
			t.Errorf("attempt %d metric = %v, want 1", attempt+1, got)
		}
		now = *v.NextAttemptAt
	}

	// Still retries after far more failures than a normal retry cap.
	fx.javdb.setRemoveFailures(1)
	fx.setNow(now)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("final Round: %v", err)
	}
	v, err := fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatal(err)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending {
		t.Fatalf("still-failing version = %+v, want handed_off and pending", v)
	}

	fx.setNow(*v.NextAttemptAt)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("recovery Round: %v", err)
	}
	v, err = fx.store.VersionByMovieID(ctx, "movieA")
	if err != nil {
		t.Fatal(err)
	}
	if v.ListRemovalPending {
		t.Fatalf("version after recovery = %+v, want flag cleared", v)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 0 {
		t.Errorf("metric after recovery = %v, want 0", got)
	}
}

func TestListRemovalNameStaysConstantRemoveAgainstItemContent(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	evilMovieID := "evil&name=delete"
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, evilMovieID, "EVL-001", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.CreateVersion(ctx, store.Version{
		Infohash: hashA,
		MovieID:  evilMovieID,
		Source:   store.SourceJavDBMagnet,
		State:    store.StateHandedOff,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.UpdateVersionHandedOff(ctx, hashA, true); err != nil {
		t.Fatal(err)
	}
	fx.javdb.setItems([]map[string]string{
		{"id": evilMovieID, "number": "EVL-001"},
	}, []map[string]string{})

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}
	removals := removalRequests(fx)
	if len(removals) != 1 {
		t.Fatalf("removal requests = %d, want 1", len(removals))
	}
	if got := removals[0].form["name"]; len(got) != 1 || got[0] != "remove" {
		t.Fatalf("form name = %v, want exactly [remove]", got)
	}
	if got := removals[0].form.Get("movie_id"); got != evilMovieID {
		t.Errorf("form movie_id = %q, want %q", got, evilMovieID)
	}
	req := removals[0]
	if req.query != "" {
		t.Errorf("POST query = %q, want empty (public params live in the body)", req.query)
	}
	if got := req.header.Get("content-type"); got != "application/x-www-form-urlencoded" {
		t.Errorf("content-type = %q, want form encoding", got)
	}
	if got := req.header.Get("authorization"); got != "Bearer "+testToken {
		t.Errorf("authorization = %q, want Bearer token", got)
	}
	if got := req.header.Get("x-jd-device"); got != "fake-device" {
		t.Errorf("x-jd-device = %q, want fake-device", got)
	}
	if got := req.header.Get("x-jd-key"); got != "" {
		t.Errorf("business POST carried x-jd-key = %q", got)
	}
	for _, key := range []string{
		"app_channel", "app_version", "app_version_number", "platform",
		"system_version", "device_model", "device_name", "device_uuid",
	} {
		if req.form.Get(key) == "" {
			t.Errorf("POST form missing public param %q", key)
		}
	}
	verifyV2Signature(t, req, "fake-device", "fake-secret")
}

func TestSubscriptionHandedOffVersionDoesNotProduceRemovalPending(t *testing.T) {
	fx := newFixture(t, 10)
	ctx := context.Background()
	sub, err := fx.store.UpsertSubscription(ctx, "actor-1", "note",
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, "movieSub", "SUB-001", &sub.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.CreateVersion(ctx, store.Version{
		Infohash: hashA,
		MovieID:  "movieSub",
		Source:   store.SourceJavDBMagnet,
	}); err != nil {
		t.Fatal(err)
	}
	v, err := fx.store.UpdateVersionHandedOff(ctx, hashA, false)
	if err != nil {
		t.Fatal(err)
	}
	if v.ListRemovalPending {
		t.Fatalf("subscription handed_off version = %+v, want no removal pending", v)
	}
	if n, err := fx.store.CountListRemovalsPending(ctx); err != nil || n != 0 {
		t.Fatalf("removals pending = %d err=%v, want 0", n, err)
	}

	fx.javdb.setItems([]map[string]string{
		{"id": "movieSub", "number": "SUB-001"},
	}, []map[string]string{})
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if got := len(removalRequests(fx)); got != 0 {
		t.Fatalf("subscription version triggered %d removal requests, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.ListRemovalsPending); got != 0 {
		t.Errorf("list_removals_pending = %v, want 0", got)
	}
}
