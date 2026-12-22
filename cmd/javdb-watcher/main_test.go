package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var binaryPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "javdb-watcher-test-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	binaryPath = filepath.Join(dir, "javdb-watcher")
	cmd := exec.Command("go", "build", "-o", binaryPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build binary: %v\n%s", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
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

func runBinary(t *testing.T, configPath string, env map[string]string) (int, string, []map[string]any) {
	t.Helper()
	cmd := exec.Command(binaryPath, "-config", configPath)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run binary: %v", err)
		}
		code = exitErr.ExitCode()
	}
	var logs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err == nil {
			logs = append(logs, obj)
		}
	}
	return code, string(out), logs
}

func validEnv() map[string]string {
	return map[string]string{
		"JW_JAVDB_TOKEN":  "token-secret-value",
		"JW_DATABASE_URL": "postgres://user:db-secret-value@db/javdb",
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
