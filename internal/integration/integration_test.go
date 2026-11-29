//go:build integration

// Package integration runs a synthetic consumer through the documented
// Taskfile interface with real Go Task and the pinned installer.
package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alexcatdad/release-tools/internal/contract"
)

var gitEnv = []string{
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
	"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
	"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.test",
}

func sh(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), gitEnv...), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func must(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	out, err := sh(t, dir, env, args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func copyTree(t *testing.T, srcRoot string, files []string, dst string) {
	t.Helper()
	for _, f := range files {
		fi, err := os.Stat(filepath.Join(srcRoot, f))
		if os.IsNotExist(err) || (err == nil && fi.IsDir()) {
			continue // deleted in the working tree, or a nested repository
		}
		data, err := os.ReadFile(filepath.Join(srcRoot, f))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, fi.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConsumerTaskfileLifecycle(t *testing.T) {
	repoRoot, _ := filepath.Abs("../..")
	tmp := t.TempDir()

	// Pinned Go Task from tools/go.mod.
	taskExe := filepath.Join(tmp, "bin", "task")
	must(t, repoRoot, nil, "go", "build", "-modfile=tools/go.mod", "-o", taskExe, "github.com/go-task/task/v3/cmd/task")

	// A tagged copy of the current release-tools source, as a consumer's
	// side-by-side checkout would be.
	toolsSrc := filepath.Join(tmp, "release-tools")
	files := strings.Fields(must(t, repoRoot, nil, "git", "ls-files", "-co", "--exclude-standard"))
	copyTree(t, repoRoot, files, toolsSrc)
	must(t, toolsSrc, nil, "git", "init", "-q", "-b", "main")
	must(t, toolsSrc, nil, "git", "add", "-A")
	must(t, toolsSrc, nil, "git", "commit", "-q", "-m", "snapshot")
	must(t, toolsSrc, nil, "git", "tag", "v0.0.0-test")
	toolsCommit := must(t, toolsSrc, nil, "git", "rev-parse", "HEAD")

	// The synthetic app.
	app := filepath.Join(tmp, "fixture")
	copyTree(t, filepath.Join(repoRoot, "testdata/fixture-app"), []string{"Taskfile.yml", "release.json", "content.txt"}, app)
	must(t, app, nil, "git", "init", "-q", "-b", "main")
	must(t, app, nil, "git", "add", "-A")
	must(t, app, nil, "git", "commit", "-q", "-m", "fixture v1")

	stateDir := filepath.Join(tmp, "state")
	local := filepath.Join(tmp, "config.json")
	cfg := `{"schema":"release-tools/local/v1","coordinator":"coordinator-test","state_dir":"` + stateDir + `","limits":{"max_parallel":2,"min_free_disk_mb":0}}`
	if err := os.WriteFile(local, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"XDG_CACHE_HOME=" + filepath.Join(tmp, "cache"),
		"FIXTURE_RELTOOL_TAG=v0.0.0-test",
		"FIXTURE_RELTOOL_COMMIT=" + toolsCommit,
		"FIXTURE_RELTOOL_SRC=" + toolsSrc,
	}
	task := func(fail bool, name string, extra ...string) (string, error) {
		e := env
		if fail {
			e = append(e, "FIXTURE_FAIL_CHECK=1")
		}
		argv := append([]string{taskExe, name, "--"}, extra...)
		return sh(t, app, e, append(argv, "--local", local)...)
	}

	// Read-only preflight installs the pinned tool and previews .1.
	out, err := task(false, "release:check")
	if err != nil {
		t.Fatalf("release:check: %v\n%s", err, out)
	}
	first := regexp.MustCompile(`version\s+(\d{4}\.\d{2}\.\d{2}\.1)\n`).FindStringSubmatch(out)
	if first == nil || !strings.Contains(out, "ready") {
		t.Fatalf("release:check output:\n%s", out)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatal("release:check wrote state")
	}
	bin := filepath.Join(tmp, "cache", "release-tools", toolsCommit, "reltool")
	if v := must(t, app, nil, bin, "version"); !strings.Contains(v, "v0.0.0-test ("+toolsCommit+")") {
		t.Fatalf("installed tool identity: %s", v)
	}

	// A failed check leaves the reservation pending; resume completes it
	// with the same version.
	if out, err := task(true, "release:prepare"); err == nil {
		t.Fatalf("prepare with failing check succeeded:\n%s", out)
	}
	if out, err := task(false, "release:resume"); err != nil || !strings.Contains(out, first[1]+": signed") {
		t.Fatalf("release:resume: %v\n%s", err, out)
	}
	m := readManifest(t, stateDir, first[1])
	if m.Source.Commit != must(t, app, nil, "git", "rev-parse", "HEAD") || len(m.Targets) != 2 {
		t.Fatalf("manifest: %+v", m)
	}

	// Update: abandon is the only finish available before publication;
	// the next commit gets the next counter.
	if out, err := task(false, "release:abandon", first[1]); err != nil {
		t.Fatalf("abandon: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(app, "content.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, app, nil, "git", "commit", "-qam", "fixture v2")
	second := strings.TrimSuffix(first[1], "1") + "2"
	if out, err := task(false, "release:prepare"); err != nil || !strings.Contains(out, second+": signed") {
		t.Fatalf("second prepare: %v\n%s", err, out)
	}
}

func readManifest(t *testing.T, stateDir, version string) *contract.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "fixture", "runs", version, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m contract.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}
