//go:build unix

package release

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/gitx"
	"github.com/alexcatdad/release-tools/internal/state"
)

// fakeTask stands in for Go Task. Builds write an artifact whose content
// comes from a committed file, proving the build saw the selected commit.
const fakeTask = `#!/bin/sh
echo "$1" >> "$FAKE_TASK_LOG"
[ -n "$FAKE_ENV_DUMP" ] && { echo "== $1"; env; } >> "$FAKE_ENV_DUMP"
case "$1" in
--version) echo "Task version: v0.0.0-fake" ;;
check) [ "$FAKE_FAIL" != check ] ;;
build:*)
  t=${1#build:}
  [ "$FAKE_FAIL" = "$1" ] && exit 1
  if [ -n "$FAKE_LOCK" ]; then
    mkdir "$FAKE_LOCK" 2>/dev/null || { echo "overlapping builds" >&2; exit 9; }
    sleep 0.3
    rmdir "$FAKE_LOCK"
  fi
  ext=zip; [ "$t" = darwin-arm64 ] && ext=${FAKE_DARWIN_EXT:-zip}
  sig=${MACOS_SIGNING_IDENTITY:-none}; [ -n "$FAKE_UNSIGNED" ] && sig=none
  { cat content.txt; echo "$t $RELEASE_VERSION $RELEASE_COMMIT $MACOS_BUNDLE_VERSION"; echo "sig=$sig"; echo "ent=$MACOS_ENTITLEMENTS"; } > "$RELEASE_OUT/fixture-$RELEASE_VERSION-$t.$ext"
  [ -n "$FAKE_EXTRA" ] && touch "$RELEASE_OUT/stray.o"
  exit 0 ;;
validate:*) exit 0 ;;
deploy:*) echo "$RELEASE_VERSION $RELEASE_ARTIFACTS" > "$FAKE_DEPLOY_OUT" ;;
*) echo "unknown task $1" >&2; exit 2 ;;
esac
`

type fixture struct {
	t       *testing.T
	root    string
	repo    string
	taskLog string
	runner  *Runner
	now     time.Time
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{repo, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	taskExe := filepath.Join(bin, "task")
	if err := os.WriteFile(taskExe, []byte(fakeTask), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, repo, "git", "init", "-q", "-b", "main")
	f := &fixture{t: t, root: root, repo: repo, taskLog: filepath.Join(root, "task.log")}
	f.commit("content.txt", "v1\n")
	t.Setenv("FAKE_TASK_LOG", f.taskLog)
	t.Setenv("FAKE_FAIL", "")
	t.Setenv("FAKE_EXTRA", "")
	t.Setenv("FAKE_DARWIN_EXT", "")
	t.Setenv("FAKE_UNSIGNED", "")
	t.Setenv("MACOS_SIGNING_IDENTITY", "")
	t.Setenv("MACOS_ENTITLEMENTS", "")
	t.Setenv("FAKE_LOCK", "")
	t.Setenv("FAKE_ENV_DUMP", "")

	app := &contract.AppConfig{
		Schema: contract.AppSchema, App: "fixture", Repo: "example-org/fixture",
		Checks: []string{"check"},
		Targets: []contract.Target{
			{ID: "darwin-arm64", OS: "darwin", Arch: "arm64", MinOS: "14.0", BuildTask: "build:darwin-arm64",
				Artifacts: []contract.ArtifactSpec{{Name: "fixture-{version}-darwin-arm64.zip", Kind: "zip"}}},
			{ID: "linux-amd64", OS: "linux", Arch: "amd64", MinOS: "fedora-42", Runs: "any", BuildTask: "build:linux-amd64",
				Artifacts: []contract.ArtifactSpec{{Name: "fixture-{version}-linux-amd64.zip", Kind: "zip"}}},
		},
		Migration: &contract.Migration{Floor: "1.12.3"},
	}
	if err := app.Validate(); err != nil {
		t.Fatal(err)
	}
	local := &contract.LocalConfig{Schema: contract.LocalSchema, Coordinator: "coordinator-mac",
		Limits: contract.Limits{MaxParallel: 2}}
	f.now = time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC)
	f.runner = &Runner{
		App: app, Local: local,
		Store:   state.Store{Root: filepath.Join(root, "state"), Coordinator: local.Coordinator},
		Repo:    gitx.Repo{Dir: repo},
		TaskExe: taskExe, ToolVersion: "v0.0.0-test", ToolCommit: strings.Repeat("0", 40),
		Now: func() time.Time { return f.now }, HostOS: "darwin", HostArch: "arm64",
		LockWait: 2 * time.Second,
	}
	return f
}

func (f *fixture) commit(name, content string) string {
	if err := os.WriteFile(filepath.Join(f.repo, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	run(f.t, f.repo, "git", "add", "-A")
	run(f.t, f.repo, "git", "commit", "-q", "-m", "change "+name)
	return run(f.t, f.repo, "git", "rev-parse", "HEAD")
}

func (f *fixture) taskCalls() []string {
	data, _ := os.ReadFile(f.taskLog)
	return strings.Fields(string(data))
}

func count(xs []string, x string) int {
	n := 0
	for _, v := range xs {
		if v == x {
			n++
		}
	}
	return n
}

func TestFirstReleaseAndUpdate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m, err := f.runner.Prepare(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "2026.10.24.1" || m.State != "signed" || m.Provenance != "local" {
		t.Fatalf("manifest = %s %s %s", m.Version, m.State, m.Provenance)
	}
	if len(m.Targets) != 2 {
		t.Fatalf("targets = %+v", m.Targets)
	}
	for _, tr := range m.Targets {
		a := tr.Artifacts[0]
		data, err := os.ReadFile(filepath.Join(f.runner.artifactDir(m.Version), a.Name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), "v1\n"+tr.ID+" 2026.10.24.1 "+m.Source.Commit+" 2026.1024.1") {
			t.Fatalf("artifact %s content %q", a.Name, data)
		}
		if sum, _, _ := hashFile(filepath.Join(f.runner.artifactDir(m.Version), a.Name)); sum != a.SHA256 {
			t.Fatalf("hash mismatch for %s", a.Name)
		}
	}
	// Owned cleanup: no worktrees or work directories remain.
	if wt := run(t, f.repo, "git", "worktree", "list"); strings.Count(wt, "\n") != 0 {
		t.Fatalf("worktrees left behind:\n%s", wt)
	}
	if entries, _ := os.ReadDir(f.runner.workDir(m.Version)); len(entries) != 0 {
		t.Fatalf("work dir not cleaned: %v", entries)
	}

	// Repeating prepare for the same commit is a no-op.
	before := len(f.taskCalls())
	if m2, err := f.runner.Prepare(ctx, "HEAD"); err != nil || m2.Version != m.Version {
		t.Fatalf("repeat = %v, %v", m2, err)
	}
	if len(f.taskCalls()) != before {
		t.Fatal("repeat prepare re-ran tasks")
	}

	// A new commit is blocked until the pending version is finished.
	f.commit("content.txt", "v2\n")
	if _, err := f.runner.Prepare(ctx, "HEAD"); err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("pending not enforced: %v", err)
	}
	if err := f.runner.Store.Finish(ctx, "fixture", m.Version, "published"); err != nil {
		t.Fatal(err)
	}
	m3, err := f.runner.Prepare(ctx, "HEAD")
	if err != nil || m3.Version != "2026.10.24.2" {
		t.Fatalf("update = %+v, %v", m3, err)
	}
}

func TestBuildsSelectedCommitNotWorkingTree(t *testing.T) {
	f := newFixture(t)
	first := run(t, f.repo, "git", "rev-parse", "HEAD")
	f.commit("content.txt", "v2\n")
	m, err := f.runner.Prepare(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(f.runner.artifactDir(m.Version), "fixture-2026.10.24.1-darwin-arm64.zip"))
	if !strings.HasPrefix(string(data), "v1\n") || m.Source.Commit != first {
		t.Fatalf("built %q from %s, want v1 from %s", data, m.Source.Commit, first)
	}
}

func TestCheckIsReadOnlyAndRejectsDirtyTree(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "content.txt"), []byte("local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := f.runner.Check(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Err() == nil || !strings.Contains(rep.Err().Error(), "not clean") {
		t.Fatalf("dirty tree accepted: %+v", rep)
	}
	if rep.Version != "2026.10.24.1" {
		t.Fatalf("preview version = %q", rep.Version)
	}
	if _, err := os.Stat(f.runner.Store.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("check wrote state")
	}
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil {
		t.Fatal("prepare accepted a dirty tree")
	}
}

func TestFailedBuildResumesWithSameVersion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	t.Setenv("FAKE_FAIL", "build:linux-amd64")
	if _, err := f.runner.Prepare(ctx, "HEAD"); err == nil || !strings.Contains(err.Error(), "linux-amd64") {
		t.Fatalf("want build failure, got %v", err)
	}
	m, err := f.runner.Store.LoadManifest("fixture", "2026.10.24.1")
	if err != nil || m.State != "reserved" {
		t.Fatalf("after failure: %+v, %v", m, err)
	}
	if _, err := os.Stat(filepath.Join(f.runner.logDir(m.Version), "build-linux-amd64.log")); err != nil {
		t.Fatalf("build log missing: %v", err)
	}

	t.Setenv("FAKE_FAIL", "")
	f.now = f.now.AddDate(0, 1, 0) // even after month rollover
	m, err = f.runner.Resume(ctx)
	if err != nil || m.Version != "2026.10.24.1" || m.State != "signed" {
		t.Fatalf("resume = %+v, %v", m, err)
	}
	calls := f.taskCalls()
	if count(calls, "check") != 1 || count(calls, "build:darwin-arm64") != 1 || count(calls, "build:linux-amd64") != 2 {
		t.Fatalf("resume re-ran succeeded steps: %v", calls)
	}
}

func TestFailedCheckBlocksBuild(t *testing.T) {
	f := newFixture(t)
	t.Setenv("FAKE_FAIL", "check")
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "check check failed") {
		t.Fatalf("got %v", err)
	}
	if calls := f.taskCalls(); count(calls, "build:darwin-arm64") != 0 {
		t.Fatalf("built after failed check: %v", calls)
	}
}

func TestUnexpectedOutputFails(t *testing.T) {
	f := newFixture(t)
	t.Setenv("FAKE_EXTRA", "1")
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "unexpected output") {
		t.Fatalf("got %v", err)
	}
}

func TestMissingArtifactFails(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[0].Artifacts = append(f.runner.App.Targets[0].Artifacts,
		contract.ArtifactSpec{Name: "fixture-{version}.dmg", Kind: "dmg"})
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "missing artifact") {
		t.Fatalf("got %v", err)
	}
}

func TestPlacementProblems(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[1].Runs = "worker"
	f.runner.App.Targets[0].ValidateTask = "validate:darwin"
	f.runner.HostArch = "amd64"
	rep, err := f.runner.Check(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	msg := rep.Err().Error()
	for _, want := range []string{"linux-amd64: requires a worker", "darwin-arm64: runtime validation needs a darwin/arm64 host"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %s", want, msg)
		}
	}
}

func TestAbandon(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m, err := f.runner.Prepare(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runner.Abandon(ctx, m.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.runner.artifactDir(m.Version)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("artifacts kept after abandon")
	}
	m2, err := f.runner.Prepare(ctx, "HEAD")
	if err != nil || m2.Version != "2026.10.24.2" {
		t.Fatalf("after abandon = %+v, %v", m2, err)
	}
}

func TestOutputMentionsVersion(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	f.runner.Out = &out
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "fixture 2026.10.24.1") {
		t.Fatalf("output: %s", out.String())
	}
}
