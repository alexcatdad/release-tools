//go:build unix

// Package release drives one app release on the coordinator: read-only
// preflight, version reservation, app-owned checks, builds pinned to a
// clean commit, macOS signature verification and notarization, and (in
// later stages) publication and the tap.
package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexcatdad/release-tools/internal/calver"
	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/gitx"
	"github.com/alexcatdad/release-tools/internal/state"
)

// Runner holds everything one release invocation needs. Zero-value
// fields are filled with production defaults by defaults().
type Runner struct {
	App         *contract.AppConfig
	Local       *contract.LocalConfig
	Store       state.Store
	Repo        gitx.Repo
	TaskExe     string // Go Task executable; Taskfiles pass {{.TASK_EXE}}
	ToolVersion string
	ToolCommit  string
	Out         io.Writer
	Now         func() time.Time
	HostOS      string
	HostArch    string
	LockWait    time.Duration
	Forge       Forge                    // release host API; default from App.Host (gh CLI or Forgejo REST)
	TapURL      func(repo string) string // default: clone with gh
	// Exec runs an external signing tool (codesign, xcrun, ditto, pkgutil,
	// tar) by name and returns its stdout.
	Exec       func(ctx context.Context, name string, args ...string) ([]byte, error)
	UseWorkers bool   // delegate runs: any targets to capable workers (opt-in per run)
	SSHExe     string // ssh client; default "ssh"
	SCPExe     string // scp client; default "scp"

	wtMu sync.Mutex                  // serializes git worktree add/remove on Repo
	plan map[string]*contract.Worker // target id -> worker; nil means the coordinator
}

func (r *Runner) defaults() {
	if r.TaskExe == "" {
		r.TaskExe = "task"
	}
	if r.Out == nil {
		r.Out = io.Discard
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.HostOS == "" {
		r.HostOS = runtime.GOOS
	}
	if r.HostArch == "" {
		r.HostArch = runtime.GOARCH
	}
	if r.LockWait == 0 {
		r.LockWait = 10 * time.Second
	}
	if r.Forge == nil {
		r.Forge = newForge(r.App)
	}
	if r.Exec == nil {
		r.Exec = execTool
	}
	if r.SSHExe == "" {
		r.SSHExe = "ssh"
	}
	if r.SCPExe == "" {
		r.SCPExe = "scp"
	}
}

func (r *Runner) logf(format string, args ...any) {
	fmt.Fprintf(r.Out, format+"\n", args...)
}

// Report is the result of the read-only preflight.
type Report struct {
	Commit   string
	Tree     string
	Version  string // next version, or the pending reservation being resumed
	Resuming bool
	Problems []string
	Notes    []string

	plan map[string]*contract.Worker // placement decided by the preflight
}

func (rep *Report) problem(format string, args ...any) {
	rep.Problems = append(rep.Problems, fmt.Sprintf(format, args...))
}

func (rep *Report) Err() error {
	if len(rep.Problems) == 0 {
		return nil
	}
	return fmt.Errorf("preflight failed:\n  - %s", strings.Join(rep.Problems, "\n  - "))
}

// Check runs the read-only preflight for rev. It never writes state,
// allocates a version, or contacts the release host.
func (r *Runner) Check(ctx context.Context, rev string) (*Report, error) {
	r.defaults()
	rep := &Report{}
	dirty, err := r.Repo.Dirty(ctx)
	if err != nil {
		return nil, err
	}
	if len(dirty) > 0 {
		rep.problem("working tree is not clean (%d paths, e.g. %q)", len(dirty), dirty[0])
	}
	if rep.Commit, err = r.Repo.Resolve(ctx, rev); err != nil {
		return nil, err
	}
	if rep.Tree, err = r.Repo.Tree(ctx, rep.Commit); err != nil {
		return nil, err
	}

	pending, err := r.Store.Pending(r.App.App)
	if err != nil {
		return nil, err
	}
	switch {
	case pending != nil && pending.Commit == rep.Commit:
		rep.Version, rep.Resuming = pending.Version, true
		rep.Notes = append(rep.Notes, "resuming reserved version "+pending.Version)
	case pending != nil:
		rep.problem("version %s is reserved for %s and unfinished; resume or abandon it first", pending.Version, pending.Commit)
	default:
		v, err := r.Store.Preview(r.App.App, r.App.Migration, r.Now())
		if err != nil {
			rep.problem("version allocation: %v", err)
		} else {
			rep.Version = v.String()
		}
	}

	if _, err := exec.LookPath(r.TaskExe); err != nil {
		rep.problem("task executable %q not found", r.TaskExe)
	}
	if err := r.planTargets(ctx, rep); err != nil {
		return nil, err
	}
	if s := r.App.Signing; s != nil && s.MacOS != nil {
		ls, ok := r.Local.Signing[r.App.App]
		if !ok {
			rep.problem("signing: no local signing identity configured for %s", r.App.App)
		} else if s.MacOS.Notarize && ls.NotaryProfile == "" {
			rep.problem("signing: notarize is set but no local notary_profile is configured for %s", r.App.App)
		}
		for _, exe := range []string{"codesign", "xcrun"} {
			if _, err := exec.LookPath(exe); err != nil {
				rep.problem("signing: %s not found on PATH", exe)
			}
		}
		if r.HostOS != "darwin" {
			rep.problem("signing: macOS signing must run on a darwin coordinator")
		}
	}
	r.checkDisk(rep)
	return rep, nil
}

func (r *Runner) nativeHost(t contract.Target) bool {
	return t.OS == r.HostOS && (t.Arch == r.HostArch || t.Arch == "universal")
}

func (r *Runner) checkDisk(rep *Report) {
	min := r.Local.Limits.MinFreeDiskMB
	if min == 0 {
		return
	}
	dir := r.Store.Root
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := path.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		rep.problem("disk: %v", err)
		return
	}
	freeMB := int(uint64(st.Bavail) * uint64(st.Bsize) >> 20)
	if freeMB < min {
		rep.problem("disk: %d MB free under %s, need %d MB", freeMB, dir, min)
	}
}

var ErrNotReady = errors.New("not available in this release-tools version")

// Prepare reserves a version for rev (or resumes the matching pending
// reservation), runs the app checks, builds every target from a clean
// checkout of the commit, then verifies, notarizes and staples signed
// targets. It never creates a release or touches the tap. On
// success the manifest is in state "signed".
func (r *Runner) Prepare(ctx context.Context, rev string) (*contract.Manifest, error) {
	return r.start(ctx, rev, "signed")
}

// Run performs the complete release for rev: everything Prepare does,
// then the verified draft, publication and the tap update.
func (r *Runner) Run(ctx context.Context, rev string) (*contract.Manifest, error) {
	return r.start(ctx, rev, "done")
}

func (r *Runner) start(ctx context.Context, rev, target string) (*contract.Manifest, error) {
	r.defaults()
	rep, err := r.Check(ctx, rev)
	if err != nil {
		return nil, err
	}
	if err := rep.Err(); err != nil {
		return nil, err
	}
	if target == "done" {
		if err := r.checkPublishing(); err != nil {
			return nil, err
		}
	}
	res, err := r.Store.Reserve(ctx, r.App.App, rep.Commit, r.App.Migration, r.Now())
	if err != nil {
		return nil, err
	}
	r.logf("reltool: %s %s at %s", r.App.App, res.Version, res.Commit[:12])
	r.plan = rep.plan

	m, err := r.loadOrCreate(ctx, res, rep.Tree)
	if err != nil {
		return nil, err
	}
	return m, r.advance(ctx, m, target)
}

func (r *Runner) checkPublishing() error {
	switch f := r.Forge.(type) {
	case GHCLI:
		if _, err := exec.LookPath("gh"); err != nil {
			return errors.New("publishing needs the gh CLI on PATH")
		}
	case *Forgejo:
		if _, err := f.token(); err != nil {
			return err
		}
	}
	return nil
}

// Resume continues the app's unfinished release from its recorded commit,
// independent of the current checkout. A run that has not started
// publishing stops at "signed" (as prepare would); one that has, including
// a published release whose tap update failed, continues to "done"
// without rebuilding or re-allocating.
func (r *Runner) Resume(ctx context.Context) (*contract.Manifest, error) {
	r.defaults()
	l, err := r.Store.LoadLedger(r.App.App)
	if err != nil {
		return nil, err
	}
	for i := len(l.Reservations) - 1; i >= 0; i-- {
		res := l.Reservations[i]
		if res.State == contract.StateAbandoned {
			continue
		}
		m, err := r.Store.LoadManifest(r.App.App, res.Version)
		if errors.Is(err, os.ErrNotExist) && res.State == "reserved" {
			tree, terr := r.Repo.Tree(ctx, res.Commit)
			if terr != nil {
				return nil, terr
			}
			if m, err = r.loadOrCreate(ctx, res, tree); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
		if m.State == "done" {
			continue
		}
		target := "signed"
		if contract.StateIndex(m.State) >= contract.StateIndex("staged") || hasStep(m, "draft") {
			target = "done"
			if err := r.checkPublishing(); err != nil {
				return nil, err
			}
		}
		r.logf("reltool: resuming %s %s from %s", m.App, m.Version, m.State)
		return m, r.advance(ctx, m, target)
	}
	return nil, errors.New("nothing to resume")
}

func hasStep(m *contract.Manifest, name string) bool {
	for _, s := range m.Steps {
		if s.Name == name {
			return true
		}
	}
	return false
}

// Abandon gives up an unpublished reservation: the ledger keeps the
// counter consumed and local artifacts are deleted.
func (r *Runner) Abandon(ctx context.Context, version string) error {
	r.defaults()
	lock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	m, err := r.Store.LoadManifest(r.App.App, version)
	if err == nil {
		if contract.StateIndex(m.State) >= contract.StateIndex("published") {
			return fmt.Errorf("%s is already %s and cannot be abandoned", version, m.State)
		}
		if m.Release != nil {
			return fmt.Errorf("%s has a draft release (id %d); delete or reconcile it before abandoning", version, m.Release.ID)
		}
		m.State = contract.StateAbandoned
		if err := r.Store.SaveManifest(m); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(r.artifactDir(version)); err != nil {
		return err
	}
	if err := lock.Release(); err != nil {
		return err
	}
	return r.Store.Finish(ctx, r.App.App, version, contract.StateAbandoned)
}

func (r *Runner) lock(ctx context.Context) (*state.Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, r.LockWait)
	defer cancel()
	return r.Store.LockApp(ctx, r.App.App)
}

// Encode returns the build identifiers for a manifest.
func encode(m *contract.Manifest) (calver.BuildIDs, error) {
	v, err := calver.Parse(m.Version)
	if err != nil {
		return calver.BuildIDs{}, err
	}
	return calver.Encode(v, m.ReservedAt, m.Source.Commit)
}
