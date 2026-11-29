//go:build unix

package release

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// Workers are optional SSH build machines. The coordinator always
// initiates the connection, sends a git bundle of the pinned commit and
// the build environment (never signing identities or local config), runs
// the app's build task there and copies the artifacts back, re-hashing
// them locally. Workers never allocate versions, sign or publish.

var (
	commitPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	workDirPattern = regexp.MustCompile(`^/[A-Za-z0-9._/+-]*$`)
)

// sshOpts keep every connection non-interactive and bounded.
var sshOpts = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}

// planTargets decides where each target builds. Workers are probed
// (read-only) only when a target would actually use them.
func (r *Runner) planTargets(ctx context.Context, rep *Report) error {
	rep.plan = map[string]*contract.Worker{}
	probed := map[string]error{}
	load := map[string]int{}
	var selfContained *bool
	for _, t := range r.App.Targets {
		foreign := t.ValidateTask != "" && !r.nativeHost(t)
		runs := t.RunsOn()
		if runs == "local" || (runs == "any" && !r.UseWorkers) {
			switch {
			case foreign && runs == "any":
				rep.problem("target %s: runtime validation needs a %s/%s host; the coordinator is %s/%s (pass --workers to use a capable worker)", t.ID, t.OS, t.Arch, r.HostOS, r.HostArch)
			case foreign:
				rep.problem("target %s: runtime validation needs a %s/%s host; the coordinator is %s/%s", t.ID, t.OS, t.Arch, r.HostOS, r.HostArch)
			case runs == "any":
				rep.Notes = append(rep.Notes, fmt.Sprintf("target %s: building on the coordinator", t.ID))
			}
			continue
		}
		if selfContained == nil {
			subs, err := r.Repo.Submodules(ctx, rep.Commit)
			if err != nil {
				return err
			}
			ok := len(subs) == 0 && !r.Repo.UsesLFS(ctx, rep.Commit)
			selfContained = &ok
		}
		w, why := r.pickWorker(ctx, t, *selfContained, probed, load)
		switch {
		case w != nil:
			rep.plan[t.ID] = w
			load[w.Name]++
			rep.Notes = append(rep.Notes, fmt.Sprintf("target %s: building on worker %s", t.ID, w.Name))
		case runs == "worker":
			rep.problem("target %s: requires a worker; %s", t.ID, why)
		case foreign:
			rep.problem("target %s: runtime validation needs a %s/%s host; the coordinator is %s/%s and %s", t.ID, t.OS, t.Arch, r.HostOS, r.HostArch, why)
		default:
			rep.Notes = append(rep.Notes, fmt.Sprintf("target %s: building on the coordinator (%s)", t.ID, why))
		}
	}
	return nil
}

// pickWorker returns the least-loaded reachable worker that can build t,
// or nil and the reason none can.
func (r *Runner) pickWorker(ctx context.Context, t contract.Target, selfContained bool, probed map[string]error, load map[string]int) (*contract.Worker, string) {
	var capable []*contract.Worker
	for i := range r.Local.Workers {
		if w := &r.Local.Workers[i]; w.CanBuild(t) {
			capable = append(capable, w)
		}
	}
	if len(capable) == 0 {
		need := append([]string{t.OS, t.Arch}, t.Requires...)
		return nil, "no enabled worker has " + strings.Join(need, ", ")
	}
	if !selfContained {
		return nil, "worker builds currently require a self-contained repository (no submodules or LFS)"
	}
	var best *contract.Worker
	var down []string
	for _, w := range capable {
		if _, done := probed[w.Name]; !done {
			probed[w.Name] = r.probe(ctx, *w)
		}
		if err := probed[w.Name]; err != nil {
			down = append(down, w.Name+": "+err.Error())
			continue
		}
		if best == nil || load[w.Name] < load[best.Name] {
			best = w
		}
	}
	if best == nil {
		return nil, "no capable worker is reachable (" + strings.Join(down, "; ") + ")"
	}
	return best, ""
}

// probe checks, read-only, that the worker accepts a non-interactive
// connection.
func (r *Runner) probe(ctx context.Context, w contract.Worker) error {
	if strings.HasPrefix(w.SSH, "-") {
		return fmt.Errorf("ssh destination must not start with '-'")
	}
	if !workDirPattern.MatchString(w.WorkDir) {
		return fmt.Errorf("work_dir must contain only A-Z a-z 0-9 . _ / + - characters")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	if err := r.ssh(ctx, w, "true", io.Discard, &stderr); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			line, _, _ := strings.Cut(msg, "\n")
			return fmt.Errorf("unreachable: %s", line)
		}
		return fmt.Errorf("unreachable: %v", err)
	}
	return nil
}

// buildRemote builds t on worker w from a bundle of the manifest's commit
// and collects its artifacts. The worker's name goes only to the private
// build log; the manifest records builder "worker".
func (r *Runner) buildRemote(ctx context.Context, m *contract.Manifest, t contract.Target, w contract.Worker) (contract.TargetResult, error) {
	res := contract.TargetResult{ID: t.ID, Builder: "worker", Status: "failed"}
	logName := "build-" + t.ID + ".log"
	logPath := filepath.Join(r.logDir(m.Version), logName)
	if err := os.MkdirAll(r.logDir(m.Version), 0o700); err != nil {
		return res, err
	}
	logf, err := os.Create(logPath)
	if err != nil {
		return res, err
	}
	defer func() { _ = logf.Close() }()
	local := filepath.Join(r.workDir(m.Version), "build-"+t.ID)
	if err := os.RemoveAll(local); err != nil {
		return res, err
	}
	if err := os.MkdirAll(filepath.Join(local, "out"), 0o700); err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(local) }()

	arts, err := r.remoteBuild(ctx, m, t, w, local, logf)
	if err != nil {
		fmt.Fprintf(logf, "reltool: %v\n", err)
		return res, fmt.Errorf("target %s: worker build failed (see %s): %w", t.ID, logPath, err)
	}
	res.Artifacts, res.Status = arts, "succeeded"
	return res, nil
}

func (r *Runner) remoteBuild(ctx context.Context, m *contract.Manifest, t contract.Target, w contract.Worker, local string, logf io.Writer) ([]contract.Artifact, error) {
	if !commitPattern.MatchString(m.Source.Commit) {
		return nil, fmt.Errorf("invalid commit %q", m.Source.Commit)
	}
	ids, err := encode(m)
	if err != nil {
		return nil, err
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}
	dir := path.Join(w.WorkDir, fmt.Sprintf("%s-%s-%s-%s", m.App, m.Version, t.ID, hex.EncodeToString(suffix)))
	if !workDirPattern.MatchString(dir) {
		return nil, fmt.Errorf("unsafe remote directory %q", dir)
	}
	fmt.Fprintf(logf, "reltool: building %s on worker %s in %s\n", t.ID, w.Name, dir)
	r.logf("reltool: running task %s on a worker", t.BuildTask)

	// Pin the exact inputs: a bundle of the commit, verified by tree.
	ref := "refs/reltool/" + m.Version + "/" + t.ID
	bundle := filepath.Join(local, "source.bundle")
	r.wtMu.Lock()
	err = r.Repo.Bundle(ctx, bundle, m.Source.Commit, ref)
	r.wtMu.Unlock()
	if err != nil {
		return nil, err
	}
	// Owned cleanup: remove only the directory this run created.
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := r.remote(cctx, w, "rm -rf -- "+shellQuote(dir), logf, logf); err != nil {
			fmt.Fprintf(logf, "reltool: remote cleanup of %s failed: %v\n", dir, err)
		}
	}()
	if err := r.remote(ctx, w, "mkdir -p -- "+shellQuote(dir+"/out")+" "+shellQuote(dir+"/tmp"), logf, logf); err != nil {
		return nil, fmt.Errorf("creating the remote run directory: %w", err)
	}
	if err := r.scp(ctx, bundle, w.SSH+":"+dir+"/source.bundle", logf); err != nil {
		return nil, fmt.Errorf("copying the source bundle: %w", err)
	}
	var tree bytes.Buffer
	checkout := "set -e; cd " + shellQuote(dir) + "; git init -q src; cd src; git fetch -q ../source.bundle " + shellQuote(ref) +
		"; git -c advice.detachedHead=false checkout -q --detach " + m.Source.Commit + "; git rev-parse 'HEAD^{tree}'"
	if err := r.remote(ctx, w, checkout, &tree, logf); err != nil {
		return nil, fmt.Errorf("checking out the source: %w", err)
	}
	if got := strings.TrimSpace(tree.String()); got != m.Source.Tree {
		return nil, fmt.Errorf("worker checkout tree %s does not match manifest %s", got, m.Source.Tree)
	}

	// Same environment as a coordinator build, with remote directories.
	env := append(ids.Env(),
		"RELEASE_OUT="+dir+"/out",
		"RELEASE_TARGET="+t.ID,
		"RELEASE_OS="+t.OS,
		"RELEASE_ARCH="+t.Arch,
		"RELEASE_MIN_OS="+t.MinOS,
		"TMPDIR="+dir+"/tmp",
	)
	runTask := func(task string, log io.Writer) error {
		return r.remote(ctx, w, "cd "+shellQuote(dir+"/src")+" && "+envCommand(env)+" "+w.TaskCommand()+" "+shellQuote(task), log, log)
	}
	if err := runTask(t.BuildTask, logf); err != nil {
		return nil, fmt.Errorf("task %s: %w", t.BuildTask, err)
	}
	if t.ValidateTask != "" {
		vlog := filepath.Join(r.logDir(m.Version), "validate-"+t.ID+".log")
		vf, err := os.Create(vlog)
		if err != nil {
			return nil, err
		}
		err = runTask(t.ValidateTask, vf)
		_ = vf.Close()
		if err != nil {
			return nil, fmt.Errorf("validation task %s failed (see %s): %w", t.ValidateTask, vlog, err)
		}
	}

	// Collect: the exact declared set, regular files, hashed on both ends.
	out := dir + "/out"
	var listing bytes.Buffer
	if err := r.remote(ctx, w, "ls -A "+shellQuote(out), &listing, logf); err != nil {
		return nil, fmt.Errorf("listing RELEASE_OUT: %w", err)
	}
	want := expected(m, t)
	if err := checkOutput(want, strings.Fields(listing.String())); err != nil {
		return nil, err
	}
	sums, err := r.remoteSums(ctx, w, out, want, logf)
	if err != nil {
		return nil, err
	}
	for name := range want {
		if err := r.scp(ctx, w.SSH+":"+out+"/"+name, filepath.Join(local, "out", name), logf); err != nil {
			return nil, fmt.Errorf("copying %s: %w", name, err)
		}
	}
	return r.collect(m, t, filepath.Join(local, "out"), sums)
}

// remoteSums requires every wanted artifact to be a regular file on the
// worker and returns its SHA-256 as computed there.
func (r *Runner) remoteSums(ctx context.Context, w contract.Worker, out string, want map[string]string, logf io.Writer) (map[string]string, error) {
	var files []string
	for name := range want {
		files = append(files, shellQuote("./"+name))
	}
	list := strings.Join(files, " ")
	script := "cd " + shellQuote(out) + " || exit 1\n" +
		"for f in " + list + "; do if [ -L \"$f\" ] || [ ! -f \"$f\" ]; then echo \"irregular $f\"; exit 0; fi; done\n" +
		"if command -v sha256sum >/dev/null 2>&1; then sha256sum " + list + "; else shasum -a 256 " + list + "; fi"
	var stdout bytes.Buffer
	if err := r.remote(ctx, w, script, &stdout, logf); err != nil {
		return nil, fmt.Errorf("hashing artifacts on the worker: %w", err)
	}
	sums := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		name := strings.TrimPrefix(f[1], "./")
		if f[0] == "irregular" {
			return nil, fmt.Errorf("artifact %s is not a regular file", name)
		}
		sums[name] = f[0]
	}
	for name := range want {
		if len(sums[name]) != 64 {
			return nil, fmt.Errorf("artifact %s: no SHA-256 from the worker", name)
		}
	}
	return sums, nil
}

// ssh runs one remote command on w. Stdin is empty.
func (r *Runner) ssh(ctx context.Context, w contract.Worker, remote string, stdout, stderr io.Writer) error {
	args := append(append([]string{}, sshOpts...), w.SSH, remote)
	cmd := exec.CommandContext(ctx, r.SSHExe, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// remote runs a POSIX sh script on w, independent of the login shell.
func (r *Runner) remote(ctx context.Context, w contract.Worker, script string, stdout, stderr io.Writer) error {
	return r.ssh(ctx, w, "sh -c "+shellQuote(script), stdout, stderr)
}

// scp copies one file; either side may be host:path.
func (r *Runner) scp(ctx context.Context, from, to string, logf io.Writer) error {
	args := append(append([]string{"-q"}, sshOpts...), from, to)
	cmd := exec.CommandContext(ctx, r.SCPExe, args...)
	cmd.Stdout, cmd.Stderr = logf, logf
	return cmd.Run()
}

// shellQuote quotes s as a single POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// envCommand returns "env 'K=V' ..." so the following command runs with
// exactly these additional variables, whatever their values contain.
func envCommand(env []string) string {
	parts := []string{"env"}
	for _, kv := range env {
		parts = append(parts, shellQuote(kv))
	}
	return strings.Join(parts, " ")
}
