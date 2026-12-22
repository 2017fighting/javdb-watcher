package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/2017fighting/javdb-watcher/internal/storetest"
)

var binaryPath, testDSN string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "javdb-watcher-test-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	binaryPath = filepath.Join(dir, "javdb-watcher")
	cmd := exec.Command("go", "build", "-tags", "testhooks", "-o", binaryPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build binary: %v\n%s", err, out)
		os.Exit(1)
	}
	cleanup, dsn, err := storetest.NewSchemaRaw()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testDSN = dsn
	code := m.Run()
	cleanup()
	os.Exit(code)
}

const validConfig = `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func binaryEnv(env map[string]string) []string {
	out := []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func cloneEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	return out
}

func runBinary(t *testing.T, configPath string, env map[string]string) (int, string, []map[string]any) {
	t.Helper()
	cmd := exec.Command(binaryPath, "-config", configPath)
	cmd.Env = binaryEnv(env)
	out, err := cmd.CombinedOutput()
	code := exitCodeOf(err)
	if err != nil && code < 0 {
		t.Fatalf("run binary: %v", err)
	}
	return code, string(out), parseLogLines(string(out))
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

type binaryProcess struct {
	t       *testing.T
	cmd     *exec.Cmd
	out     *lockedBuffer
	done    chan struct{}
	mu      sync.Mutex
	waitErr error
}

func startBinary(t *testing.T, args []string, env map[string]string) *binaryProcess {
	t.Helper()
	cmd := exec.Command(binaryPath, args...)
	cmd.Env = binaryEnv(env)
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start binary: %v", err)
	}
	p := &binaryProcess{t: t, cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.done)
	}()
	t.Cleanup(func() {
		if !p.alive() {
			return
		}
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

func (p *binaryProcess) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *binaryProcess) waitExit(timeout time.Duration) (int, string) {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		<-p.done
		p.t.Fatalf("binary did not exit within %s; output:\n%s", timeout, p.out.String())
	}
	p.mu.Lock()
	err := p.waitErr
	p.mu.Unlock()
	return exitCodeOf(err), p.out.String()
}

func (p *binaryProcess) stop() string {
	p.t.Helper()
	if p.alive() {
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			p.t.Fatalf("signal binary: %v", err)
		}
	}
	code, raw := p.waitExit(5 * time.Second)
	if code != 0 {
		p.t.Fatalf("binary exit code after SIGTERM = %d, want 0; output:\n%s", code, raw)
	}
	return raw
}

func waitFor(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		<-ticker.C
	}
}

func waitForStarted(t *testing.T, p *binaryProcess) string {
	t.Helper()
	var addr string
	waitFor(t, 10*time.Second, "binary startup", func() bool {
		if !p.alive() {
			code, raw := p.waitExit(time.Second)
			t.Fatalf("binary exited before startup completed (code %d):\n%s", code, raw)
		}
		for _, log := range parseLogLines(p.out.String()) {
			if log["level"] != "info" {
				continue
			}
			if v, ok := log["metrics_listen"].(string); ok && v != "" {
				addr = v
				return true
			}
		}
		return false
	})
	if addr == "" {
		t.Fatalf("started log missing metrics_listen; output:\n%s", p.out.String())
	}
	return addr
}

func waitForMetrics(t *testing.T, addr string, desc string, cond func(string) bool) string {
	t.Helper()
	var lastBody string
	var lastErr error
	deadline := time.Now().Add(10 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				lastBody = string(body)
				if cond(lastBody) {
					return lastBody
				}
			}
			lastErr = readErr
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last error: %v; last metrics:\n%s", desc, lastErr, lastBody)
		}
		<-ticker.C
	}
}

func ensureConfigMapping(root *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			n := root.Content[i+1]
			if n.Kind != yaml.MappingNode {
				n.Kind = yaml.MappingNode
				n.Tag = "!!map"
				n.Value = ""
				n.Content = nil
			}
			return n
		}
	}
	section := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, section)
	return section
}

func setConfigScalar(section *yaml.Node, key, value string) {
	for i := 0; i+1 < len(section.Content); i += 2 {
		if section.Content[i].Value == key {
			n := section.Content[i+1]
			n.Kind = yaml.ScalarNode
			n.Tag = "!!str"
			n.Value = value
			n.Content = nil
			n.Style = 0
			return
		}
	}
	section.Content = append(section.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

func editConfig(t *testing.T, content string, edits map[string]map[string]string) string {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("parse config for rewrite: %v\n%s", err, content)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatalf("config root is not a mapping:\n%s", content)
	}
	for section, values := range edits {
		sec := ensureConfigMapping(doc.Content[0], section)
		for key, value := range values {
			setConfigScalar(sec, key, value)
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		t.Fatalf("encode rewritten config: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close rewritten config encoder: %v", err)
	}
	return buf.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func startupConfig(t *testing.T, content, qbtURL string) (string, string) {
	t.Helper()
	addr := freeAddr(t)
	edits := map[string]map[string]string{
		"loop": {"poll": "0", "subscription": "0"},
		"http": {"metrics_listen": addr},
	}
	if qbtURL != "" {
		edits["qbt"] = map[string]string{"url": qbtURL}
	}
	return editConfig(t, content, edits), addr
}

func waitForMetricsReady(t *testing.T, p *binaryProcess, addr string) {
	t.Helper()
	waitFor(t, 10*time.Second, "binary /metrics endpoint", func() bool {
		if !p.alive() {
			code, raw := p.waitExit(time.Second)
			t.Fatalf("binary exited before /metrics served (code %d):\n%s", code, raw)
		}
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

func runBinaryWithJavDB(t *testing.T, srv *httptest.Server, config string, env map[string]string) (int, string, []map[string]any) {
	t.Helper()
	_, qbtSrv := newFakeQBTLoginOK(t)
	return runBinaryWithJavDBAndQBT(t, srv, qbtSrv.URL, config, env)
}

func runBinaryWithJavDBAndQBT(t *testing.T, srv *httptest.Server, qbtURL, config string, env map[string]string) (int, string, []map[string]any) {
	t.Helper()
	envCopy := cloneEnv(env)
	envCopy["JW_JAVDB_HOST"] = srv.URL
	cfg, _ := startupConfig(t, config, qbtURL)
	path := writeConfig(t, cfg)
	return runBinary(t, path, envCopy)
}

func runBinaryStartupOK(t *testing.T, srv *httptest.Server, qbtURL, config string, env map[string]string) (string, []map[string]any) {
	t.Helper()
	envCopy := cloneEnv(env)
	envCopy["JW_JAVDB_HOST"] = srv.URL
	cfg, addr := startupConfig(t, config, qbtURL)
	path := writeConfig(t, cfg)
	p := startBinary(t, []string{"-config", path}, envCopy)
	waitForMetricsReady(t, p, addr)
	raw := p.stop()
	return raw, parseLogLines(raw)
}

func startupBinaryMetrics(t *testing.T, config string, env map[string]string) (string, string, []map[string]any) {
	t.Helper()
	_, javdbSrv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	_, qbtSrv := newFakeQBTLoginOK(t)
	envCopy := cloneEnv(env)
	envCopy["JW_JAVDB_HOST"] = javdbSrv.URL
	cfg, addr := startupConfig(t, config, qbtSrv.URL)
	path := writeConfig(t, cfg)
	p := startBinary(t, []string{"-config", path}, envCopy)
	waitForMetricsReady(t, p, addr)
	metricsText := scrapeMetrics(t, addr)
	raw := p.stop()
	return metricsText, raw, parseLogLines(raw)
}

func validEnv() map[string]string {
	return map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": testDSN,
	}
}

func TestMissingRequiredEnvRefusesStart(t *testing.T) {
	cases := []struct {
		name        string
		remove      []string
		wantFields  []string
		wantInvalid int
	}{
		{
			name:        "missing token",
			remove:      []string{"JW_JAVDB_TOKEN"},
			wantFields:  []string{"JW_JAVDB_TOKEN"},
			wantInvalid: 1,
		},
		{
			name:        "missing database url",
			remove:      []string{"JW_DATABASE_URL"},
			wantFields:  []string{"JW_DATABASE_URL"},
			wantInvalid: 1,
		},
		{
			name:        "missing both",
			remove:      []string{"JW_JAVDB_TOKEN", "JW_DATABASE_URL"},
			wantFields:  []string{"JW_JAVDB_TOKEN", "JW_DATABASE_URL"},
			wantInvalid: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			for _, key := range tc.remove {
				delete(env, key)
			}
			path := writeConfig(t, validConfig)
			code, raw, logs := runBinary(t, path, env)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
			}
			for _, field := range tc.wantFields {
				found := false
				for _, log := range logs {
					if log["level"] == "error" && log["field"] == field && log["reason"] != "" {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("missing error log with field %q; output:\n%s", field, raw)
				}
			}
			last := logs[len(logs)-1]
			if got := int(last["invalid"].(float64)); got != tc.wantInvalid {
				t.Errorf("summary invalid = %d, want %d; output:\n%s", got, tc.wantInvalid, raw)
			}
		})
	}
}

func hasErrorLog(logs []map[string]any, field, reasonSubstr string) bool {
	for _, log := range logs {
		if log["level"] != "error" || log["field"] != field {
			continue
		}
		reason, _ := log["reason"].(string)
		if reasonSubstr == "" || strings.Contains(reason, reasonSubstr) {
			return true
		}
	}
	return false
}

func TestUnknownYAMLFieldRefusesStart(t *testing.T) {
	config := `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
  savepath: /media/downloads/completed/av
`
	code, raw, logs := runBinary(t, writeConfig(t, config), validEnv())
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if !hasErrorLog(logs, "qbt.savepath", "unknown field: qbt.savepath") {
		t.Errorf("missing unknown-field error for qbt.savepath; output:\n%s", raw)
	}
	if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
		t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
	}
}

func TestSecretKeyInYAMLRefusesStart(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		field string
	}{
		{
			name: "token under javdb",
			extra: `javdb:
  list_id: k4EVE4
  token: leaked-secret
qbt:
  url: http://qbittorrent.example:8082
`,
			field: "javdb.token",
		},
		{
			name: "password under qbt",
			extra: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
  password: leaked-secret
`,
			field: "qbt.password",
		},
		{
			name: "api_key under mteam",
			extra: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
mteam:
  api_key: leaked-secret
`,
			field: "mteam.api_key",
		},
		{
			name: "database_url at root",
			extra: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
database_url: leaked-secret
`,
			field: "database_url",
		},
		{
			name: "dsn at root",
			extra: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
dsn: leaked-secret
`,
			field: "dsn",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, raw, logs := runBinary(t, writeConfig(t, tc.extra), validEnv())
			if code != 1 {
				t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
			}
			if !hasErrorLog(logs, tc.field, "") {
				t.Errorf("missing secret-key error for %s; output:\n%s", tc.field, raw)
			}
			if strings.Contains(raw, "leaked-secret") {
				t.Errorf("secret value leaked into logs:\n%s", raw)
			}
			if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
				t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
			}
		})
	}
}

func yamlWith(base, replacement string) string {
	return strings.Replace(base, "qbt:\n  url: http://qbittorrent.example:8082\n", replacement, 1)
}

func TestConfigValidationBoundaries(t *testing.T) {
	long32 := strings.Repeat("a", 32)
	long33 := strings.Repeat("a", 33)
	cases := []struct {
		name      string
		config    string
		valid     bool
		wantField string
	}{
		{
			name: "valid minimal defaults",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
`,
			valid: true,
		},
		{
			name: "valid full schema",
			config: `javdb:
  list_id: k4EVE4
subscriptions:
  - id: EvkJ
    note: 佳苗るか
qbt:
  url: https://qbittorrent.example:8443
  username: admin
  category: jav
mteam:
  enabled: true
loop:
  poll: 15m
  subscription: 1h
  max_per_round: 10
http:
  metrics_listen: ":9108"
log:
  level: debug
  format: json
`,
			valid: true,
		},
		{
			name: "list_id length 1",
			config: `javdb:
  list_id: a
qbt:
  url: http://h:8082
`,
			valid: true,
		},
		{
			name:   "list_id length 32",
			config: fmt.Sprintf("javdb:\n  list_id: %s\nqbt:\n  url: http://h:8082\n", long32),
			valid:  true,
		},
		{
			name:      "list_id length 33",
			config:    fmt.Sprintf("javdb:\n  list_id: %s\nqbt:\n  url: http://h:8082\n", long33),
			wantField: "javdb.list_id",
		},
		{
			name: "list_id empty",
			config: `javdb:
  list_id: ""
qbt:
  url: http://h:8082
`,
			wantField: "javdb.list_id",
		},
		{
			name: "list_id bad character",
			config: `javdb:
  list_id: bad.id
qbt:
  url: http://h:8082
`,
			wantField: "javdb.list_id",
		},
		{
			name:   "subscription id length 32",
			config: fmt.Sprintf("javdb:\n  list_id: k4EVE4\nsubscriptions:\n  - id: %s\nqbt:\n  url: http://h:8082\n", long32),
			valid:  true,
		},
		{
			name: "subscription missing id",
			config: `javdb:
  list_id: k4EVE4
subscriptions:
  - note: 无名
qbt:
  url: http://h:8082
`,
			wantField: "subscriptions[0].id",
		},
		{
			name: "subscription id invalid character",
			config: `javdb:
  list_id: k4EVE4
subscriptions:
  - id: bad.id
qbt:
  url: http://h:8082
`,
			wantField: "subscriptions[0].id",
		},
		{
			name:      "subscription id length 33",
			config:    fmt.Sprintf("javdb:\n  list_id: k4EVE4\nsubscriptions:\n  - id: %s\nqbt:\n  url: http://h:8082\n", long33),
			wantField: "subscriptions[0].id",
		},
		{
			name: "subscription duplicate id",
			config: `javdb:
  list_id: k4EVE4
subscriptions:
  - id: EvkJ
  - id: EvkJ
qbt:
  url: http://h:8082
`,
			wantField: "subscriptions[1].id",
		},
		{
			name: "qbt url bare host",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h
`,
			valid: true,
		},
		{
			name: "qbt url no scheme",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: qbittorrent.example:8082
`,
			wantField: "qbt.url",
		},
		{
			name: "qbt url wrong scheme",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: ftp://qbittorrent.example:8082
`,
			wantField: "qbt.url",
		},
		{
			name: "qbt url with path",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082/api
`,
			wantField: "qbt.url",
		},
		{
			name: "qbt url with trailing slash",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082/
`,
			wantField: "qbt.url",
		},
		{
			name: "qbt url with query",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082?x=1
`,
			wantField: "qbt.url",
		},
		{
			name: "qbt url missing",
			config: `javdb:
  list_id: k4EVE4
qbt:
  username: admin
`,
			wantField: "qbt.url",
		},
		{
			name: "category explicit jav",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
  category: jav
`,
			valid: true,
		},
		{
			name:   "category length 32 with allowed characters",
			config: fmt.Sprintf("javdb:\n  list_id: k4EVE4\nqbt:\n  url: http://h:8082\n  category: %s\n", strings.Repeat("A-z_1 ", 5)+"ab"),
			valid:  true,
		},
		{
			name: "category empty",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
  category: ""
`,
			wantField: "qbt.category",
		},
		{
			name:      "category length 33",
			config:    fmt.Sprintf("javdb:\n  list_id: k4EVE4\nqbt:\n  url: http://h:8082\n  category: %s\n", long33),
			wantField: "qbt.category",
		},
		{
			name: "category bad character",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
  category: bad/cat
`,
			wantField: "qbt.category",
		},
		{
			name: "log level debug",
			config: yamlWith(`javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
`, `qbt:
  url: http://qbittorrent.example:8082
log:
  level: debug
`),
			valid: true,
		},
		{
			name: "log level error",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
log:
  level: error
`,
			valid: true,
		},
		{
			name: "log level invalid",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
log:
  level: trace
`,
			wantField: "log.level",
		},
		{
			name: "log level uppercase rejected",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
log:
  level: INFO
`,
			wantField: "log.level",
		},
		{
			name: "log format text",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
log:
  format: text
`,
			valid: true,
		},
		{
			name: "log format invalid",
			config: `javdb:
  list_id: k4EVE4
qbt:
  url: http://h:8082
log:
  format: xml
`,
			wantField: "log.format",
		},
	}

	for _, field := range []string{"poll", "subscription"} {
		for _, tc := range []struct {
			value string
			valid bool
		}{
			{"0", true},
			{"0s", true},
			{"1m", true},
			{"24h", true},
			{"59s", false},
			{"24h1m", false},
			{"-1m", false},
			{"15", false},
		} {
			cases = append(cases, struct {
				name      string
				config    string
				valid     bool
				wantField string
			}{
				name:      fmt.Sprintf("loop.%s=%s", field, tc.value),
				config:    fmt.Sprintf("javdb:\n  list_id: k4EVE4\nqbt:\n  url: http://h:8082\nloop:\n  %s: %s\n", field, tc.value),
				valid:     tc.valid,
				wantField: map[bool]string{false: "loop." + field}[tc.valid],
			})
		}
	}

	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"1", true},
		{"500", true},
		{"0", false},
		{"501", false},
		{"-1", false},
		{"abc", false},
	} {
		cases = append(cases, struct {
			name      string
			config    string
			valid     bool
			wantField string
		}{
			name:      fmt.Sprintf("loop.max_per_round=%s", tc.value),
			config:    fmt.Sprintf("javdb:\n  list_id: k4EVE4\nqbt:\n  url: http://h:8082\nloop:\n  max_per_round: %s\n", tc.value),
			valid:     tc.valid,
			wantField: map[bool]string{false: "loop.max_per_round"}[tc.valid],
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.valid {
				f, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4", "a", strings.Repeat("a", 32))
				_, qbtSrv := newFakeQBTLoginOK(t)
				raw, logs := runBinaryStartupOK(t, srv, qbtSrv.URL, tc.config, validEnv())
				requireNoViolations(t, f)
				for _, log := range logs {
					if log["level"] == "error" {
						t.Errorf("unexpected error log: %v\noutput:\n%s", log, raw)
					}
				}
				return
			}
			code, raw, logs := runBinary(t, writeConfig(t, tc.config), validEnv())
			if code != 1 {
				t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
			}
			if !hasErrorLog(logs, tc.wantField, "") {
				t.Errorf("missing error log with field %q; output:\n%s", tc.wantField, raw)
			}
			if got := int(logs[len(logs)-1]["invalid"].(float64)); got != 1 {
				t.Errorf("summary invalid = %d, want 1; output:\n%s", got, raw)
			}
		})
	}
}

func TestLogFormatDefaultsToJSONAndSwitchesToText(t *testing.T) {
	t.Run("default json", func(t *testing.T) {
		_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
		_, qbtSrv := newFakeQBTLoginOK(t)
		raw, logs := runBinaryStartupOK(t, srv, qbtSrv.URL, validConfig, validEnv())
		found := false
		for _, log := range logs {
			if log["level"] == "info" && log["log_level"] == "info" &&
				log["log_format"] == "json" && log["dry_run"] == false {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing JSON configuration loaded log; output:\n%s", raw)
		}
	})

	t.Run("text", func(t *testing.T) {
		config := validConfig + `log:
  format: text
`
		_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
		_, qbtSrv := newFakeQBTLoginOK(t)
		raw, _ := runBinaryStartupOK(t, srv, qbtSrv.URL, config, validEnv())
		if strings.HasPrefix(strings.TrimSpace(raw), "{") {
			t.Fatalf("text format logged JSON:\n%s", raw)
		}
		for _, want := range []string{"level=info", "log_format=text", "log_level=info", "dry_run=false"} {
			if !strings.Contains(raw, want) {
				t.Errorf("output missing %q:\n%s", want, raw)
			}
		}
	})

	t.Run("text on rejection", func(t *testing.T) {
		config := `javdb:
  list_id: k4EVE4
qbt:
  url: ftp://qbittorrent.example:8082
log:
  format: text
`
		code, raw, _ := runBinary(t, writeConfig(t, config), validEnv())
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "{") {
			t.Fatalf("text format logged JSON:\n%s", raw)
		}
		for _, want := range []string{"level=error", "field=qbt.url", "invalid=1"} {
			if !strings.Contains(raw, want) {
				t.Errorf("output missing %q:\n%s", want, raw)
			}
		}
	})
}

func TestSecretsNeverAppearInLogs(t *testing.T) {
	env := map[string]string{
		"JW_JAVDB_TOKEN":   "token-secret-value",
		"JW_DATABASE_URL":  testDSN,
		"JW_QBT_PASSWORD":  "qbt-secret-value",
		"JW_MTEAM_API_KEY": "mteam-secret-value",
	}
	secrets := []string{"token-secret-value", "qbt-secret-value", "mteam-secret-value", testDSN}
	if u, err := url.Parse(testDSN); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			secrets = append(secrets, pw)
		}
	}

	t.Run("successful startup", func(t *testing.T) {
		_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
		_, qbtSrv := newFakeQBTLoginOK(t)
		raw, _ := runBinaryStartupOK(t, srv, qbtSrv.URL, validConfig, env)
		for _, secret := range secrets {
			if strings.Contains(raw, secret) {
				t.Errorf("secret %q leaked into logs:\n%s", secret, raw)
			}
		}
	})

	t.Run("rejected startup", func(t *testing.T) {
		envMissingToken := map[string]string{
			"JW_DATABASE_URL":  "postgres://user:db-secret-value@db/javdb",
			"JW_QBT_PASSWORD":  env["JW_QBT_PASSWORD"],
			"JW_MTEAM_API_KEY": env["JW_MTEAM_API_KEY"],
		}
		code, raw, _ := runBinary(t, writeConfig(t, validConfig), envMissingToken)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
		}
		for _, secret := range append(secrets[:3], "db-secret-value") {
			if strings.Contains(raw, secret) {
				t.Errorf("secret %q leaked into logs:\n%s", secret, raw)
			}
		}
	})
}

func TestRunUnreachableExitsOneAfterBudget(t *testing.T) {
	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	start := time.Now()
	code, raw, _ := runBinaryWithJavDB(t, srv, validConfig, map[string]string{
		"JW_JAVDB_TOKEN":             "token-secret-value",
		"JW_DATABASE_URL":            "postgres://postgres@127.0.0.1:1/app?sslmode=disable&connect_timeout=1",
		"JW_DATABASE_CONNECT_BUDGET": "250ms",
	})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("exit took %s, want bounded ~250ms", elapsed)
	}
}

func TestRunSuccessReturnsZero(t *testing.T) {
	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	_, qbtSrv := newFakeQBTLoginOK(t)
	raw, _ := runBinaryStartupOK(t, srv, qbtSrv.URL, validConfig, validEnv())
	if strings.TrimSpace(raw) == "" {
		t.Fatal("binary produced no output")
	}
}

func TestRunMigrationFailureExitsOneWithoutRetry(t *testing.T) {
	admin, schema, dsn := storetest.NewSchema(t)
	if _, err := admin.Exec(context.Background(), fmt.Sprintf(`CREATE TABLE "%s".task (movie_id text PRIMARY KEY)`, schema)); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": dsn,
	}
	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	start := time.Now()
	code, raw, _ := runBinaryWithJavDB(t, srv, validConfig, env)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; output:\n%s", code, raw)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("migration failure retried: took %s", elapsed)
	}
}

func startDelayedProxy(t *testing.T, target string) (addr string, release func(), attempted <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var ready atomic.Bool
	attemptedCh := make(chan struct{})
	var attemptOnce sync.Once
	release = func() { ready.Store(true) }
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !ready.Load() {
				attemptOnce.Do(func() { close(attemptedCh) })
				_ = conn.Close()
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}(conn)
		}
	}()
	return ln.Addr().String(), release, attemptedCh
}

func TestBinaryRecoversWhenPostgresComesBackInsideWindow(t *testing.T) {
	admin, schema, dsn := storetest.NewSchema(t)
	baseCfg, err := pgxpool.ParseConfig(storetest.BaseDSN())
	if err != nil {
		t.Fatal(err)
	}
	target := net.JoinHostPort(baseCfg.ConnConfig.Host, strconv.Itoa(int(baseCfg.ConnConfig.Port)))
	proxyAddr, release, attempted := startDelayedProxy(t, target)

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = proxyAddr
	proxyDSN := u.String()

	_, srv := newFakeJavDB(t, "token-secret-value", "k4EVE4")
	_, qbtSrv := newFakeQBTLoginOK(t)
	env := map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": proxyDSN,
		"JW_JAVDB_HOST":   srv.URL,
	}
	cfg, addr := startupConfig(t, validConfig, qbtSrv.URL)
	path := writeConfig(t, cfg)
	p := startBinary(t, []string{"-config", path}, env)

	select {
	case <-attempted:
	case <-time.After(5 * time.Second):
		t.Fatal("binary never attempted Postgres startup connection")
	}
	release()
	waitForMetricsReady(t, p, addr)
	p.stop()
	var exists bool
	if err := admin.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = $1 AND table_name = 'task'
		)
	`, schema).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("task table missing after recovered startup")
	}
}
