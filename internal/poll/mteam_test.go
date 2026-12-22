package poll_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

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
