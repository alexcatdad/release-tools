// Package gitx wraps the git commands release-tools needs to pin a build to
// an exact, clean commit.
package gitx

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// Repo is a git working tree.
type Repo struct {
	Dir string
}

func (r Repo) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Resolve returns the full commit hash for rev.
func (r Repo) Resolve(ctx context.Context, rev string) (string, error) {
	return r.git(ctx, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
}

func (r Repo) Tree(ctx context.Context, commit string) (string, error) {
	return r.git(ctx, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
}

// Dirty lists modified, staged and untracked (non-ignored) paths. Release
// builds require an empty list so local edits can never leak into them.
func (r Repo) Dirty(ctx context.Context) ([]string, error) {
	out, err := r.git(ctx, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// Submodules returns the gitlinks recorded in commit.
func (r Repo) Submodules(ctx context.Context, commit string) ([]contract.Submodule, error) {
	out, err := r.git(ctx, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	var subs []contract.Submodule
	for _, entry := range strings.Split(out, "\x00") {
		// "<mode> <type> <hash>\t<path>"
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) == 3 && f[1] == "commit" {
			subs = append(subs, contract.Submodule{Path: path, Commit: f[2]})
		}
	}
	return subs, nil
}

// UsesLFS reports whether commit's .gitattributes enables the LFS filter.
func (r Repo) UsesLFS(ctx context.Context, commit string) bool {
	out, err := r.git(ctx, "show", commit+":.gitattributes")
	return err == nil && strings.Contains(out, "filter=lfs")
}

// ReadFile returns path's content at commit.
func (r Repo) ReadFile(ctx context.Context, commit, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "show", commit+":"+path)
	cmd.Dir = r.Dir
	return cmd.Output()
}

// ListFiles returns all paths tracked in commit.
func (r Repo) ListFiles(ctx context.Context, commit string) ([]string, error) {
	out, err := r.git(ctx, "ls-tree", "-r", "-z", "--name-only", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// AddWorktree checks out commit, detached, at dir, including submodules
// and LFS content, so a build sees exactly the selected inputs.
func (r Repo) AddWorktree(ctx context.Context, dir, commit string, lfs bool) error {
	if _, err := r.git(ctx, "worktree", "add", "--detach", "--force", dir, commit); err != nil {
		return err
	}
	wt := Repo{Dir: dir}
	if _, err := wt.git(ctx, "submodule", "update", "--init", "--recursive"); err != nil {
		return err
	}
	if lfs {
		if _, err := wt.git(ctx, "lfs", "pull"); err != nil {
			return err
		}
	}
	got, err := wt.Resolve(ctx, "HEAD")
	if err != nil {
		return err
	}
	if got != commit {
		return fmt.Errorf("worktree at %s, want %s", got, commit)
	}
	return nil
}

// Bundle writes a git bundle containing commit and its history to file.
// git bundle needs a ref, so ref (e.g. refs/reltool/<version>/<target>) is
// created for the duration of the call and deleted afterwards.
func (r Repo) Bundle(ctx context.Context, file, commit, ref string) error {
	if _, err := r.git(ctx, "update-ref", ref, commit); err != nil {
		return err
	}
	defer func() { _, _ = r.git(context.WithoutCancel(ctx), "update-ref", "-d", ref) }()
	_, err := r.git(ctx, "bundle", "create", "-q", file, ref)
	return err
}

// RemoveWorktree removes a worktree created by AddWorktree.
func (r Repo) RemoveWorktree(ctx context.Context, dir string) error {
	_, err := r.git(ctx, "worktree", "remove", "--force", dir)
	return err
}

// Version returns git's version string.
func Version(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "git", "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "git version ")
}
