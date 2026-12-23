package subscribe_test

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

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/storetest"
	"github.com/2017fighting/javdb-watcher/internal/subscribe"
)

const testToken = "test-token"

var fixedNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

type recorded struct {
	method string
	path   string
	query  string
	body   string
	form   url.Values
}

type fakeJavDB struct {
	mu                 sync.Mutex
	srv                *httptest.Server
	actorPages         map[string]map[int][]map[string]string
	listPages          map[int][]map[string]string
	magnets            map[string][]map[string]any
	details            map[string]map[string]any
	vocab              []map[string]any
	vocabFailure       bool
	detailFailures     int
	detailAuthFailures int
	requests           []recorded
	onWorks            func(actorID string)
	onDetail           func(movieID string)
}

func newFakeJavDB(t *testing.T) *fakeJavDB {
	t.Helper()
	f := &fakeJavDB{
		actorPages: map[string]map[int][]map[string]string{},
		listPages:  map[int][]map[string]string{},
		magnets:    map[string][]map[string]any{},
		details:    map[string]map[string]any{},
		vocab: []map[string]any{
			{"id": "8", "name": "精選綜合"},
			{"id": "10", "name": "4 小時以上作品"},
			{"id": "28", "name": "單體作品"},
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJavDB) setActorPages(actorID string, pages ...[]map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.actorPages[actorID] == nil {
		f.actorPages[actorID] = map[int][]map[string]string{}
	}
	for i, page := range pages {
		f.actorPages[actorID][i+1] = page
	}
}

func (f *fakeJavDB) setListPages(pages ...[]map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listPages = map[int][]map[string]string{}
	for i, page := range pages {
		f.listPages[i+1] = page
	}
}

func (f *fakeJavDB) setMagnets(movieID string, rows ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.magnets[movieID] = rows
}

func (f *fakeJavDB) setDetail(movieID string, movie map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.details[movieID] = movie
}

func (f *fakeJavDB) setVocabFailure(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vocabFailure = fail
}

func (f *fakeJavDB) setDetailFailures(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detailFailures = n
}

func (f *fakeJavDB) setDetailAuthFailures(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detailAuthFailures = n
}

func (f *fakeJavDB) setOnWorks(fn func(actorID string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onWorks = fn
}

func (f *fakeJavDB) setOnDetail(fn func(movieID string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onDetail = fn
}

func (f *fakeJavDB) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.RawQuery,
		body:   string(body),
	}
	rec.form, _ = url.ParseQuery(string(body))
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	onWorks := f.onWorks
	onDetail := f.onDetail
	f.mu.Unlock()

	switch {
	case r.URL.Path == "/api/v2/devices":
		if got := r.Header.Get("authorization"); got != "" {
			http.Error(w, "device registration carried authorization "+got, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"fake-device","device_secret":"fake-secret"}}`))
	case r.URL.Path == "/api/v2/tags":
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		failure := f.vocabFailure
		vocab := append([]map[string]any(nil), f.vocab...)
		f.mu.Unlock()
		if failure {
			writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": "不是词表"})
			return
		}
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"tags": vocab}})
	case strings.HasPrefix(r.URL.Path, "/api/v4/movies/"):
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "movie detail read missing token: "+got, http.StatusUnauthorized)
			return
		}
		movieID := strings.TrimPrefix(r.URL.Path, "/api/v4/movies/")
		if onDetail != nil {
			onDetail(movieID)
		}
		f.mu.Lock()
		if f.detailAuthFailures > 0 {
			f.detailAuthFailures--
			f.mu.Unlock()
			writeJSON(w, map[string]any{"success": 0, "action": "JWTVerificationError", "message": "token invalid", "data": nil})
			return
		}
		if f.detailFailures > 0 {
			f.detailFailures--
			f.mu.Unlock()
			http.Error(w, "detail unavailable", http.StatusServiceUnavailable)
			return
		}
		movie := f.details[movieID]
		if movie == nil {
			movie = map[string]any{
				"id":           movieID,
				"number":       "N-" + movieID,
				"title":        "Title " + movieID,
				"release_date": "2026-12-22",
				"tags":         []map[string]string{},
			}
		}
		f.mu.Unlock()
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"movie": movie}})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/lists/") && strings.HasSuffix(r.URL.Path, "/movie_actions"):
		if got := r.Header.Get("authorization"); got != "Bearer "+testToken {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": nil})
	case r.URL.Path == "/api/v1/movies/tags":
		if got := r.Header.Get("authorization"); got != "" {
			http.Error(w, "movies/tags read carried authorization "+got, http.StatusBadRequest)
			return
		}
		q, _ := url.ParseQuery(rec.query)
		filter := q.Get("filter_by")
		switch {
		case strings.HasPrefix(filter, "0:a:"):
			actorID := strings.TrimPrefix(filter, "0:a:")
			if onWorks != nil {
				onWorks(actorID)
			}
			var page int
			_, _ = fmt.Sscanf(q.Get("page"), "%d", &page)
			f.mu.Lock()
			movies := append([]map[string]string(nil), f.actorPages[actorID][page]...)
			f.mu.Unlock()
			writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"movies": movies}})
			return
		case strings.HasPrefix(filter, "0:l:"):
			var page int
			_, _ = fmt.Sscanf(q.Get("page"), "%d", &page)
			f.mu.Lock()
			movies := append([]map[string]string(nil), f.listPages[page]...)
			f.mu.Unlock()
			writeJSON(w, map[string]any{"success": 1, "action": nil, "message": nil, "data": map[string]any{"movies": movies}})
			return
		}
		http.Error(w, "unexpected filter_by", http.StatusBadRequest)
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
	existing    map[string]bool
	requests    []recorded
	onAdd       func(form url.Values)
	addResponse string
}

func newFakeQBT(t *testing.T) *fakeQBT {
	t.Helper()
	f := &fakeQBT{
		existing:    map[string]bool{},
		addResponse: "Ok.",
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeQBT) setOnAdd(fn func(form url.Values)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onAdd = fn
}

func (f *fakeQBT) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body)}
	rec.form, _ = url.ParseQuery(string(body))
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	existing := map[string]bool{}
	for k, v := range f.existing {
		existing[k] = v
	}
	onAdd := f.onAdd
	addResponse := f.addResponse
	f.mu.Unlock()

	switch r.URL.Path {
	case "/api/v2/auth/login":
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "fake-session"})
		_, _ = w.Write([]byte("Ok."))
	case "/api/v2/torrents/properties":
		if !strings.Contains(r.Header.Get("cookie"), "SID=fake-session") {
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
		if !strings.Contains(r.Header.Get("cookie"), "SID=fake-session") {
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
	loop    *subscribe.Loop
	opts    subscribe.Options
	store   *store.Store
	api     *appapi.Client
	qc      *qbittorrent.Client
	javdb   *fakeJavDB
	qbt     *fakeQBT
	metrics *obs.Metrics
	logger  *slog.Logger
	logs    *bytes.Buffer
	clock   *time.Time
}

func newFixture(t *testing.T, maxPerRound int, subs ...config.Subscription) *fixture {
	t.Helper()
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
	opts := subscribe.Options{
		Subscriptions: subs,
		Category:      "jav",
		MaxPerRound:   maxPerRound,
		JavDB:         api,
		QBT:           qc,
		Store:         st,
		Metrics:       metrics,
		Logger:        logger,
		Now:           func() time.Time { return clock },
	}
	loop := subscribe.New(opts)
	return &fixture{
		loop: loop, opts: opts, store: st, api: api, qc: qc,
		javdb: javdb, qbt: qbt, metrics: metrics, logger: logger, logs: &logs, clock: &clock,
	}
}

func (fx *fixture) setNow(t time.Time) {
	*fx.clock = t
}

func (fx *fixture) setSubscriptions(subs ...config.Subscription) {
	fx.opts.Subscriptions = subs
	fx.loop = subscribe.New(fx.opts)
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

func (fx *fixture) worksCalls() map[string][]string {
	out := map[string][]string{}
	for _, req := range fx.javdbRequests() {
		if req.path != "/api/v1/movies/tags" {
			continue
		}
		q, _ := url.ParseQuery(req.query)
		filter := q.Get("filter_by")
		if !strings.HasPrefix(filter, "0:a:") {
			continue
		}
		actor := strings.TrimPrefix(filter, "0:a:")
		out[actor] = append(out[actor], q.Get("page"))
	}
	return out
}

func (fx *fixture) magnetCalls() map[string]int {
	out := map[string]int{}
	for _, req := range fx.javdbRequests() {
		if strings.HasPrefix(req.path, "/api/v1/movies/") && strings.HasSuffix(req.path, "/magnets") {
			movieID := strings.TrimSuffix(strings.TrimPrefix(req.path, "/api/v1/movies/"), "/magnets")
			out[movieID]++
		}
	}
	return out
}

func (fx *fixture) vocabCalls() int {
	n := 0
	for _, req := range fx.javdbRequests() {
		if req.path == "/api/v2/tags" {
			n++
		}
	}
	return n
}

func (fx *fixture) detailCalls() map[string]int {
	out := map[string]int{}
	for _, req := range fx.javdbRequests() {
		if strings.HasPrefix(req.path, "/api/v4/movies/") {
			out[strings.TrimPrefix(req.path, "/api/v4/movies/")]++
		}
	}
	return out
}

func (fx *fixture) restartLoop() {
	fx.loop = subscribe.New(fx.opts)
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

func TestSubscriptionRoundWritesFloorBeforeFetchAndDisablesRemovedYAML(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10,
		config.Subscription{ActressActorID: "actorA", Note: "old note"},
		config.Subscription{ActressActorID: "actorB", Note: "B note"},
	)
	// 2026-12-22T16:30Z is 2026-12-23 00:30 in Asia/Shanghai.
	fx.setNow(time.Date(2026, 12, 22, 16, 30, 0, 0, time.UTC))

	seenFloor := map[string]time.Time{}
	var floorMu sync.Mutex
	fx.javdb.setOnWorks(func(actorID string) {
		sub, err := fx.store.GetSubscriptionByActorID(ctx, actorID)
		if err != nil {
			t.Errorf("subscription %s not written before first fetch: %v", actorID, err)
			return
		}
		floorMu.Lock()
		seenFloor[actorID] = sub.FloorDate
		floorMu.Unlock()
	})

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	for _, actorID := range []string{"actorA", "actorB"} {
		sub, err := fx.store.GetSubscriptionByActorID(ctx, actorID)
		if err != nil {
			t.Fatalf("subscription %s: %v", actorID, err)
		}
		if got := sub.FloorDate.Format("2006-01-02"); got != "2026-12-23" {
			t.Errorf("%s floor_date = %s, want 2026-12-23 (Asia/Shanghai day)", actorID, got)
		}
		if !sub.Enabled {
			t.Errorf("%s enabled = false, want true", actorID)
		}
		floorMu.Lock()
		atFetch := seenFloor[actorID]
		floorMu.Unlock()
		if got := atFetch.Format("2006-01-02"); got != "2026-12-23" {
			t.Errorf("%s floor_date at first fetch = %q, want 2026-12-23", actorID, got)
		}
	}

	calls := fx.worksCalls()
	for _, actorID := range []string{"actorA", "actorB"} {
		if got := strings.Join(calls[actorID], ","); got != "1,2,3" {
			t.Errorf("%s work pages in round 1 = %q, want 1,2,3", actorID, got)
		}
	}

	// Next Shanghai day: update one note, remove actorB from yaml.
	fx.setNow(time.Date(2026, 12, 23, 16, 30, 0, 0, time.UTC)) // 2026-12-24 00:30 Shanghai
	fx.setSubscriptions(config.Subscription{ActressActorID: "actorA", Note: "new note"})
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 2: %v", err)
	}

	subA, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	if subA.Note != "new note" || !subA.Enabled {
		t.Errorf("actorA after yaml update = %+v, want note updated and enabled", subA)
	}
	if got := subA.FloorDate.Format("2006-01-02"); got != "2026-12-23" {
		t.Errorf("actorA floor_date moved to %s, want 2026-12-23", got)
	}

	subB, err := fx.store.GetSubscriptionByActorID(ctx, "actorB")
	if err != nil {
		t.Fatalf("removed subscription row must stay: %v", err)
	}
	if subB.Enabled {
		t.Fatalf("actorB enabled = true after removal, want false")
	}
	if got := subB.FloorDate.Format("2006-01-02"); got != "2026-12-23" {
		t.Errorf("actorB floor_date moved to %s, want 2026-12-23", got)
	}

	calls = fx.worksCalls()
	if got := len(calls["actorB"]); got != 3 {
		t.Errorf("disabled actorB work pages total = %d, want still 3 (no fetch after disable)", got)
	}
	if got := len(calls["actorA"]); got != 6 {
		t.Errorf("actorA work pages total = %d, want 6 (3 per round)", got)
	}
}

func TestSubscriptionRoundFiltersByFloorAndExistingRecordsAndRechecksNoMagnet(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	sub, err := fx.store.UpsertSubscription(ctx, "actorA", "A",
		time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, "taskOnly", "TSK-001", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.store.CreateTaskIfAbsent(ctx, "verExisting", "VER-001", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.CreateVersion(ctx, store.Version{
		Infohash: hashB,
		MovieID:  "verExisting",
		Source:   store.SourceJavDBMagnet,
		State:    store.StateFailed,
	}); err != nil {
		t.Fatal(err)
	}

	fx.javdb.setActorPages("actorA",
		[]map[string]string{
			{"id": "old", "number": "OLD-001", "release_date": "2026-12-19"},
			{"id": "taskOnly", "number": "TSK-001", "release_date": "2026-12-22"},
			{"id": "verExisting", "number": "VER-001", "release_date": "2026-12-22"},
			{"id": "floorDay", "number": "FLR-001", "release_date": "2026-12-20"},
		},
		[]map[string]string{
			{"id": "newMovie", "number": "NEW-001", "release_date": "2026-12-22"},
		},
		[]map[string]string{
			{"id": "page3Movie", "number": "P3-001", "release_date": "2026-12-21"},
		},
		[]map[string]string{
			{"id": "page4Movie", "number": "P4-001", "release_date": "2026-12-23"},
		},
	)
	hashC := strings.Repeat("c", 40)
	fx.javdb.setMagnets("newMovie", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("old", validMagnet(strings.Repeat("d", 40), true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("taskOnly", validMagnet(strings.Repeat("e", 40), true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("verExisting", validMagnet(strings.Repeat("f", 40), true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("page4Movie", validMagnet(hashC, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	if got := strings.Join(fx.worksCalls()["actorA"], ","); got != "1,2,3" {
		t.Fatalf("work pages = %q, want 1,2,3 (fixed three pages)", got)
	}
	magnets := fx.magnetCalls()
	for _, id := range []string{"old", "taskOnly", "verExisting", "page4Movie"} {
		if got := magnets[id]; got != 0 {
			t.Errorf("magnets for %s = %d, want 0 (filtered before magnet fetch)", id, got)
		}
	}
	for _, id := range []string{"old", "page4Movie"} {
		if _, err := fx.store.GetTask(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s task err = %v, want ErrNotFound", id, err)
		}
	}
	if got, err := fx.store.GetTask(ctx, "taskOnly"); err != nil {
		t.Fatal(err)
	} else if got.SubscriptionID != nil {
		t.Errorf("taskOnly changed: %+v", got)
	}
	if _, err := fx.store.VersionByMovieID(ctx, "taskOnly"); err != store.ErrNotFound {
		t.Errorf("taskOnly version err = %v, want ErrNotFound", err)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "verExisting"); err != nil {
		t.Fatal(err)
	} else if v.Infohash != hashB || v.State != store.StateFailed {
		t.Errorf("verExisting changed: %+v", v)
	}

	v, err := fx.store.VersionByMovieID(ctx, "newMovie")
	if err != nil {
		t.Fatalf("newMovie version: %v", err)
	}
	if v.Infohash != hashA || v.State != store.StateHandedOff || v.ListRemovalPending || v.Source != store.SourceJavDBMagnet {
		t.Errorf("newMovie version = %+v, want handed_off javdb_magnet without removal flag", v)
	}
	if got, err := fx.store.GetTask(ctx, "newMovie"); err != nil {
		t.Fatal(err)
	} else if got.SubscriptionID == nil || *got.SubscriptionID != sub.ID {
		t.Errorf("newMovie task subscription_id = %v, want %d", got.SubscriptionID, sub.ID)
	}
	for _, id := range []string{"floorDay", "page3Movie"} {
		if _, err := fx.store.GetTask(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s task err = %v, want ErrNotFound (no magnet writes no row)", id, err)
		}
		if _, err := fx.store.VersionByMovieID(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s version err = %v, want ErrNotFound", id, err)
		}
		if got := magnets[id]; got != 1 {
			t.Errorf("round 1 magnets for %s = %d, want 1", id, got)
		}
	}

	// Round 2: already handed-off movie is not fetched again; no-magnet works
	// still have zero rows and are rechecked.
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 2: %v", err)
	}
	magnets = fx.magnetCalls()
	if got := magnets["newMovie"]; got != 1 {
		t.Errorf("newMovie magnet calls = %d after two rounds, want 1", got)
	}
	for _, id := range []string{"floorDay", "page3Movie"} {
		if got := magnets[id]; got != 2 {
			t.Errorf("%s magnet calls = %d after two rounds, want 2", id, got)
		}
		if _, err := fx.store.GetTask(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s task exists after round 2", id)
		}
	}
}

func TestSubscriptionRoundHandsOffWithOwnBudgetSourceAndSummary(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 2,
		config.Subscription{ActressActorID: "actorA", Note: "A"},
		config.Subscription{ActressActorID: "actorB", Note: "B"},
	)
	fx.javdb.setActorPages("actorA",
		[]map[string]string{
			{"id": "noMagnetA", "number": "NM-A", "release_date": "2026-12-22"},
			{"id": "handA1", "number": "HA-001", "release_date": "2026-12-22"},
			{"id": "handA2", "number": "HA-002", "release_date": "2026-12-22"},
		},
	)
	fx.javdb.setActorPages("actorB",
		[]map[string]string{
			{"id": "noMagnetB", "number": "NM-B", "release_date": "2026-12-22"},
			{"id": "handB1", "number": "HB-001", "release_date": "2026-12-22"},
			{"id": "handB2", "number": "HB-002", "release_date": "2026-12-22"},
		},
	)
	hashes := map[string]string{
		"handA1": strings.Repeat("1", 40),
		"handA2": strings.Repeat("2", 40),
		"handB1": strings.Repeat("3", 40),
		"handB2": strings.Repeat("4", 40),
	}
	for movieID, hash := range hashes {
		fx.javdb.setMagnets(movieID, validMagnet(hash, true, true, 100, "2026-12-22"))
	}

	var sawSubscriptionID *int64
	fx.qbt.setOnAdd(func(form url.Values) {
		task, err := fx.store.GetTask(ctx, "handA1")
		if err == nil {
			sawSubscriptionID = task.SubscriptionID
		}
	})
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}
	subA, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	if sawSubscriptionID == nil || *sawSubscriptionID != subA.ID {
		t.Errorf("task at add time had subscription_id=%v, want %d", sawSubscriptionID, subA.ID)
	}

	calls := fx.worksCalls()
	for _, actorID := range []string{"actorA", "actorB"} {
		if got := strings.Join(calls[actorID], ","); got != "1,2,3" {
			t.Errorf("%s work pages = %q, want 1,2,3", actorID, got)
		}
	}

	adds := 0
	for _, req := range fx.qbtRequests() {
		if req.path != "/api/v2/torrents/add" {
			continue
		}
		adds++
		if req.form.Get("category") != "jav" {
			t.Errorf("add category = %q, want jav", req.form.Get("category"))
		}
		if req.form.Get("urls") == "" || len(req.form) != 2 {
			t.Errorf("add form = %v, want only category and urls", req.form)
		}
		for _, forbidden := range []string{"savepath", "tags", "autoTMM"} {
			if req.form.Has(forbidden) {
				t.Errorf("add request must not carry %s", forbidden)
			}
		}
	}
	if adds != 2 {
		t.Fatalf("qbt add requests = %d, want 2 (round budget)", adds)
	}
	for _, req := range fx.javdbRequests() {
		if strings.Contains(req.path, "/movie_actions") || strings.HasPrefix(req.path, "/api/v1/lists/") {
			t.Errorf("subscription round touched JavDB list: %s", req.path)
		}
	}

	for _, id := range []string{"handA1", "handA2"} {
		v, err := fx.store.VersionByMovieID(ctx, id)
		if err != nil {
			t.Fatalf("%s version: %v", id, err)
		}
		if v.State != store.StateHandedOff || v.ListRemovalPending || v.Infohash != hashes[id] {
			t.Errorf("%s version = %+v, want handed_off without removal flag", id, v)
		}
	}
	for _, id := range []string{"noMagnetA", "noMagnetB", "handB1", "handB2"} {
		if _, err := fx.store.GetTask(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s task err = %v, want ErrNotFound", id, err)
		}
		if _, err := fx.store.VersionByMovieID(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s version err = %v, want ErrNotFound", id, err)
		}
	}

	// Metrics: subscription loop has its own handoff counter and success stamp.
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("subscription")); got != 2 {
		t.Errorf("handoffs_total{subscription} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 0 {
		t.Errorf("handoffs_total{poll} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopIterations.WithLabelValues("subscription", "ok")); got != 1 {
		t.Errorf("loop_iterations{subscription,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.LoopLastSuccess.WithLabelValues("subscription")); got != float64(fixedNow.Unix()) {
		t.Errorf("last success = %v, want %d", got, fixedNow.Unix())
	}
	if got := testutil.ToFloat64(fx.metrics.ListItemsWaitingForMagnet); got != 0 {
		t.Errorf("list waiting metric changed by subscription round: %v", got)
	}

	// Logs: exactly one info summary with the round counts; per-item detail at debug.
	infoCount := 0
	for _, line := range fx.logLines(t) {
		if line["level"] == "error" {
			t.Errorf("unexpected error log: %v", line)
		}
		if line["level"] != "info" {
			continue
		}
		infoCount++
		if line["loop"] != "subscription" || line["seen"] != float64(6) ||
			line["handed_off"] != float64(2) || line["waiting_for_magnet"] != float64(1) {
			t.Errorf("summary fields wrong: %v", line)
		}
	}
	if infoCount != 1 {
		t.Fatalf("info log count = %d, want 1; logs=%v", infoCount, fx.logLines(t))
	}
	sawHandoffDebug := false
	for _, line := range fx.logLines(t) {
		if line["level"] == "debug" && line["loop"] == "subscription" &&
			line["movie_id"] == "handA1" && line["number"] == "HA-001" &&
			line["infohash"] == hashes["handA1"] &&
			line["source"] == store.SourceJavDBMagnet && line["category"] == "jav" &&
			line["dry_run"] == false {
			sawHandoffDebug = true
		}
	}
	if !sawHandoffDebug {
		t.Errorf("missing subscription handoff debug log; logs=%v", fx.logLines(t))
	}
}
