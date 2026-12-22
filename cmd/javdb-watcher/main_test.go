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
