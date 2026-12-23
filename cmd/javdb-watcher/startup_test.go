package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
)

type recordedRequest struct {
	method string
	path   string
	query  string
	body   string
	header http.Header
}

type fakeJavDB struct {
	t          *testing.T
	mu         sync.Mutex
	deviceID   string
	secret     string
	wantToken  string
	listIDs    []string
	listsCode  int
	listsBody  string
	tagsCode   int
	tagsBody   string
	requests   []recordedRequest
	violations []string
}

func newFakeJavDB(t *testing.T, token string, listIDs ...string) (*fakeJavDB, *httptest.Server) {
	t.Helper()
	f := &fakeJavDB{
		t:         t,
		deviceID:  "zgderkluz0.startupfake",
		secret:    "fake-device-secret",
		wantToken: token,
		listIDs:   listIDs,
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeJavDB) violate(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.violations = append(f.violations, fmt.Sprintf(format, args...))
}

func (f *fakeJavDB) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c := recordedRequest{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.RawQuery,
		body:   string(body),
		header: r.Header.Clone(),
	}
	f.mu.Lock()
	f.requests = append(f.requests, c)
	f.mu.Unlock()

	switch r.URL.Path {
	case "/api/v2/devices":
		if c.method != http.MethodPost || c.query != "" || c.body != "" {
			f.violate("registration shape = %s query=%q body=%q", c.method, c.query, c.body)
		}
		if got := c.header.Get("x-jd-key"); got != appapi.AppKeyID {
			f.violate("registration x-jd-key = %q, want %q", got, appapi.AppKeyID)
		}
		if c.header.Get("x-jd-device") != "" {
			f.violate("registration carried x-jd-device")
		}
		if c.header.Get("authorization") != "" {
			f.violate("registration carried authorization")
		}
		if !verifyV2(c, appapi.Device{ID: appapi.AppKeyID, Secret: appapi.AppKey}) {
			_, _ = w.Write([]byte(`{"success":0,"action":"InvalidSignature","message":"bad registration signature","data":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"` +
			f.deviceID + `","device_secret":"` + f.secret + `"}}`))
	case "/api/v1/lists/simple":
		if c.method != http.MethodGet {
			f.violate("lists method = %s, want GET", c.method)
		}
		if got := c.header.Get("authorization"); got != "" {
			f.violate("lists authorization = %q, want empty (anonymous read)", got)
		}
		if got := c.header.Get("accept-language"); got != "zh-CN" {
			f.violate("lists accept-language = %q, want zh-CN", got)
		}
		if got := c.header.Get("x-jd-device"); got != f.deviceID {
			f.violate("lists x-jd-device = %q, want %q", got, f.deviceID)
		}
		if !verifyV2(c, appapi.Device{ID: f.deviceID, Secret: f.secret}) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":0,"action":"InvalidSignature","message":"bad request signature","data":null}`))
			return
		}
		q, _ := url.ParseQuery(c.query)
		for _, key := range []string{
			"app_channel", "app_version", "app_version_number", "platform",
			"system_version", "device_model", "device_name", "device_uuid",
		} {
			if q.Get(key) == "" {
				f.violate("lists missing public param %q", key)
			}
		}

		f.mu.Lock()
		code, body := f.listsCode, f.listsBody
		listIDs := append([]string(nil), f.listIDs...)
		f.mu.Unlock()
		if body != "" {
			if code == 0 {
				code = http.StatusOK
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
			return
		}
		if q.Get("page") != "1" {
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[]}}`))
			return
		}
		var entries []string
		for i, id := range listIDs {
			entries = append(entries, fmt.Sprintf(`{"id":%q,"name":"list-%d","privacy":"open","is_default":false,"movies_count":1}`, id, i))
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[` + strings.Join(entries, ",") + `]}}`))
	case "/api/v2/tags":
		if c.method != http.MethodGet {
			f.violate("tags method = %s, want GET", c.method)
		}
		if got := c.header.Get("authorization"); got != "Bearer "+f.wantToken {
			_, _ = w.Write([]byte(`{"success":0,"action":"JWTVerificationError","message":"token invalid","data":null}`))
			return
		}
		if got := c.header.Get("accept-language"); got != "zh-CN" {
			f.violate("tags accept-language = %q, want zh-CN", got)
		}
		if got := c.header.Get("x-jd-device"); got != f.deviceID {
			f.violate("tags x-jd-device = %q, want %q", got, f.deviceID)
		}
		if !verifyV2(c, appapi.Device{ID: f.deviceID, Secret: f.secret}) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":0,"action":"InvalidSignature","message":"bad request signature","data":null}`))
			return
		}
		q, _ := url.ParseQuery(c.query)
		if got := q.Get("type"); got != "0" {
			f.violate("tags type = %q, want 0", got)
		}
		f.mu.Lock()
		tagsCode, tagsBody := f.tagsCode, f.tagsBody
		f.mu.Unlock()
		if tagsBody != "" {
			if tagsCode == 0 {
				tagsCode = http.StatusOK
			}
			w.WriteHeader(tagsCode)
			_, _ = w.Write([]byte(tagsBody))
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"tags":[]}}`))
	default:
		f.violate("unexpected request path %q", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func verifyV2(c recordedRequest, device appapi.Device) bool {
	digest := sha256.Sum256([]byte(c.body))
	msg := strings.Join([]string{
		appapi.SignatureVersion,
		c.method,
		c.path,
		c.query,
		hex.EncodeToString(digest[:]),
		c.header.Get("x-jd-ts"),
		c.header.Get("x-jd-nonce"),
		device.ID,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(device.Secret))
	_, _ = mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil)) == c.header.Get("x-jd-sign")
}

func parseLogLines(raw string) []map[string]any {
	var logs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err == nil {
			logs = append(logs, obj)
		}
	}
	return logs
}

type recordedLogin struct {
	mu   sync.Mutex
	form url.Values
}

func newFakeQBTLoginOK(t *testing.T) (*recordedLogin, *httptest.Server) {
	t.Helper()
	rec := &recordedLogin{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/auth/login" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		rec.mu.Lock()
		rec.form = r.PostForm
		rec.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "startup-session"})
		_, _ = w.Write([]byte("Ok."))
	}))
	t.Cleanup(srv.Close)
	return rec, srv
}

func requireNoViolations(t *testing.T, f *fakeJavDB) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range f.violations {
		t.Error(v)
	}
}

func TestStartupTokenRejectedExitsOneBeforePostgresWait(t *testing.T) {
	f, srv := newFakeJavDB(t, "good-token", "k4EVE4")

	env := map[string]string{
		"JW_JAVDB_TOKEN":  "bad-token",
		"JW_DATABASE_URL": "postgres://postgres@127.0.0.1:1/app?sslmode=disable&connect_timeout=1",
	}
	start := time.Now()
	code, raw, logs := runBinaryWithJavDB(t, srv, validConfig, env)
	elapsed := time.Since(start)

	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("startup waited %s; JavDB check must run before the Postgres budget", elapsed)
	}
	if !hasErrorLog(logs, "JW_JAVDB_TOKEN", "JWTVerificationError") {
		t.Errorf("missing token error log; output:\n%s", raw)
	}
	found := false
	for _, log := range logs {
		if log["level"] == "error" && log["error_code"] == appapi.CodeAuth && log["permanent"] == true {
			found = true
		}
	}
	if !found {
		t.Errorf("missing auth/permanent classification; output:\n%s", raw)
	}
	if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
		t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
	}
	requireNoViolations(t, f)

	f.mu.Lock()
	requests := append([]recordedRequest(nil), f.requests...)
	f.mu.Unlock()
	sawLists, sawTags := false, false
	for _, req := range requests {
		switch req.path {
		case "/api/v1/lists/simple":
			sawLists = true
		case "/api/v2/tags":
			sawTags = req.method == http.MethodGet && req.header.Get("authorization") == "Bearer bad-token"
		}
	}
	if !sawLists {
		t.Error("startup did not call anonymous lists probe")
	}
	if !sawTags {
		t.Error("startup did not call token-required tags probe with Authorization: Bearer bad-token")
	}
}

func TestStartupTagVocabularyTransientFailureStillStarts(t *testing.T) {
	f, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	f.tagsCode = http.StatusBadGateway
	f.tagsBody = "bad gateway"
	_, qbtSrv := newFakeQBTLoginOK(t)
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": testDSN,
	}
	raw, logs := runBinaryStartupOK(t, srv, qbtSrv.URL, validConfig, env)
	requireNoViolations(t, f)
	warned := false
	for _, log := range logs {
		if log["level"] == "warn" && log["field"] == "javdb.tag_vocabulary" {
			warned = true
		}
	}
	if !warned {
		t.Errorf("missing tag vocabulary warn log; output:\n%s", raw)
	}
}

func TestStartupListIDMissingExitsOneNamingIDAndCount(t *testing.T) {
	f, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4", "R9r77")

	config := strings.Replace(validConfig, "list_id: k4EVE4", "list_id: missingID", 1)
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": "postgres://postgres@127.0.0.1:1/app?sslmode=disable&connect_timeout=1",
	}
	start := time.Now()
	code, raw, logs := runBinaryWithJavDB(t, srv, config, env)
	elapsed := time.Since(start)

	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("startup waited %s; missing list_id must fail before Postgres", elapsed)
	}
	if !hasErrorLog(logs, "javdb.list_id", "missingID") {
		t.Errorf("missing list_id error naming id; output:\n%s", raw)
	}
	if !hasErrorLog(logs, "javdb.list_id", "2") {
		t.Errorf("missing list_id error naming upstream list count; output:\n%s", raw)
	}
	if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
		t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
	}
	requireNoViolations(t, f)
}

func TestStartupJavDBPermanentAndTransientClassification(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		permanent bool
	}{
		{
			name:      "invalid signature is permanent",
			status:    http.StatusBadRequest,
			body:      `{"success":0,"action":"InvalidSignature","message":"bad sign","data":null}`,
			permanent: true,
		},
		{
			name:      "upgrade required is permanent",
			status:    http.StatusOK,
			body:      `{"success":0,"action":"UpgradeRequired","message":"update app","data":null}`,
			permanent: true,
		},
		{
			name:      "upstream 502 is transient",
			status:    http.StatusBadGateway,
			body:      `not an envelope`,
			permanent: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeJavDB(t, "token-secret-value")
			f.listsCode = tc.status
			f.listsBody = tc.body

			env := map[string]string{
				"JW_JAVDB_TOKEN":  "token-secret-value",
				"JW_DATABASE_URL": "postgres://postgres@127.0.0.1:1/app?sslmode=disable&connect_timeout=1",
			}
			start := time.Now()
			code, raw, logs := runBinaryWithJavDB(t, srv, validConfig, env)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
			}
			if elapsed := time.Since(start); elapsed >= 1*time.Second {
				t.Fatalf("startup waited %s; JavDB failure must precede Postgres", elapsed)
			}
			found := false
			for _, log := range logs {
				if log["level"] == "error" && log["error_code"] == appapi.CodeProtocol {
					if perm, ok := log["permanent"].(bool); ok && perm == tc.permanent {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("missing protocol/permanent=%v classification; output:\n%s", tc.permanent, raw)
			}
			requireNoViolations(t, f)
		})
	}
}

func TestStartupJavDBProbeUsesSignedV2Requests(t *testing.T) {
	f, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	_, qbtSrv := newFakeQBTLoginOK(t)
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": testDSN,
	}
	runBinaryStartupOK(t, srv, qbtSrv.URL, validConfig, env)
	requireNoViolations(t, f)

	f.mu.Lock()
	requests := append([]recordedRequest(nil), f.requests...)
	f.mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want 4 (register + list page 1 + empty page 2 + tags)", len(requests))
	}
	if requests[0].method != http.MethodPost || requests[0].path != "/api/v2/devices" {
		t.Errorf("first request = %s %s", requests[0].method, requests[0].path)
	}
	if requests[1].method != http.MethodGet || requests[1].path != "/api/v1/lists/simple" {
		t.Errorf("second request = %s %s", requests[1].method, requests[1].path)
	}
	for _, header := range []string{"x-jd-ts", "x-jd-nonce", "x-jd-sign", "x-jd-device"} {
		if requests[1].header.Get(header) == "" {
			t.Errorf("lists request missing %s", header)
		}
	}
	if got := requests[1].header.Get("authorization"); got != "" {
		t.Errorf("authorization = %q, want empty", got)
	}
	if got := requests[1].header.Get("accept-language"); got != "zh-CN" {
		t.Errorf("accept-language = %q, want zh-CN", got)
	}
	if requests[3].method != http.MethodGet || requests[3].path != "/api/v2/tags" {
		t.Errorf("fourth request = %s %s", requests[3].method, requests[3].path)
	}
	if got := requests[3].header.Get("authorization"); got != "Bearer token-secret-value" {
		t.Errorf("tags authorization = %q, want Bearer token-secret-value", got)
	}
	for _, header := range []string{"x-jd-ts", "x-jd-nonce", "x-jd-sign", "x-jd-device"} {
		if requests[3].header.Get(header) == "" {
			t.Errorf("tags request missing %s", header)
		}
	}
	if q, _ := url.ParseQuery(requests[3].query); q.Get("type") != "0" {
		t.Errorf("tags type = %q, want 0", q.Get("type"))
	}
}

func TestStartupQBTLoginFailureExitsOne(t *testing.T) {
	f, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	qbtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = w.Write([]byte("Fails."))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(qbtSrv.Close)

	code, raw, logs := runBinaryWithJavDBAndQBT(t, srv, qbtSrv.URL, validConfig, validEnv())
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if !hasErrorLog(logs, "qbt", "") {
		t.Errorf("missing qbt login error log; output:\n%s", raw)
	}
	if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
		t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
	}
	requireNoViolations(t, f)
}

func TestStartupQBTLoginUsesConfiguredCredentials(t *testing.T) {
	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	rec, qbtSrv := newFakeQBTLoginOK(t)

	config := strings.Replace(validConfig, "qbt:\n  url: http://qbittorrent.example:8082\n",
		"qbt:\n  url: http://qbittorrent.example:8082\n  username: admin\n", 1)
	env := validEnv()
	env["JW_QBT_PASSWORD"] = "qbt-secret-value"
	raw, _ := runBinaryStartupOK(t, srv, qbtSrv.URL, config, env)
	rec.mu.Lock()
	form := rec.form
	rec.mu.Unlock()
	if form.Get("username") != "admin" || form.Get("password") != "qbt-secret-value" {
		t.Fatalf("login form = %v, want configured username and password", form)
	}
	if strings.Contains(raw, "qbt-secret-value") {
		t.Errorf("qbt password leaked into logs:\n%s", raw)
	}
}

func TestRuntimeServesMetricsOnConfiguredPort(t *testing.T) {
	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	_, qbtSrv := newFakeQBTLoginOK(t)

	config := `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
loop:
  poll: 0
  subscription: 0
http:
  metrics_listen: "127.0.0.1:0"
`
	env := validEnv()
	env["JW_JAVDB_HOST"] = srv.URL
	path := writeConfig(t, editConfig(t, config, map[string]map[string]string{
		"qbt": {"url": qbtSrv.URL},
	}))
	p := startBinary(t, []string{"-config", path}, env)
	addr := waitForStarted(t, p)

	for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
		if path == "/metrics" {
			continue
		}
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, resp.StatusCode)
		}
	}

	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
	}
	for _, name := range []string{
		"jw_mteam_configured", "jw_loop_last_success_timestamp_seconds",
		"jw_loop_iterations_total", "jw_paused", "jw_dry_run",
		"jw_upstream_requests_total", "jw_add_pending_count",
		"jw_add_pending_oldest_age_seconds", "jw_handoffs_total",
		"jw_skipped_total", "jw_screen_vocabulary_ok",
		"jw_list_items_waiting_for_magnet", "jw_list_removals_pending",
	} {
		if !strings.Contains(string(body), name) {
			t.Errorf("/metrics missing %q", name)
		}
	}
	p.stop()
}

func TestStartupWithoutMTeamWarnsOnceAndReportsMetricZero(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		mteamKey bool
	}{
		{name: "missing env key and default enabled", config: validConfig},
		{name: "enabled but missing env key", config: validConfig + "mteam:\n  enabled: true\n"},
		{name: "explicitly disabled without env key", config: validConfig + "mteam:\n  enabled: false\n"},
		{name: "explicitly disabled with env key", config: validConfig + "mteam:\n  enabled: false\n", mteamKey: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			if tc.mteamKey {
				env["JW_MTEAM_API_KEY"] = "mteam-secret-value"
			}
			metricsText, raw, logs := startupBinaryMetrics(t, tc.config, env)
			if !strings.Contains(metricsText, "jw_mteam_configured 0\n") {
				t.Errorf("jw_mteam_configured metric missing 0:\n%s", metricsText)
			}
			warns := 0
			for _, line := range logs {
				if line["level"] == "warn" {
					warns++
					if line["mteam_configured"] != false {
						t.Errorf("warn mteam_configured = %v, want false", line["mteam_configured"])
					}
					if line["dry_run"] != false {
						t.Errorf("warn dry_run = %v, want false", line["dry_run"])
					}
				}
			}
			if warns != 1 {
				t.Errorf("warn count = %d, want exactly 1; output:\n%s", warns, raw)
			}
		})
	}
}

func TestStartupWithMTeamConfiguresMetricAndClient(t *testing.T) {
	cases := []struct {
		name   string
		config string
	}{
		{name: "default enabled", config: validConfig},
		{name: "explicitly enabled", config: validConfig + "mteam:\n  enabled: true\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			env["JW_MTEAM_API_KEY"] = "mteam-secret-value"
			metricsText, raw, logs := startupBinaryMetrics(t, tc.config, env)
			if !strings.Contains(metricsText, "jw_mteam_configured 1\n") {
				t.Errorf("jw_mteam_configured metric missing 1:\n%s", metricsText)
			}
			if strings.Contains(raw, "mteam-secret-value") {
				t.Errorf("M-Team api key leaked into startup logs:\n%s", raw)
			}
			for _, line := range logs {
				if line["level"] == "warn" {
					t.Errorf("unexpected warn with M-Team configured: %v", line)
				}
			}
		})
	}
}
