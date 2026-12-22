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

	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const pollTorrentBencode = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj13:creation datei1791873283e4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

const pollTorrentHash = "f875b7bedb38e072dde96440fb79e5fc55699d68"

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
