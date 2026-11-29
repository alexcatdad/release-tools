//go:build unix

package release

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/alexcatdad/release-tools/internal/calver"
	"github.com/alexcatdad/release-tools/internal/contract"
)

// Retention policy. Release records (ledger, manifests) are kept forever.
const (
	KeepPublishedArtifacts = 3
	LogRetention           = 30 * 24 * time.Hour
)

// manifests returns every manifest recorded in the ledger, newest first.
func (r *Runner) manifests() ([]*contract.Manifest, []string, error) {
	l, err := r.Store.LoadLedger(r.App.App)
	if err != nil {
		return nil, nil, err
	}
	var out []*contract.Manifest
	var problems []string
	for _, res := range l.Reservations {
		m, err := r.Store.LoadManifest(r.App.App, res.Version)
		switch {
		case errors.Is(err, os.ErrNotExist) && res.State != "published":
			continue // reserved or abandoned before a manifest was written
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", res.Version, err))
			continue
		}
		if res.State == "published" && contract.StateIndex(m.State) < contract.StateIndex("published") {
			problems = append(problems, fmt.Sprintf("%s: ledger says published, manifest is %s", res.Version, m.State))
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return newer(out[i].Version, out[j].Version) })
	return out, problems, nil
}

func newer(a, b string) bool {
	c, err := calver.Compare(a, b)
	return err == nil && c > 0
}

// Verify checks the app's state for backup and recovery: the ledger and
// every manifest validate, and every artifact still on disk has the hash
// its manifest records. It writes nothing.
func (r *Runner) Verify(ctx context.Context) ([]string, error) {
	r.defaults()
	ms, problems, err := r.manifests()
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if _, err := os.Stat(r.artifactDir(m.Version)); errors.Is(err, os.ErrNotExist) {
			continue // abandoned, pruned or not yet built
		}
		for _, t := range m.Targets {
			for _, a := range t.Artifacts {
				sum, _, err := hashFile(filepath.Join(r.artifactDir(m.Version), a.Name))
				switch {
				case errors.Is(err, os.ErrNotExist):
					problems = append(problems, fmt.Sprintf("%s: artifact %s missing", m.Version, a.Name))
				case err != nil:
					problems = append(problems, fmt.Sprintf("%s: %v", m.Version, err))
				case sum != a.SHA256:
					problems = append(problems, fmt.Sprintf("%s: artifact %s has sha256 %s, manifest says %s", m.Version, a.Name, sum, a.SHA256))
				}
			}
		}
	}
	return problems, ctx.Err()
}

// PruneAction is one deletion Prune performed or would perform.
type PruneAction struct {
	Version string
	Path    string
	Reason  string
}

// Prune applies the retention policy. Without apply it only reports.
//   - logs of finished (done or abandoned) runs older than LogRetention
//   - leftover work directories of finished runs
//   - artifacts of published releases beyond the newest
//     KeepPublishedArtifacts, only after the release host confirms the published
//     assets still match the recorded hashes
//
// Unpublished runs, ledgers and manifests are never pruned.
func (r *Runner) Prune(ctx context.Context, apply bool) ([]PruneAction, error) {
	r.defaults()
	lock, err := r.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()

	ms, problems, err := r.manifests()
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("state does not verify; not pruning:\n  - %s", strings.Join(problems, "\n  - "))
	}
	var actions []PruneAction
	add := func(m *contract.Manifest, path, reason string) {
		if _, err := os.Stat(path); err == nil {
			actions = append(actions, PruneAction{Version: m.Version, Path: path, Reason: reason})
		}
	}
	kept := 0
	for _, m := range ms {
		finished := m.State == "done" || m.State == contract.StateAbandoned
		if !finished {
			continue
		}
		add(m, r.workDir(m.Version), "leftover work directory")
		if last := lastFinished(m); !last.IsZero() && r.Now().Sub(last) > LogRetention {
			add(m, r.logDir(m.Version), "logs older than retention")
		}
		if m.State != "done" {
			continue
		}
		if kept < KeepPublishedArtifacts {
			kept++
			continue
		}
		if _, err := os.Stat(r.artifactDir(m.Version)); err != nil {
			continue
		}
		if err := r.confirmPublished(ctx, m); err != nil {
			return nil, fmt.Errorf("%s: keeping local artifacts, published copies not confirmed: %w", m.Version, err)
		}
		add(m, r.artifactDir(m.Version), "published copies confirmed; beyond newest retained releases")
	}
	if apply {
		for _, a := range actions {
			if err := os.RemoveAll(a.Path); err != nil {
				return actions, err
			}
		}
	}
	return actions, nil
}

// confirmPublished requires the release to be published with
// exactly the recorded asset hashes.
func (r *Runner) confirmPublished(ctx context.Context, m *contract.Manifest) error {
	if m.Release == nil {
		return errors.New("no release recorded")
	}
	rel, err := r.Forge.GetRelease(ctx, m.Repo, m.Release.ID)
	if err != nil {
		return err
	}
	if rel == nil || rel.Draft {
		return errors.New("release not found or not published")
	}
	want := map[string]string{}
	for _, a := range m.Release.Assets {
		want[a.Name] = a.SHA256
	}
	return r.verifyAssets(&contract.Manifest{}, rel, want)
}

func lastFinished(m *contract.Manifest) time.Time {
	var t time.Time
	for _, s := range m.Steps {
		if s.Finished != nil && s.Finished.After(t) {
			t = *s.Finished
		}
	}
	return t
}

// Deploy runs the app's deploy task for a published version (default:
// the newest finished release) from a clean checkout of its commit. It
// only exists for apps with an explicit deploy target and always runs
// locally. RELEASE_ARTIFACTS points at the local artifacts when present.
func (r *Runner) Deploy(ctx context.Context, version string) (*contract.Manifest, error) {
	r.defaults()
	if r.App.Deploy == nil {
		return nil, fmt.Errorf("%s has no deploy target in release.json", r.App.App)
	}
	ms, _, err := r.manifests()
	if err != nil {
		return nil, err
	}
	var m *contract.Manifest
	for _, c := range ms {
		if (version == "" && c.State == "done") || c.Version == version {
			m = c
			break
		}
	}
	if m == nil {
		return nil, fmt.Errorf("no finished release %q to deploy", version)
	}
	if contract.StateIndex(m.State) < contract.StateIndex("published") {
		return nil, fmt.Errorf("%s is %s; only published releases are deployed", m.Version, m.State)
	}
	lock, err := r.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()

	name := "deploy@" + r.Now().UTC().Format("20060102T150405Z")
	err = r.step(m, name, func() error {
		base, cleanup, err := r.worktree(ctx, m, "deploy")
		if err != nil {
			return err
		}
		defer cleanup()
		extra := []string{}
		if _, err := os.Stat(r.artifactDir(m.Version)); err == nil {
			extra = append(extra, "RELEASE_ARTIFACTS="+r.artifactDir(m.Version))
		}
		return r.task(ctx, m, base, r.App.Deploy.Task, safeName(name)+".log", extra)
	})
	return m, err
}
