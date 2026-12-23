package poll_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const pollTorrentBencode = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj13:creation datei1791873283e4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

const pollTorrentHash = "f875b7bedb38e072dde96440fb79e5fc55699d68"

// info keys are deliberately out of canonical order: re-encoding the parsed
// dictionary would yield pollTorrentHash instead of this raw-slice hash.
const pollTorrentUnsorted = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj4:infod4:name5:a.mp46:lengthi1024e12:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

const pollTorrentUnsortedHash = "a36ef264aacc672dfd3e249608dcafadfe4566a5"

type fakePollMTeam struct {
	mu           sync.Mutex
	srv          *httptest.Server
	requests     []recorded
	searchStatus int
	searchBody   string
	tokenStatus  int
	tokenBody    string

	torrent []byte
}

func newFakePollMTeam(t *testing.T) *fakePollMTeam {
	t.Helper()
	f := &fakePollMTeam{
		searchStatus: http.StatusOK,
		tokenStatus:  http.StatusOK,
		torrent:      []byte(pollTorrentBencode),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePollMTeam) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{
		method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
		body: string(body), header: r.Header.Clone(),
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	searchStatus, searchBody := f.searchStatus, f.searchBody
	tokenStatus, tokenBody := f.tokenStatus, f.tokenBody
	torrent := append([]byte(nil), f.torrent...)
	f.mu.Unlock()

	switch r.URL.Path {
	case "/api/torrent/search":
		if searchBody != "" {
			w.WriteHeader(searchStatus)
			_, _ = io.WriteString(w, searchBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","message":"SUCCESS","data":{"data":[{"id":"467487","name":"SSIS-001 4K","size":"130736","labelsNew":["中字"],"status":{"seeders":"122","discount":"FREE"}}],"total":1}}`)
	case "/api/torrent/genDlToken":
		if tokenBody != "" {
			w.WriteHeader(tokenStatus)
			_, _ = io.WriteString(w, tokenBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","message":"SUCCESS","data":"`+f.srv.URL+`/link"}`)
	case "/link":
		http.Redirect(w, r, "/cdn/torrent", http.StatusFound)
	case "/cdn/torrent":
		_, _ = w.Write(torrent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakePollMTeam) allRequests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func (f *fakePollMTeam) setEmptySearch() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchBody = `{"code":"0","message":"SUCCESS","data":{"data":[],"total":0}}`
}

func (f *fakePollMTeam) setSearchFailure(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchStatus = status
	f.searchBody = body
}

func (f *fakePollMTeam) setTokenFailure(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenStatus = status
	f.tokenBody = body
}

func (fx *fixture) enableMTeam(t *testing.T) *fakePollMTeam {
	t.Helper()
	fm := newFakePollMTeam(t)
	fx.mteam = fm
	fx.opts.MTeam = mteam.New(mteam.Options{
		Host:   fm.srv.URL,
		APIKey: "mteam-key",
		Observer: func(result string) {
			fx.metrics.RecordUpstream("mteam", result)
		},
	})
	fx.loop = poll.New(fx.opts)
	return fm
}

func TestPollDoesNotAskMTeamWhenJavDBHasNoMagnets(t *testing.T) {
	fx := newFixture(t, 10)
	fm := fx.enableMTeam(t)
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "SSIS-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA")

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	if reqs := fm.allRequests(); len(reqs) != 0 {
		t.Fatalf("M-Team requests = %d, want 0 when JavDB has no magnets: %+v", len(reqs), reqs)
	}
	if _, err := fx.store.VersionByMovieID(context.Background(), "movieA"); err != store.ErrNotFound {
		t.Errorf("version err = %v, want ErrNotFound", err)
	}
}

func TestPollPrefersMTeamTorrentAndAddsItViaMultipart(t *testing.T) {
	fx := newFixture(t, 10)
	fm := fx.enableMTeam(t)
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "SSIS-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 6144, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}

	mteamReqs := fm.allRequests()
	if len(mteamReqs) != 4 {
		t.Fatalf("M-Team requests = %d, want 4 (search, genDlToken, link, cdn): %+v", len(mteamReqs), mteamReqs)
	}
	if mteamReqs[0].method != http.MethodPost || mteamReqs[0].path != "/api/torrent/search" {
		t.Errorf("first M-Team request = %s %s", mteamReqs[0].method, mteamReqs[0].path)
	}
	if !strings.Contains(mteamReqs[0].body, `"keyword":"SSIS-001"`) ||
		!strings.Contains(mteamReqs[0].body, `"mode":"adult"`) {
		t.Errorf("M-Team search body = %q", mteamReqs[0].body)
	}
	if got := mteamReqs[0].header.Get("x-api-key"); got != "mteam-key" {
		t.Errorf("M-Team search x-api-key = %q, want mteam-key", got)
	}
	if ua := mteamReqs[0].header.Get("User-Agent"); ua == "" || strings.Contains(strings.ToLower(ua), "curl") {
		t.Errorf("M-Team search User-Agent = %q, want non-empty without curl", ua)
	}
	if got := mteamReqs[0].header.Get("Origin"); got == "" {
		t.Error("M-Team search missing Origin header")
	}
	if mteamReqs[1].path != "/api/torrent/genDlToken" ||
		mteamReqs[1].header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
		mteamReqs[1].body != "id=467487" {
		t.Errorf("genDlToken request = %+v, want form body id=467487", mteamReqs[1])
	}

	got, err := fx.store.VersionByMovieID(context.Background(), "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if got.Infohash != pollTorrentHash {
		t.Errorf("infohash = %q, want local sha1 %q", got.Infohash, pollTorrentHash)
	}
	if got.Source != store.SourceMTeamTorrent {
		t.Errorf("source = %q, want %q", got.Source, store.SourceMTeamTorrent)
	}
	if got.State != store.StateHandedOff || !got.ListRemovalPending {
		t.Errorf("state/removal = %q/%v, want handed_off/true", got.State, got.ListRemovalPending)
	}
	if len(got.Payload) == 0 || string(got.Payload) != pollTorrentBencode {
		t.Errorf("payload after handed_off = %q (len %d), want original torrent bytes retained", got.Payload, len(got.Payload))
	}

	adds := addRequests(fx)
	if len(adds) != 1 {
		t.Fatalf("qbt add requests = %d, want 1", len(adds))
	}
	add := adds[0]
	if ct := add.header.Get("Content-Type"); !strings.HasPrefix(ct, "multipart/form-data") {
		t.Fatalf("qbt add content-type = %q, want multipart/form-data", ct)
	}
	if add.multipart == nil {
		t.Fatal("qbt add body was not multipart")
	}
	if values := add.multipart.Value["category"]; len(values) != 1 || values[0] != "jav" {
		t.Errorf("multipart category = %v, want [jav]", values)
	}
	for _, forbidden := range []string{"savepath", "tags", "urls", "autoTMM"} {
		if add.multipart.Value[forbidden] != nil {
			t.Errorf("multipart must not carry %s: %v", forbidden, add.multipart.Value)
		}
	}
	files := add.multipart.File["torrents"]
	if len(files) != 1 {
		t.Fatalf("multipart torrents files = %d, want 1", len(files))
	}
	if files[0].Filename != pollTorrentHash+".torrent" {
		t.Errorf("multipart filename = %q, want %s.torrent", files[0].Filename, pollTorrentHash)
	}
	if ct := files[0].Header.Get("Content-Type"); ct != "application/x-bittorrent" {
		t.Errorf("torrent part content-type = %q, want application/x-bittorrent", ct)
	}
	part, err := files[0].Open()
	if err != nil {
		t.Fatalf("open torrent part: %v", err)
	}
	partBytes, _ := io.ReadAll(part)
	part.Close()
	if string(partBytes) != pollTorrentBencode {
		t.Error("multipart torrent bytes differ from downloaded bytes")
	}

	var propertiesHashes []string
	for _, req := range fx.qbtRequests() {
		if req.path == "/api/v2/torrents/properties" {
			propertiesHashes = append(propertiesHashes, req.query)
		}
	}
	if len(propertiesHashes) != 1 || !strings.Contains(propertiesHashes[0], pollTorrentHash) {
		t.Errorf("properties queries = %v, want hash=%s", propertiesHashes, pollTorrentHash)
	}
	if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", "ok")); got != 3 {
		t.Errorf("mteam upstream ok = %v, want 3", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("handoffs_total = %v, want 1", got)
	}
}

func assertJavDBFallback(t *testing.T, fx *fixture, hash, number string, mteamCalls int) {
	t.Helper()
	if fx.mteam != nil {
		if got := len(fx.mteam.allRequests()); got != mteamCalls {
			t.Errorf("M-Team requests = %d, want %d", got, mteamCalls)
		}
	}
	v, err := fx.store.VersionByMovieID(context.Background(), "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v.Infohash != hash {
		t.Errorf("infohash = %q, want JavDB magnet %q", v.Infohash, hash)
	}
	if v.Source != store.SourceJavDBMagnet {
		t.Errorf("source = %q, want %q", v.Source, store.SourceJavDBMagnet)
	}
	if v.Payload != nil {
		t.Errorf("payload = %v, want NULL after fallback", v.Payload)
	}
	if v.State != store.StateHandedOff || !v.ListRemovalPending {
		t.Errorf("state/removal = %q/%v, want handed_off/true", v.State, v.ListRemovalPending)
	}
	adds := addRequests(fx)
	if len(adds) != 1 {
		t.Fatalf("qbt add requests = %d, want 1", len(adds))
	}
	add := adds[0]
	if ct := add.header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("fallback add content-type = %q, want urlencoded", ct)
	}
	if add.multipart != nil {
		t.Error("fallback add should not be multipart")
	}
	if got := add.form.Get("urls"); got != appapi.MagnetLink(hash, number) {
		t.Errorf("fallback urls = %q, want %q", got, appapi.MagnetLink(hash, number))
	}
	if got := add.form.Get("category"); got != "jav" {
		t.Errorf("fallback category = %q, want jav", got)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("handoffs_total = %v, want 1", got)
	}
}

func TestPollUsesJavDBMagnetWhenMTeamIsUnconfigured(t *testing.T) {
	fx := newFixture(t, 10)
	fx.javdb.setItems([]map[string]string{{"id": "movieA", "number": "SSIS-001"}}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 6144, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	assertJavDBFallback(t, fx, hashA, "SSIS-001", 0)
	for _, result := range []string{"ok", "transient", "permanent"} {
		if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", result)); got != 0 {
			t.Errorf("mteam %s requests = %v, want 0", result, got)
		}
	}
}

func TestPollFallsBackToJavDBMagnetWhenMTeamHasNoHit(t *testing.T) {
	fx := newFixture(t, 10)
	fm := fx.enableMTeam(t)
	fm.setEmptySearch()
	fx.javdb.setItems([]map[string]string{{"id": "movieA", "number": "MIDA-821"}}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 6144, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	assertJavDBFallback(t, fx, hashA, "MIDA-821", 1)
	if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", "ok")); got != 1 {
		t.Errorf("mteam ok = %v, want 1 (search succeeded, no hits)", got)
	}
	for _, line := range fx.logLines(t) {
		if line["level"] == "error" || line["level"] == "warn" {
			t.Errorf("unexpected %s log on M-Team no-hit fallback: %v", line["level"], line)
		}
	}
}

func TestPollFallsBackToJavDBMagnetWhenMTeamFails(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(fm *fakePollMTeam)
		wantCalls  int
		wantOk     float64
		wantTrans  float64
		wantPerman float64
	}{
		{
			name: "invalid key is permanent",
			setup: func(fm *fakePollMTeam) {
				fm.setSearchFailure(http.StatusOK, `{"code":"1","message":"key無效","data":null}`)
			},
			wantCalls:  1,
			wantPerman: 1,
		},
		{
			name: "search server error is transient",
			setup: func(fm *fakePollMTeam) {
				fm.setSearchFailure(http.StatusInternalServerError, "upstream down")
			},
			wantCalls: 1,
			wantTrans: 1,
		},
		{
			name: "torrent token failure is transient",
			setup: func(fm *fakePollMTeam) {
				fm.setTokenFailure(http.StatusBadGateway, "cdn down")
			},
			wantCalls: 2,
			wantOk:    1,
			wantTrans: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t, 10)
			fm := fx.enableMTeam(t)
			tc.setup(fm)
			fx.javdb.setItems([]map[string]string{{"id": "movieA", "number": "SSIS-001"}}, []map[string]string{})
			fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 6144, "2026-12-22"))

			if err := fx.loop.Round(context.Background()); err != nil {
				t.Fatalf("Round: %v (M-Team failure must fall back in the same round)", err)
			}
			assertJavDBFallback(t, fx, hashA, "SSIS-001", tc.wantCalls)
			if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", "ok")); got != tc.wantOk {
				t.Errorf("mteam ok = %v, want %v", got, tc.wantOk)
			}
			if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", "transient")); got != tc.wantTrans {
				t.Errorf("mteam transient = %v, want %v", got, tc.wantTrans)
			}
			if got := testutil.ToFloat64(fx.metrics.UpstreamRequests.WithLabelValues("mteam", "permanent")); got != tc.wantPerman {
				t.Errorf("mteam permanent = %v, want %v", got, tc.wantPerman)
			}
			for _, line := range fx.logLines(t) {
				if line["level"] == "error" || line["level"] == "warn" {
					t.Errorf("unexpected %s log on M-Team fallback: %v", line["level"], line)
				}
			}
		})
	}
}

func TestPollMTeamTorrentInfohashUsesRawInfoBytes(t *testing.T) {
	fx := newFixture(t, 10)
	fm := fx.enableMTeam(t)
	fm.torrent = []byte(pollTorrentUnsorted)
	fx.javdb.setItems([]map[string]string{
		{"id": "movieA", "number": "SSIS-001"},
	}, []map[string]string{})
	fx.javdb.setMagnets("movieA", validMagnet(hashA, true, true, 6144, "2026-12-22"))

	if err := fx.loop.Round(context.Background()); err != nil {
		t.Fatalf("Round: %v", err)
	}
	got, err := fx.store.VersionByMovieID(context.Background(), "movieA")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if got.Infohash != pollTorrentUnsortedHash {
		t.Errorf("infohash = %q, want raw info slice sha1 %q", got.Infohash, pollTorrentUnsortedHash)
	}
	if got.Source != store.SourceMTeamTorrent || string(got.Payload) != pollTorrentUnsorted {
		t.Errorf("version = %+v, want mteam_torrent with original payload bytes", got)
	}
	if adds := addRequests(fx); len(adds) != 1 {
		t.Fatalf("qbt add requests = %d, want 1", len(adds))
	}
}
