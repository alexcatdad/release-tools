//go:build unix

package release

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/state"
)

// The tap repository provides this executable. It reads one
// tap-update/v1 document, edits only that package's files, validates
// them, and never commits or pushes. Exit codes are part of the contract.
const tapUpdater = "scripts/apply-release-update"

const (
	tapExitInvalid    = 2
	tapExitRegression = 3
	tapExitMismatch   = 4
)

var (
	ErrTapRegression = errors.New("tap already has a newer version")
	ErrTapMismatch   = errors.New("tap has this version with different assets")
)

func (r *Runner) tapDir(repo string) string {
	return filepath.Join(r.Store.Root, "taps", filepath.FromSlash(repo))
}

func (r *Runner) tapGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// tapUpdate builds the tap-update document from the published release.
// Only distributable artifacts go to the tap, never SHA256SUMS or the
// manifest.
func (r *Runner) tapUpdate(m *contract.Manifest, t contract.Tap) (*contract.TapUpdate, error) {
	host := r.App.ReleaseHost()
	u := &contract.TapUpdate{
		Schema: contract.TapUpdateSchema, App: m.App, Kind: t.Kind, Package: t.Package,
		Version: m.Version, Tag: m.Tag, Repo: m.Repo,
	}
	if host.Kind != "github" {
		u.Host = host.URL
	}
	targets := map[string]contract.Target{}
	for _, tg := range r.App.Targets {
		targets[tg.ID] = tg
	}
	published := map[string]contract.Asset{}
	for _, a := range m.Release.Assets {
		published[a.Name] = a
	}
	for _, tr := range m.Targets {
		tg := targets[tr.ID]
		if !t.Includes(tg) {
			continue
		}
		for _, a := range tr.Artifacts {
			if a.Kind == "rpm" {
				continue // Homebrew does not install RPMs
			}
			pa, ok := published[a.Name]
			if !ok || pa.SHA256 != a.SHA256 {
				return nil, fmt.Errorf("artifact %s is not a verified asset of the published release", a.Name)
			}
			u.Assets = append(u.Assets, contract.TapAsset{
				OS: tg.OS, Arch: tg.Arch, Kind: a.Kind, SHA256: a.SHA256,
				URL: host.DownloadURL(m.Repo, m.Tag, a.Name),
			})
		}
	}
	return u, u.Validate()
}

func (r *Runner) stageTap(ctx context.Context, m *contract.Manifest) error {
	for _, t := range r.App.AllTaps() {
		if err := r.updateTap(ctx, m, t); err != nil {
			return err
		}
	}
	return nil
}

// updateTap applies one tap entry as its own resumable step, so a failure
// in one entry never repeats an entry that already succeeded.
func (r *Runner) updateTap(ctx context.Context, m *contract.Manifest, t contract.Tap) error {
	u, err := r.tapUpdate(m, t)
	if err != nil {
		return err
	}
	docPath := filepath.Join(r.runDir(m.Version), "tap-update-"+t.Kind+"-"+t.Package+".json")
	if err := state.WriteJSON(docPath, u); err != nil {
		return err
	}
	record := func(commit, status string) {
		res := contract.TapResult{Repo: t.Repo, Kind: t.Kind, Package: t.Package, Commit: commit, Status: status}
		for i, e := range m.Taps {
			if e.Repo == t.Repo && e.Kind == t.Kind && e.Package == t.Package {
				m.Taps[i] = res
				return
			}
		}
		m.Taps = append(m.Taps, res)
	}
	return r.step(m, "tap:"+t.Repo+"/"+t.Kind+"/"+t.Package, func() error {
		lctx, cancel := context.WithTimeout(ctx, r.LockWait)
		lock, err := r.Store.LockTap(lctx)
		cancel()
		if err != nil {
			return err
		}
		defer func() { _ = lock.Release() }()

		var lastErr error
		for attempt := 1; attempt <= 3; attempt++ {
			commit, err := r.applyTap(ctx, m, t, docPath)
			if err == nil {
				record(commit, "succeeded")
				return nil
			}
			if !errors.Is(err, errPushRejected) {
				record("", "failed")
				return err
			}
			lastErr = err
			r.logf("reltool: tap push rejected (attempt %d), refreshing", attempt)
		}
		record("", "failed")
		return lastErr
	})
}

var errPushRejected = errors.New("tap push rejected")

// applyTap resets the managed clone to the remote default branch, runs
// the tap's updater and pushes the result. Re-running after an uncertain
// push is safe: the refreshed clone already contains the change, the
// updater leaves the tree clean, and the step completes as a no-op.
func (r *Runner) applyTap(ctx context.Context, m *contract.Manifest, t contract.Tap, docPath string) (string, error) {
	repo := t.Repo
	dir := r.tapDir(repo)
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return "", err
		}
		if err := r.cloneTap(ctx, repo, dir); err != nil {
			return "", err
		}
	}
	if _, err := r.tapGit(ctx, dir, "fetch", "--prune", "origin"); err != nil {
		return "", err
	}
	head, err := r.tapGit(ctx, dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		if _, err := r.tapGit(ctx, dir, "remote", "set-head", "origin", "--auto"); err != nil {
			return "", err
		}
		if head, err = r.tapGit(ctx, dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err != nil {
			return "", err
		}
	}
	branch := strings.TrimPrefix(head, "origin/")
	// The clone is owned by release-tools; discarding local state is safe.
	for _, args := range [][]string{
		{"checkout", "-q", "-B", branch, head},
		{"reset", "-q", "--hard", head},
		{"clean", "-qfdx"},
	} {
		if _, err := r.tapGit(ctx, dir, args...); err != nil {
			return "", err
		}
	}

	updater := filepath.Join(dir, filepath.FromSlash(tapUpdater))
	if fi, err := os.Stat(updater); err != nil || fi.Mode()&0o111 == 0 {
		return "", fmt.Errorf("tap %s does not provide an executable %s", repo, tapUpdater)
	}
	if err := os.MkdirAll(r.logDir(m.Version), 0o700); err != nil {
		return "", err
	}
	logf, err := os.OpenFile(filepath.Join(r.logDir(m.Version), "tap.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = logf.Close() }()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, updater, docPath)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logf, &stderr
	runErr := cmd.Run()
	_, _ = logf.Write(stderr.Bytes())
	reason := strings.TrimSpace(stderr.String())
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		switch exitErr.ExitCode() {
		case tapExitRegression:
			return "", fmt.Errorf("%w: %s", ErrTapRegression, reason)
		case tapExitMismatch:
			return "", fmt.Errorf("%w: %s", ErrTapMismatch, reason)
		case tapExitInvalid:
			return "", fmt.Errorf("tap rejected the update document: %s", reason)
		}
	}
	if runErr != nil {
		return "", fmt.Errorf("tap updater failed: %w: %s", runErr, reason)
	}

	status, err := r.tapGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if status == "" {
		return r.tapGit(ctx, dir, "rev-parse", "HEAD") // already applied
	}
	msg := fmt.Sprintf("%s %s\n\nRelease: https://github.com/%s/releases/tag/%s", t.Package, m.Version, m.Repo, m.Tag)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", msg}} {
		if _, err := r.tapGit(ctx, dir, args...); err != nil {
			return "", err
		}
	}
	if _, err := r.tapGit(ctx, dir, "push", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return "", fmt.Errorf("%w: %v", errPushRejected, err)
	}
	return r.tapGit(ctx, dir, "rev-parse", "HEAD")
}

// cloneTap clones with the local gh credentials unless the runner was
// given an explicit URL (tests use local bare repositories).
func (r *Runner) cloneTap(ctx context.Context, repo, dir string) error {
	var cmd *exec.Cmd
	if r.TapURL != nil {
		cmd = exec.CommandContext(ctx, "git", "clone", "-q", r.TapURL(repo), dir)
	} else {
		cmd = exec.CommandContext(ctx, "gh", "repo", "clone", repo, dir, "--", "-q")
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("clone %s: %w: %s", repo, err, strings.TrimSpace(string(out)))
	}
	return nil
}
