//go:build unix

package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/gitx"
	"github.com/alexcatdad/release-tools/internal/state"
)

// lockfiles are dependency locks recorded in the manifest when present.
var lockfiles = map[string]bool{
	"go.sum": true, "package-lock.json": true, "npm-shrinkwrap.json": true,
	"bun.lock": true, "bun.lockb": true, "pnpm-lock.yaml": true, "yarn.lock": true,
	"Cargo.lock": true, "Package.resolved": true, "Gemfile.lock": true,
	"flake.lock": true, "uv.lock": true, "poetry.lock": true,
}

func (r *Runner) runDir(version string) string { return r.Store.RunDir(r.App.App, version) }
func (r *Runner) artifactDir(version string) string {
	return filepath.Join(r.runDir(version), "artifacts")
}
func (r *Runner) logDir(version string) string { return filepath.Join(r.runDir(version), "logs") }
func (r *Runner) workDir(version string) string {
	return filepath.Join(r.runDir(version), "work")
}

func (r *Runner) loadOrCreate(ctx context.Context, res contract.Reservation, tree string) (*contract.Manifest, error) {
	m, err := r.Store.LoadManifest(r.App.App, res.Version)
	if err == nil {
		if m.Source.Commit != res.Commit || m.Source.Tree != tree {
			return nil, fmt.Errorf("manifest %s is bound to %s, not %s", res.Version, m.Source.Commit, res.Commit)
		}
		if m.State == contract.StateAbandoned {
			return nil, fmt.Errorf("%s was abandoned", res.Version)
		}
		return m, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	src, err := r.source(ctx, res.Commit, tree)
	if err != nil {
		return nil, err
	}
	m = &contract.Manifest{
		Schema:     contract.ManifestSchema,
		App:        r.App.App,
		Repo:       r.App.Repo,
		Version:    res.Version,
		Tag:        "v" + res.Version,
		ReservedAt: res.ReservedAt,
		State:      "reserved",
		Provenance: "local",
		Tool:       contract.ToolInfo{Version: r.ToolVersion, Commit: r.ToolCommit},
		Source:     src,
		Toolchains: r.toolchains(ctx),
		Targets:    []contract.TargetResult{},
		Checks:     []contract.CheckResult{},
		Steps:      []contract.Step{},
	}
	return m, r.Store.SaveManifest(m)
}

func (r *Runner) source(ctx context.Context, commit, tree string) (contract.Source, error) {
	src := contract.Source{Commit: commit, Tree: tree, LFS: r.Repo.UsesLFS(ctx, commit), Locks: []contract.FileHash{}}
	var err error
	if src.Submodules, err = r.Repo.Submodules(ctx, commit); err != nil {
		return src, err
	}
	files, err := r.Repo.ListFiles(ctx, commit)
	if err != nil {
		return src, err
	}
	for _, f := range files {
		if !lockfiles[path.Base(f)] {
			continue
		}
		data, err := r.Repo.ReadFile(ctx, commit, f)
		if err != nil {
			return src, err
		}
		sum := sha256.Sum256(data)
		src.Locks = append(src.Locks, contract.FileHash{Path: f, SHA256: hex.EncodeToString(sum[:])})
	}
	for _, t := range r.App.Targets {
		src.TargetIDs = append(src.TargetIDs, t.ID)
	}
	return src, nil
}

// toolchains records the versions of tools that shape the build. App
// toolchains (Go, Xcode, Node...) are captured when present on PATH.
func (r *Runner) toolchains(ctx context.Context) []contract.Toolchain {
	probes := []struct {
		name, exe string
		args      []string
	}{
		{"git", "git", []string{"--version"}},
		{"task", r.TaskExe, []string{"--version"}},
		{"go", "go", []string{"env", "GOVERSION"}},
		{"xcodebuild", "xcodebuild", []string{"-version"}},
		{"swift", "swift", []string{"--version"}},
		{"node", "node", []string{"--version"}},
		{"bun", "bun", []string{"--version"}},
	}
	var out []contract.Toolchain
	for _, p := range probes {
		if _, err := exec.LookPath(p.exe); err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(cctx, p.exe, p.args...)
		cmd.Env = appTaskEnv(os.Environ())
		b, err := cmd.Output()
		cancel()
		if err != nil {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
		out = append(out, contract.Toolchain{Name: p.name, Version: line})
	}
	return out
}

// advance runs every outstanding step up to (and including) target state.
// Steps that already succeeded are skipped, so advance is safe to repeat.
func (r *Runner) advance(ctx context.Context, m *contract.Manifest, target string) error {
	lctx, cancel := context.WithTimeout(ctx, r.LockWait)
	runLock, err := state.Acquire(lctx, filepath.Join(r.runDir(m.Version), "run.lock"))
	cancel()
	if err != nil {
		return fmt.Errorf("%s is being processed by another run: %w", m.Version, err)
	}
	defer func() { _ = runLock.Release() }()

	stages := []struct {
		state string
		run   func(context.Context, *contract.Manifest) error
	}{
		{"built", r.stageBuild},
		{"signed", r.stageSign},
		{"staged", r.stageDraft},
		{"published", r.stagePublish},
		{"tap-updated", r.stageTap},
		{"done", func(context.Context, *contract.Manifest) error { return nil }},
	}
	for _, s := range stages {
		if contract.StateIndex(m.State) >= contract.StateIndex(target) {
			return nil
		}
		if contract.StateIndex(m.State) >= contract.StateIndex(s.state) {
			continue
		}
		if err := s.run(ctx, m); err != nil {
			return err
		}
		m.State = s.state
		if err := r.Store.SaveManifest(m); err != nil {
			return err
		}
		r.logf("reltool: %s %s", m.Version, s.state)
		if s.state == target {
			return nil
		}
	}
	return nil
}

// step runs fn once per manifest: a succeeded step is skipped, a failed
// one is retried. Every attempt is recorded.
func (r *Runner) step(m *contract.Manifest, name string, fn func() error) error {
	idx := -1
	for i, s := range m.Steps {
		if s.Name == name {
			if s.Status == "succeeded" {
				return nil
			}
			idx = i
		}
	}
	st := contract.Step{Name: name, Status: "running", Started: r.Now().UTC()}
	if idx < 0 {
		m.Steps = append(m.Steps, st)
		idx = len(m.Steps) - 1
	} else {
		m.Steps[idx] = st
	}
	if err := r.Store.SaveManifest(m); err != nil {
		return err
	}
	err := fn()
	done := r.Now().UTC()
	m.Steps[idx].Finished = &done
	m.Steps[idx].Status = "succeeded"
	if err != nil {
		m.Steps[idx].Status = "failed"
		m.Steps[idx].Error = err.Error()
	}
	if serr := r.Store.SaveManifest(m); serr != nil && err == nil {
		err = serr
	}
	return err
}

func (r *Runner) stageBuild(ctx context.Context, m *contract.Manifest) error {
	if err := r.step(m, "checks", func() error { return r.runChecks(ctx, m) }); err != nil {
		return err
	}
	// Builds run concurrently up to limits.max_parallel, and at most
	// max_jobs at a time per worker; manifest updates are serialized
	// through mu.
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs = make([]error, len(r.App.Targets))
		sem  = make(chan struct{}, max(1, r.Local.Limits.MaxParallel))
		wsem = map[string]chan struct{}{}
	)
	for _, w := range r.Local.Workers {
		wsem[w.Name] = make(chan struct{}, max(1, w.MaxJobs))
	}
	results := map[string]contract.TargetResult{}
	done := map[string]bool{} // read without mu: goroutines only write results
	for _, tr := range m.Targets {
		results[tr.ID] = tr
		done[tr.ID] = tr.Status == "succeeded"
	}
	for i, t := range r.App.Targets {
		if done[t.ID] {
			continue
		}
		wg.Add(1)
		go func(i int, t contract.Target) {
			defer wg.Done()
			if w := r.plan[t.ID]; w != nil {
				ws := wsem[w.Name]
				ws <- struct{}{}
				defer func() { <-ws }()
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := r.buildTarget(ctx, m, t)
			mu.Lock()
			defer mu.Unlock()
			results[t.ID] = res
			m.Targets = sortedResults(results)
			if serr := r.Store.SaveManifest(m); serr != nil && err == nil {
				err = serr
			}
			errs[i] = err
		}(i, t)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return nil
}

func sortedResults(results map[string]contract.TargetResult) []contract.TargetResult {
	out := make([]contract.TargetResult, 0, len(results))
	for _, tr := range results {
		out = append(out, tr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// worktree creates an isolated checkout of the manifest's commit under the
// run's work directory and returns it with a cleanup func that removes it.
func (r *Runner) worktree(ctx context.Context, m *contract.Manifest, name string) (string, func(), error) {
	base := filepath.Join(r.workDir(m.Version), name)
	if err := os.RemoveAll(base); err != nil { // leftovers from an interrupted attempt
		return "", nil, err
	}
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(filepath.Join(base, "tmp"), 0o700); err != nil {
		return "", nil, err
	}
	r.wtMu.Lock()
	_ = r.Repo.RemoveWorktree(ctx, src)
	err := r.Repo.AddWorktree(ctx, src, m.Source.Commit, m.Source.LFS)
	r.wtMu.Unlock()
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		r.wtMu.Lock()
		_ = r.Repo.RemoveWorktree(context.WithoutCancel(ctx), src)
		r.wtMu.Unlock()
		_ = os.RemoveAll(base)
		_ = os.Remove(r.workDir(m.Version)) // only succeeds once empty
	}
	if tree, err := (gitx.Repo{Dir: src}).Tree(ctx, "HEAD"); err != nil || tree != m.Source.Tree {
		cleanup()
		return "", nil, fmt.Errorf("worktree tree %s does not match manifest %s (%v)", tree, m.Source.Tree, err)
	}
	return base, cleanup, nil
}

func (r *Runner) runChecks(ctx context.Context, m *contract.Manifest) error {
	if len(r.App.Checks) == 0 {
		return nil
	}
	base, cleanup, err := r.worktree(ctx, m, "checks")
	if err != nil {
		return err
	}
	defer cleanup()
	m.Checks = m.Checks[:0]
	for _, task := range r.App.Checks {
		logName := "check-" + safeName(task) + ".log"
		err := r.task(ctx, m, base, task, logName, nil)
		cr := contract.CheckResult{Task: task, Status: "succeeded", Log: filepath.Join("logs", logName)}
		if err != nil {
			cr.Status = "failed"
		}
		m.Checks = append(m.Checks, cr)
		if err != nil {
			return fmt.Errorf("check %s failed (see %s): %w", task, filepath.Join(r.logDir(m.Version), logName), err)
		}
	}
	return nil
}

func (r *Runner) buildTarget(ctx context.Context, m *contract.Manifest, t contract.Target) (contract.TargetResult, error) {
	if w := r.plan[t.ID]; w != nil {
		return r.buildRemote(ctx, m, t, *w)
	}
	res := contract.TargetResult{ID: t.ID, Builder: "coordinator", Status: "failed"}
	base, cleanup, err := r.worktree(ctx, m, "build-"+t.ID)
	if err != nil {
		return res, err
	}
	defer cleanup()
	out := filepath.Join(base, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		return res, err
	}
	extra := []string{
		"RELEASE_OUT=" + out,
		"RELEASE_TARGET=" + t.ID,
		"RELEASE_OS=" + t.OS,
		"RELEASE_ARCH=" + t.Arch,
		"RELEASE_MIN_OS=" + t.MinOS,
	}
	logName := "build-" + t.ID + ".log"
	// Only the build task of a signed target sees the signing identity.
	if err := r.task(ctx, m, base, t.BuildTask, logName, slices.Concat(extra, r.signingEnv(t, base))); err != nil {
		return res, fmt.Errorf("target %s: build failed (see %s): %w", t.ID, filepath.Join(r.logDir(m.Version), logName), err)
	}
	if t.ValidateTask != "" {
		vlog := "validate-" + t.ID + ".log"
		if err := r.task(ctx, m, base, t.ValidateTask, vlog, extra); err != nil {
			return res, fmt.Errorf("target %s: validation failed (see %s): %w", t.ID, filepath.Join(r.logDir(m.Version), vlog), err)
		}
	}
	arts, err := r.collect(m, t, out, nil)
	if err != nil {
		return res, fmt.Errorf("target %s: %w", t.ID, err)
	}
	res.Artifacts, res.Status = arts, "succeeded"
	return res, nil
}

// expected maps the artifact file names a target must produce to their
// kinds.
func expected(m *contract.Manifest, t contract.Target) map[string]string {
	want := map[string]string{}
	for _, a := range t.Artifacts {
		want[strings.ReplaceAll(a.Name, "{version}", m.Version)] = a.Kind
	}
	return want
}

// checkOutput requires the names found in RELEASE_OUT to be exactly the
// declared artifacts.
func checkOutput(want map[string]string, names []string) error {
	got := map[string]bool{}
	for _, n := range names {
		if _, ok := want[n]; !ok {
			return fmt.Errorf("unexpected output %q in RELEASE_OUT", n)
		}
		got[n] = true
	}
	missing := []string{}
	for n := range want {
		if !got[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing artifact %s", strings.Join(missing, ", "))
	}
	return nil
}

// collect requires the build to have produced exactly the declared
// artifacts as regular files, hashes them and moves them into the run's
// artifact directory. When sums is set (worker builds), every local hash
// must equal the hash computed where the artifact was built.
func (r *Runner) collect(m *contract.Manifest, t contract.Target, out string, sums map[string]string) ([]contract.Artifact, error) {
	want := expected(m, t)
	entries, err := os.ReadDir(out)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if err := checkOutput(want, names); err != nil {
		return nil, err
	}
	dst := r.artifactDir(m.Version)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return nil, err
	}
	var arts []contract.Artifact
	for name, kind := range want {
		src := filepath.Join(out, name)
		fi, err := os.Lstat(src)
		if err != nil {
			return nil, fmt.Errorf("missing artifact %s", name)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("artifact %s is not a regular file", name)
		}
		sum, size, err := hashFile(src)
		if err != nil {
			return nil, err
		}
		if sums != nil && sums[name] != sum {
			return nil, fmt.Errorf("artifact %s: transfer hash mismatch (worker %q, coordinator %q)", name, sums[name], sum)
		}
		if err := os.Rename(src, filepath.Join(dst, name)); err != nil {
			return nil, err
		}
		arts = append(arts, contract.Artifact{Name: name, Kind: kind, Size: size, InputSHA256: sum, SHA256: sum})
	}
	sort.Slice(arts, func(i, j int) bool { return arts[i].Name < arts[j].Name })
	return arts, nil
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// task runs an app-owned Go Task in the worktree under base, with the
// reserved build identity in the environment and output captured to a
// log file in the run directory.
func (r *Runner) task(ctx context.Context, m *contract.Manifest, base, name, logName string, extra []string) error {
	ids, err := encode(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.logDir(m.Version), 0o700); err != nil {
		return err
	}
	logf, err := os.Create(filepath.Join(r.logDir(m.Version), logName))
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.CommandContext(ctx, r.TaskExe, name)
	cmd.Dir = filepath.Join(base, "src")
	cmd.Env = slices.Concat(appTaskEnv(os.Environ()), ids.Env(), extra, []string{"TMPDIR=" + filepath.Join(base, "tmp")})
	cmd.Stdout, cmd.Stderr = logf, logf
	r.logf("reltool: running task %s", name)
	return cmd.Run()
}

func safeName(s string) string {
	return strings.Map(func(c rune) rune {
		if c == '/' || c == ':' || c == ' ' {
			return '_'
		}
		return c
	}, s)
}
