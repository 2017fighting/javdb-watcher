package mteam_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/mteam"
)

const torrentCanonical = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj13:creation datei1791873283e4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

type recordedRequest struct {
	Method      string
	Path        string
	ContentType string
	Headers     http.Header
	Body        string
}

type fakeMTeam struct {
	mu       sync.Mutex
	requests []recordedRequest
	handlers map[string]http.HandlerFunc
	server   *httptest.Server
}

func newFakeMTeam(t *testing.T) *fakeMTeam {
	t.Helper()
	f := &fakeMTeam{handlers: map[string]http.HandlerFunc{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{
			Method:      r.Method,
			Path:        r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			Headers:     r.Header.Clone(),
			Body:        string(body),
		})
		f.mu.Unlock()
		handler, ok := f.handlers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeMTeam) handle(path string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = handler
}

func (f *fakeMTeam) recorded(t *testing.T) []recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func jsonEnvelope(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"code":"0","message":"SUCCESS","data":`+data+`}`)
}

type resultRecorder struct {
	mu      sync.Mutex
	results []string
}

func (r *resultRecorder) observe(result string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, result)
}

func (r *resultRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.results...)
}

func TestResolveSearchesByNumberAndReportsNotFound(t *testing.T) {
	f := newFakeMTeam(t)
	f.handle("/api/torrent/search", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `{"data":[],"total":0}`)
	})
	obs := &resultRecorder{}
	client := mteam.New(mteam.Options{
		Host:     f.server.URL,
		APIKey:   "secret-key",
		Observer: obs.observe,
	})

	_, err := client.Resolve(context.Background(), "SSIS-001")
	if err == nil {
		t.Fatal("expected NotFound error for empty search")
	}
	if !mteam.IsNotFound(err) {
		t.Fatalf("err = %v, want NotFound", err)
	}
	if mteam.IsPermanent(err) {
		t.Errorf("IsPermanent(not found) = true, want false")
	}
	requests := f.recorded(t)
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1 (search only)", len(requests))
	}
	got := requests[0]
	if got.Method != http.MethodPost || got.Path != "/api/torrent/search" {
		t.Errorf("request = %s %s, want POST /api/torrent/search", got.Method, got.Path)
	}
	if got.ContentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", got.ContentType)
	}
	if got.Headers.Get("x-api-key") != "secret-key" {
		t.Errorf("x-api-key = %q, want secret-key", got.Headers.Get("x-api-key"))
	}
	ua := got.Headers.Get("User-Agent")
	if ua == "" || strings.Contains(strings.ToLower(ua), "curl") {
		t.Errorf("user-agent = %q, want non-empty without curl", ua)
	}
	if got.Headers.Get("Origin") == "" {
		t.Error("missing Origin header")
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(got.Body), &body); err != nil {
		t.Fatalf("search body is not JSON: %v (%s)", err, got.Body)
	}
	want := map[string]any{
		"mode": "adult", "keyword": "SSIS-001",
		"pageNumber": float64(1), "pageSize": float64(100), "visible": float64(1),
	}
	for key, value := range want {
		if body[key] != value {
			t.Errorf("body[%s] = %v, want %v", key, body[key], value)
		}
	}
	if results := obs.all(); len(results) != 1 || results[0] != "ok" {
		t.Errorf("observer results = %v, want [ok]", results)
	}
}

func TestResolveClassifiesMTeamFailures(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		location   string
		body       string
		wantPerman bool
		wantResult string
	}{
		{
			name:       "invalid api key in 200 envelope is auth",
			status:     http.StatusOK,
			body:       `{"code":"1","message":"key無效","data":null}`,
			wantPerman: true,
			wantResult: "permanent",
		},
		{
			name:       "missing key code 401 is auth",
			status:     http.StatusOK,
			body:       `{"code":"401","message":"Full authentication is required to access this resource"}`,
			wantPerman: true,
			wantResult: "permanent",
		},
		{
			name:       "unknown envelope code is protocol",
			status:     http.StatusOK,
			body:       `{"code":"9","message":"something else"}`,
			wantPerman: true,
			wantResult: "permanent",
		},
		{
			name:       "HTTP 401 is auth",
			status:     http.StatusUnauthorized,
			body:       `{"code":"401","message":"denied"}`,
			wantPerman: true,
			wantResult: "permanent",
		},
		{
			name:       "HTTP 500 is transient",
			status:     http.StatusInternalServerError,
			body:       `upstream exploded`,
			wantPerman: false,
			wantResult: "transient",
		},
		{
			name:       "HTTP 302 on API is permanent protocol",
			status:     http.StatusFound,
			location:   "https://www.google.com/",
			body:       ``,
			wantPerman: true,
			wantResult: "permanent",
		},
		{
			name:       "non-envelope HTML is permanent protocol",
			status:     http.StatusOK,
			body:       `<html>cloudflare</html>`,
			wantPerman: true,
			wantResult: "permanent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeMTeam(t)
			f.handle("/api/torrent/search", func(w http.ResponseWriter, _ *http.Request) {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			obs := &resultRecorder{}
			client := mteam.New(mteam.Options{
				Host:     f.server.URL,
				APIKey:   "secret-key",
				Observer: obs.observe,
			})

			_, err := client.Resolve(context.Background(), "SSIS-001")
			if err == nil {
				t.Fatal("expected error")
			}
			if errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected cancellation: %v", err)
			}
			if got := mteam.IsPermanent(err); got != tc.wantPerman {
				t.Errorf("IsPermanent = %v, want %v (err=%v)", got, tc.wantPerman, err)
			}
			if got := obs.all(); len(got) != 1 || got[0] != tc.wantResult {
				t.Errorf("observer results = %v, want [%s]", got, tc.wantResult)
			}
			if strings.Contains(err.Error(), "secret-key") {
				t.Errorf("error leaked api key: %v", err)
			}
		})
	}
}

func TestResolveNetworkFailureIsTransient(t *testing.T) {
	f := newFakeMTeam(t)
	obs := &resultRecorder{}
	client := mteam.New(mteam.Options{
		Host:     f.server.URL,
		APIKey:   "secret-key",
		Observer: obs.observe,
	})
	f.server.Close()

	_, err := client.Resolve(context.Background(), "SSIS-001")
	if err == nil {
		t.Fatal("expected network error")
	}
	if mteam.IsPermanent(err) {
		t.Errorf("IsPermanent(network) = true, want false (err=%v)", err)
	}
	if got := obs.all(); len(got) != 1 || got[0] != "transient" {
		t.Errorf("observer results = %v, want [transient]", got)
	}
}

func TestResolveDownloadsPrivateTorrentAndComputesInfohash(t *testing.T) {
	f := newFakeMTeam(t)
	f.handle("/api/torrent/search", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `{"data":[{
			"id":"467487","name":"SSIS-001 4K","size":"130736",
			"labelsNew":["中字"],"createdDate":"2021-02-22 15:19:51","infoHash":null,
			"status":{"seeders":"122","leechers":"3","discount":"FREE"}}],"total":1}`)
	})
	f.handle("/api/torrent/genDlToken", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `"`+f.server.URL+`/link"`)
	})
	f.handle("/link", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/cdn/torrent", http.StatusFound)
	})
	f.handle("/cdn/torrent", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, torrentCanonical)
	})
	obs := &resultRecorder{}
	client := mteam.New(mteam.Options{
		Host:     f.server.URL,
		APIKey:   "secret-key",
		Observer: obs.observe,
	})

	got, err := client.Resolve(context.Background(), "SSIS-001")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.ID != "467487" || got.Name != "SSIS-001 4K" || got.SizeBytes != 130736 {
		t.Errorf("torrent metadata = %+v", got)
	}
	if got.Label != mteam.LabelChinese {
		t.Errorf("label = %q, want %q", got.Label, mteam.LabelChinese)
	}
	if got.Infohash != "f875b7bedb38e072dde96440fb79e5fc55699d68" {
		t.Errorf("infohash = %q, want locally computed hash", got.Infohash)
	}
	if string(got.Bytes) != torrentCanonical {
		t.Error("Bytes did not preserve the downloaded torrent verbatim")
	}

	requests := f.recorded(t)
	var paths []string
	for _, req := range requests {
		paths = append(paths, req.Path)
		if (req.Path == "/api/torrent/search" || req.Path == "/api/torrent/genDlToken") &&
			req.Headers.Get("x-api-key") != "secret-key" {
			t.Errorf("%s x-api-key = %q, want secret-key", req.Path, req.Headers.Get("x-api-key"))
		}
	}
	wantPaths := "/api/torrent/search,/api/torrent/genDlToken,/link,/cdn/torrent"
	if strings.Join(paths, ",") != wantPaths {
		t.Errorf("request paths = %v, want %s", paths, wantPaths)
	}
	for _, req := range requests {
		if req.Path == "/api/torrent/genDlToken" {
			if req.ContentType != "application/x-www-form-urlencoded" {
				t.Errorf("genDlToken content-type = %q, want form", req.ContentType)
			}
			if req.Body != "id=467487" {
				t.Errorf("genDlToken body = %q, want id=467487", req.Body)
			}
		}
	}
	if results := obs.all(); strings.Join(results, ",") != "ok,ok,ok" {
		t.Errorf("observer results = %v, want [ok ok ok]", results)
	}
}

func TestResolveDoesNotLeakAPIKeyToCDN(t *testing.T) {
	var mu sync.Mutex
	var cdnRequests []recordedRequest
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		cdnRequests = append(cdnRequests, recordedRequest{
			Method: r.Method, Path: r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			Headers:     r.Header.Clone(), Body: string(body),
		})
		mu.Unlock()
		if r.URL.Path == "/download" {
			http.Redirect(w, r, "/cdn/torrent", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, torrentCanonical)
	}))
	t.Cleanup(cdn.Close)

	f := newFakeMTeam(t)
	f.handle("/api/torrent/search", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `{"data":[{"id":"467487","name":"X","size":"1","labelsNew":[],"status":{"seeders":"1"}}]}`)
	})
	f.handle("/api/torrent/genDlToken", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `"`+cdn.URL+`/download"`)
	})
	client := mteam.New(mteam.Options{Host: f.server.URL, APIKey: "secret-key"})
	if _, err := client.Resolve(context.Background(), "SSIS-001"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if reqs := f.recorded(t); len(reqs) != 2 || reqs[1].Headers.Get("x-api-key") != "secret-key" {
		t.Fatalf("API requests = %+v, want genDlToken with x-api-key", reqs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cdnRequests) != 2 {
		t.Fatalf("CDN requests = %d, want 2", len(cdnRequests))
	}
	for i, req := range cdnRequests {
		if key := req.Headers.Get("x-api-key"); key != "" {
			t.Errorf("CDN request %d carried x-api-key = %q, want empty", i+1, key)
		}
	}
}

func TestResolveRejectsExpiredDownloadAsPermanent(t *testing.T) {
	f := newFakeMTeam(t)
	f.handle("/api/torrent/search", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `{"data":[{"id":"467487","name":"X","size":"1","labelsNew":[],"status":{"seeders":"1"}}]}`)
	})
	f.handle("/api/torrent/genDlToken", func(w http.ResponseWriter, _ *http.Request) {
		jsonEnvelope(w, `"`+f.server.URL+`/link"`)
	})
	f.handle("/link", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = io.WriteString(w, `{"code":"1","message":"連結不可用！ 超出有效期","data":null}`)
	})
	obs := &resultRecorder{}
	client := mteam.New(mteam.Options{
		Host: f.server.URL, APIKey: "secret-key", Observer: obs.observe,
	})
	_, err := client.Resolve(context.Background(), "SSIS-001")
	if err == nil {
		t.Fatal("expected error for expired link")
	}
	if !mteam.IsPermanent(err) {
		t.Errorf("IsPermanent(expired link) = false, want true (err=%v)", err)
	}
	if !strings.Contains(err.Error(), "过期") {
		t.Errorf("error should mention expiry, got %q", err)
	}
	if results := obs.all(); strings.Join(results, ",") != "ok,ok,permanent" {
		t.Errorf("observer results = %v, want [ok ok permanent]", results)
	}
}
