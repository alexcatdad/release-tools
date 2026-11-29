//go:build unix

package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// fakeSSH stands in for ssh: it runs the remote command locally and
// ignores the host. FAKE_CHECKOUT swaps the commit the worker checks out.
const fakeSSH = `#!/bin/sh
while [ $# -gt 0 ]; do case $1 in -o) shift 2 ;; -*) shift ;; *) break ;; esac; done
shift
echo "$*" >> "$FAKE_SSH_LOG"
if [ -n "$FAKE_SSH_DOWN" ]; then echo "ssh: connect to host: Connection refused" >&2; exit 255; fi
cmd=$*
[ -n "$FAKE_CHECKOUT" ] && cmd=$(printf '%s' "$cmd" | sed "s/--detach [0-9a-f]\{40\}/--detach $FAKE_CHECKOUT/")
exec sh -c "$cmd"
`

// fakeSCP copies one file, stripping "host:". FAKE_SCP_CORRUPT alters
// files copied from the worker.
const fakeSCP = `#!/bin/sh
while [ $# -gt 0 ]; do case $1 in -o) shift 2 ;; -*) shift ;; *) break ;; esac; done
from=$1 to=$2 remote=
case $from in /*) ;; *:*) from=${from#*:}; remote=1 ;; esac
case $to in /*) ;; *:*) to=${to#*:} ;; esac
cp "$from" "$to" || exit 1
if [ -n "$remote" ] && [ -n "$FAKE_SCP_CORRUPT" ]; then printf x >> "$to"; fi
`

// addWorker configures a fake worker whose work_dir is a temp dir and
// returns that dir.
func (f *fixture) addWorker() string {
	t := f.t
	bin := filepath.Dir(f.runner.TaskExe)
	for name, body := range map[string]string{"ssh": fakeSSH, "scp": fakeSCP} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.runner.SSHExe, f.runner.SCPExe = filepath.Join(bin, "ssh"), filepath.Join(bin, "scp")
	t.Setenv("FAKE_SSH_LOG", filepath.Join(filepath.Dir(bin), "ssh.log"))
	t.Setenv("FAKE_SSH_DOWN", "")
	t.Setenv("FAKE_CHECKOUT", "")
	t.Setenv("FAKE_SCP_CORRUPT", "")
	workDir := t.TempDir()
	f.runner.Local.Workers = append(f.runner.Local.Workers, contract.Worker{
		Name: "fedora-worker", SSH: "builder@fedora.example.test", WorkDir: workDir,
		Task: f.runner.TaskExe, Capabilities: []string{"linux", "amd64", "arm64"}, MaxJobs: 2,
	})
	if err := f.runner.Local.Validate(); err != nil {
		t.Fatal(err)
	}
	return workDir
}

func builders(m *contract.Manifest) map[string]string {
	out := map[string]string{}
	for _, tr := range m.Targets {
		out[tr.ID] = tr.Builder
	}
	return out
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("%s not cleaned: %v", dir, entries)
	}
}

func TestWorkerTargetBuildsOnWorker(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[1].Runs = "worker"
	workDir := f.addWorker()
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if b := builders(m); b["linux-amd64"] != "worker" || b["darwin-arm64"] != "coordinator" {
		t.Fatalf("builders = %v", b)
	}
	a := m.Targets[1].Artifacts[0]
	p := filepath.Join(f.runner.artifactDir(m.Version), a.Name)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "v1\nlinux-amd64 2026.10.24.1 "+m.Source.Commit+" 2026.1024.1") {
		t.Fatalf("artifact content %q", data)
	}
	if sum, _, _ := hashFile(p); sum != a.SHA256 {
		t.Fatal("hash mismatch")
	}
	assertEmptyDir(t, workDir)
	assertEmptyDir(t, f.runner.workDir(m.Version))
	if refs := run(t, f.repo, "git", "for-each-ref", "refs/reltool"); refs != "" {
		t.Fatalf("temporary refs left: %s", refs)
	}
	raw, err := os.ReadFile(filepath.Join(f.runner.runDir(m.Version), "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "fedora") {
		t.Fatal("worker identity recorded in the manifest")
	}
	log, _ := os.ReadFile(filepath.Join(f.runner.logDir(m.Version), "build-linux-amd64.log"))
	if !strings.Contains(string(log), "fedora-worker") {
		t.Fatalf("private log does not name the worker:\n%s", log)
	}
}

func TestAnyTargetUsesWorkersOnlyWhenAsked(t *testing.T) {
	for _, use := range []bool{false, true} {
		f := newFixture(t)
		f.addWorker()
		f.runner.UseWorkers = use
		m, err := f.runner.Prepare(context.Background(), "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		want := map[bool]string{false: "coordinator", true: "worker"}[use]
		if b := builders(m); b["linux-amd64"] != want || b["darwin-arm64"] != "coordinator" {
			t.Fatalf("UseWorkers=%v: builders = %v", use, b)
		}
		_, err = os.Stat(os.Getenv("FAKE_SSH_LOG"))
		if contacted := err == nil; contacted != use {
			t.Fatalf("UseWorkers=%v: worker contacted = %v", use, contacted)
		}
	}
}

func TestRequiredWorkerUnavailable(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[1].Runs = "worker"
	f.addWorker()
	t.Setenv("FAKE_SSH_DOWN", "1")
	rep, err := f.runner.Check(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.Err(); err == nil || !strings.Contains(err.Error(), "linux-amd64: requires a worker; no capable worker is reachable") {
		t.Fatalf("got %v", err)
	}
}

func TestOptionalWorkerUnavailableFallsBack(t *testing.T) {
	f := newFixture(t)
	f.addWorker()
	f.runner.UseWorkers = true
	t.Setenv("FAKE_SSH_DOWN", "1")
	rep, err := f.runner.Check(context.Background(), "HEAD")
	if err != nil || rep.Err() != nil {
		t.Fatalf("check = %v, %v", rep.Err(), err)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "linux-amd64: building on the coordinator (no capable worker is reachable") {
		t.Fatalf("notes = %v", rep.Notes)
	}
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if b := builders(m); b["linux-amd64"] != "coordinator" {
		t.Fatalf("builders = %v", b)
	}
}

func TestWorkerWrongTreeFails(t *testing.T) {
	f := newFixture(t)
	first := run(t, f.repo, "git", "rev-parse", "HEAD")
	f.commit("content.txt", "v2\n")
	f.runner.App.Targets[1].Runs = "worker"
	workDir := f.addWorker()
	t.Setenv("FAKE_CHECKOUT", first)
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "does not match manifest") {
		t.Fatalf("got %v", err)
	}
	assertEmptyDir(t, workDir)
}

func TestWorkerTransferHashMismatchFails(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[1].Runs = "worker"
	workDir := f.addWorker()
	t.Setenv("FAKE_SCP_CORRUPT", "1")
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "transfer hash mismatch") {
		t.Fatalf("got %v", err)
	}
	assertEmptyDir(t, workDir)
}

func TestWorkerRejectsSubmodulesAndLFS(t *testing.T) {
	cases := map[string]func(f *fixture){
		"lfs": func(f *fixture) { f.commit(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n") },
		"submodule": func(f *fixture) {
			head := run(t, f.repo, "git", "rev-parse", "HEAD")
			run(t, f.repo, "git", "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/lib")
			run(t, f.repo, "git", "commit", "-q", "-m", "add submodule")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			mutate(f)
			f.runner.App.Targets[1].Runs = "worker"
			f.addWorker()
			rep, err := f.runner.Check(context.Background(), "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if err := rep.Err(); err == nil || !strings.Contains(err.Error(), "self-contained repository") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestWorkerMaxJobs(t *testing.T) {
	f := newFixture(t)
	f.runner.App.Targets[0] = contract.Target{ID: "linux-arm64", OS: "linux", Arch: "arm64", MinOS: "fedora-42",
		Runs: "worker", BuildTask: "build:linux-arm64",
		Artifacts: []contract.ArtifactSpec{{Name: "fixture-{version}-linux-arm64.zip", Kind: "zip"}}}
	f.runner.App.Targets[1].Runs = "worker"
	f.addWorker()
	f.runner.Local.Workers[0].MaxJobs = 1
	// The fake build holds this lock while it runs; a second concurrent
	// build on the worker fails.
	t.Setenv("FAKE_LOCK", filepath.Join(t.TempDir(), "lock"))
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if b := builders(m); b["linux-arm64"] != "worker" || b["linux-amd64"] != "worker" {
		t.Fatalf("builders = %v", b)
	}
}

func TestEnvCommandQuotesHostileValues(t *testing.T) {
	dir := t.TempDir()
	values := []string{"", "plain", "it's", `"double"`, "$(touch pwned)", "`touch pwned`", "a\nb", "; touch pwned #", `back\slash`, "'; touch pwned; '", "-n", "$HOME ${PATH}"}
	for _, v := range values {
		script := envCommand([]string{"V=" + v}) + " printenv V"
		// Directly, and wrapped again as remote() sends it over ssh.
		for _, sh := range []string{script, "sh -c " + shellQuote(script)} {
			cmd := exec.Command("sh", "-c", sh)
			cmd.Dir = dir
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("%q: %v", v, err)
			}
			if string(out) != v+"\n" {
				t.Fatalf("value %q came through as %q", v, out)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatal("a value was executed")
	}
}
