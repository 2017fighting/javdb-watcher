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
	mu         sync.Mutex
	srv        *httptest.Server
	actorPages map[string]map[int][]map[string]string
	magnets    map[string][]map[string]any
	requests   []recorded
	onWorks    func(actorID string)
}

func newFakeJavDB(t *testing.T) *fakeJavDB {
	t.Helper()
	f := &fakeJavDB{
		actorPages: map[string]map[int][]map[string]string{},
		magnets:    map[string][]map[string]any{},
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

func (f *fakeJavDB) setMagnets(movieID string, rows ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.magnets[movieID] = rows
}

func (f *fakeJavDB) setOnWorks(fn func(actorID string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onWorks = fn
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
	f.mu.Unlock()

	switch {
	case r.URL.Path == "/api/v2/devices":
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"fake-device","device_secret":"fake-secret"}}`))
	case r.URL.Path == "/api/v1/movies/tags":
		q, _ := url.ParseQuery(rec.query)
		filter := q.Get("filter_by")
		if strings.HasPrefix(filter, "0:a:") {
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
	javdb   *fakeJavDB
	qbt     *fakeQBT
	metrics *obs.Metrics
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
	return &fixture{loop: loop, opts: opts, store: st, javdb: javdb, qbt: qbt, metrics: metrics, logs: &logs, clock: &clock}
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
		config.Subscription{ID: "actorA", Note: "old note"},
		config.Subscription{ID: "actorB", Note: "B note"},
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
	fx.setSubscriptions(config.Subscription{ID: "actorA", Note: "new note"})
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
