package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %s: %v", root, err)
	}
	return root
}

func readRepoFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

func TestDockerfileBuildsNonRootAlpineAmd64Image(t *testing.T) {
	root := repoRoot(t)
	content := readRepoFile(t, root, "Dockerfile")
	lines := strings.Split(content, "\n")

	lastFrom := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
			lastFrom = i
		}
	}
	if lastFrom < 0 {
		t.Fatal("Dockerfile has no FROM instruction")
	}
	finalStage := strings.Join(lines[lastFrom:], "\n")

	if !strings.Contains(lines[lastFrom], "alpine:") {
		t.Errorf("final stage base = %q, want alpine", strings.TrimSpace(lines[lastFrom]))
	}
	if !strings.Contains(lines[lastFrom], "--platform=linux/amd64") {
		t.Errorf("final stage does not pin linux/amd64: %q", strings.TrimSpace(lines[lastFrom]))
	}

	buildStage := strings.Join(lines[:lastFrom], "\n")
	if !strings.Contains(buildStage, "golang:") {
		t.Error("build stage does not use a golang image")
	}
	var buildRun string
	for _, line := range strings.Split(buildStage, "\n") {
		if strings.Contains(line, "go build") {
			buildRun = line
		}
	}
	for _, want := range []string{
		"CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "./cmd/javdb-watcher", "/out/javdb-watcher",
	} {
		if !strings.Contains(buildRun, want) {
			t.Errorf("build command %q missing %q", buildRun, want)
		}
	}
	if !strings.Contains(buildStage, "--platform=linux/amd64") {
		t.Error("build stage does not pin linux/amd64")
	}

	for _, want := range []string{"ca-certificates", "tzdata"} {
		if !strings.Contains(finalStage, want) {
			t.Errorf("final stage does not install %q", want)
		}
	}

	userLine := ""
	for _, line := range strings.Split(finalStage, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "USER ") {
			userLine = strings.TrimSpace(strings.TrimPrefix(trimmed, "USER "))
		}
	}
	if userLine == "" {
		t.Fatal("final stage has no USER instruction")
	}
	user := strings.Split(userLine, ":")[0]
	if user == "" || user == "root" || user == "0" {
		t.Errorf("final stage runs as root: USER %q", userLine)
	}

	if !strings.Contains(finalStage, "EXPOSE 9108") {
		t.Error("final stage does not EXPOSE 9108")
	}
	if !strings.Contains(finalStage, "COPY --from=build /out/javdb-watcher /usr/local/bin/javdb-watcher") {
		t.Error("final stage does not copy the single binary to /usr/local/bin/javdb-watcher")
	}
	if !strings.Contains(finalStage, `ENTRYPOINT ["/usr/local/bin/javdb-watcher"]`) {
		t.Error("final stage does not run the binary as entrypoint")
	}
}

type releaseWorkflow struct {
	On struct {
		Push struct {
			Tags []string `yaml:"tags"`
		} `yaml:"push"`
	} `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		Needs    any               `yaml:"needs"`
		Env      map[string]string `yaml:"env"`
		Services map[string]struct {
			Image   string            `yaml:"image"`
			Env     map[string]string `yaml:"env"`
			Ports   []string          `yaml:"ports"`
			Options string            `yaml:"options"`
		} `yaml:"services"`
		Steps []struct {
			ID   string         `yaml:"id"`
			Name string         `yaml:"name"`
			Run  string         `yaml:"run"`
			Uses string         `yaml:"uses"`
			With map[string]any `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func needsIncludes(needs any, want string) bool {
	switch v := needs.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func TestReleaseWorkflowGatesOnCheckLocalAndPublishesTags(t *testing.T) {
	root := repoRoot(t)
	raw := readRepoFile(t, root, ".github/workflows/release.yml")
	var wf releaseWorkflow
	if err := yaml.Unmarshal([]byte(raw), &wf); err != nil {
		t.Fatalf("parse release workflow: %v", err)
	}

	tagTriggered := false
	for _, pattern := range wf.On.Push.Tags {
		if pattern == "v*.*.*" {
			tagTriggered = true
		}
	}
	if !tagTriggered {
		t.Errorf("release workflow push.tags = %v, want a v*.*.* tag trigger", wf.On.Push.Tags)
	}

	checkJob, ok := wf.Jobs["check"]
	if !ok {
		t.Fatal("release workflow has no check job")
	}
	checkLocal := false
	for _, step := range checkJob.Steps {
		if strings.Contains(step.Run, "make check-local") {
			checkLocal = true
		}
	}
	if !checkLocal {
		t.Error("check job does not run make check-local")
	}
	pg, ok := checkJob.Services["postgres"]
	if !ok {
		t.Fatal("check job does not define a postgres service")
	}
	if !strings.HasPrefix(pg.Image, "postgres:18") {
		t.Errorf("check job postgres image = %q, want Postgres 18", pg.Image)
	}
	if pg.Env["POSTGRES_DB"] != "app" {
		t.Errorf("check job postgres POSTGRES_DB = %q, want app", pg.Env["POSTGRES_DB"])
	}
	if pg.Env["POSTGRES_HOST_AUTH_METHOD"] != "trust" {
		t.Errorf("check job postgres POSTGRES_HOST_AUTH_METHOD = %q, want trust", pg.Env["POSTGRES_HOST_AUTH_METHOD"])
	}
	portPublished := false
	for _, port := range pg.Ports {
		if port == "5433:5432" {
			portPublished = true
		}
	}
	if !portPublished {
		t.Errorf("check job postgres ports = %v, want 5433:5432", pg.Ports)
	}
	if !strings.Contains(pg.Options, "--health-cmd") {
		t.Errorf("check job postgres options = %q, want a health check", pg.Options)
	}
	if got := checkJob.Env["JW_TEST_DATABASE_URL"]; got != "postgres://postgres@127.0.0.1:5433/app?sslmode=disable" {
		t.Errorf("check job JW_TEST_DATABASE_URL = %q, want the postgres service DSN", got)
	}

	imageJob, ok := wf.Jobs["image"]
	if !ok {
		t.Fatal("release workflow has no image job")
	}
	if !needsIncludes(imageJob.Needs, "check") {
		t.Errorf("image job needs = %v, want check gate", imageJob.Needs)
	}

	var verify, computeTags, push, login bool
	for _, step := range imageJob.Steps {
		if strings.Contains(step.Run, "scripts/verify-image.sh") {
			verify = true
		}
		if step.ID == "tags" && strings.Contains(step.Run, "scripts/release-tags.sh") {
			computeTags = true
		}
		if strings.HasPrefix(step.Uses, "docker/build-push-action@") {
			push = true
			if got := step.With["platforms"]; got != "linux/amd64" {
				t.Errorf("build platforms = %v, want linux/amd64", got)
			}
			if got, ok := step.With["push"].(bool); !ok || !got {
				t.Errorf("build push = %v, want true", step.With["push"])
			}
			tags, _ := step.With["tags"].(string)
			if !strings.Contains(tags, "steps.tags.outputs.tags") {
				t.Errorf("build tags = %q, want computed tags from release-tags.sh", tags)
			}
		}
		if strings.HasPrefix(step.Uses, "docker/login-action@") {
			if got := step.With["registry"]; got == "ghcr.io" {
				login = true
			}
		}
	}
	if !verify {
		t.Error("image job does not run scripts/verify-image.sh before pushing")
	}
	if !computeTags {
		t.Error("image job does not compute tags with scripts/release-tags.sh")
	}
	if !push {
		t.Error("image job does not use docker/build-push-action")
	}
	if !login {
		t.Error("image job does not log in to ghcr.io")
	}
	if wf.Permissions["packages"] != "write" {
		t.Errorf("workflow permissions.packages = %q, want write", wf.Permissions["packages"])
	}
}

func TestReleaseTagsScriptPrintsFullPrecisionAndLatest(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, "scripts", "release-tags.sh")
	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("stat release-tags.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Error("scripts/release-tags.sh is not executable")
	}

	cases := []struct {
		name string
		tag  string
		want []string
		ok   bool
	}{
		{
			name: "stable release",
			tag:  "v1.2.3",
			want: []string{
				"ghcr.io/2017fighting/javdb-watcher:v1.2.3",
				"ghcr.io/2017fighting/javdb-watcher:latest",
			},
			ok: true,
		},
		{
			name: "prerelease has no latest",
			tag:  "v1.2.3-rc1",
			want: []string{"ghcr.io/2017fighting/javdb-watcher:v1.2.3-rc1"},
			ok:   true,
		},
		{name: "missing v prefix", tag: "1.2.3", ok: false},
		{name: "missing patch", tag: "v1.2", ok: false},
		{name: "extra component", tag: "v1.2.3.4", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", script, tc.tag)
			cmd.Dir = root
			out, err := cmd.Output()
			if tc.ok {
				if err != nil {
					t.Fatalf("release-tags.sh %s failed: %v", tc.tag, err)
				}
				got := strings.Split(strings.TrimSpace(string(out)), "\n")
				if len(got) != len(tc.want) {
					t.Fatalf("tags = %v, want %v", got, tc.want)
				}
				for i := range tc.want {
					if got[i] != tc.want[i] {
						t.Errorf("tag[%d] = %q, want %q", i, got[i], tc.want[i])
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("release-tags.sh %s succeeded with %q, want failure", tc.tag, out)
			}
			if strings.TrimSpace(string(out)) != "" {
				t.Errorf("invalid tag %s printed tags: %q", tc.tag, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || len(exitErr.Stderr) == 0 {
				t.Errorf("invalid tag %s produced no stderr error message: %v", tc.tag, err)
			}
		})
	}
}

func TestMakeCheckLocalRunsFmtVetRace(t *testing.T) {
	root := repoRoot(t)
	makefile := readRepoFile(t, root, "Makefile")
	if !strings.Contains(makefile, "check-local: vet test") {
		t.Error("check-local does not depend on vet and test")
	}
	if !strings.Contains(makefile, "gofmt") || !strings.Contains(makefile, "-l .") {
		t.Error("make check-local does not check gofmt")
	}
	if !strings.Contains(makefile, "test -race ./...") {
		t.Error("make check-local does not run go test -race")
	}
}

func TestVerifyImageScriptChecksNonRootAndMetrics(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, "scripts", "verify-image.sh")
	content := readRepoFile(t, root, "scripts/verify-image.sh")
	for _, want := range []string{
		"linux/amd64", "alpine-release", "id -u", "9108", "/metrics", "/proc/1/status",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("verify-image.sh missing %q", want)
		}
	}
	if out, err := exec.Command("bash", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("verify-image.sh syntax: %v\n%s", err, out)
	}

	mock := filepath.Join(root, "scripts", "verify-upstream.py")
	if _, err := os.Stat(mock); err != nil {
		t.Fatalf("stat verify-upstream.py: %v", err)
	}
	cmd := exec.Command("python3", "-c",
		"import ast, sys; ast.parse(open(sys.argv[1], encoding='utf-8').read())", mock)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("verify-upstream.py syntax: %v\n%s", err, out)
	}
}
