//go:build unix

package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alexcatdad/release-tools/internal/contract"
)

var ErrCollision = errors.New("release destination already holds something else")

// releaseFiles returns name -> sha256 for every asset the release
// must contain: all artifacts, a SHA256SUMS file and the public manifest.
// The two generated files are written once and reused on resume so their
// hashes never change between attempts.
func (r *Runner) releaseFiles(m *contract.Manifest) (map[string]string, error) {
	files := map[string]string{}
	var sums []string
	for _, t := range m.Targets {
		for _, a := range t.Artifacts {
			files[a.Name] = a.SHA256
			sums = append(sums, a.SHA256+"  "+a.Name)
		}
	}
	sort.Strings(sums)
	dir := r.artifactDir(m.Version)
	gen := map[string]func() ([]byte, error){
		"SHA256SUMS": func() ([]byte, error) { return []byte(strings.Join(sums, "\n") + "\n"), nil },
		m.App + "-" + m.Version + ".manifest.json": func() ([]byte, error) {
			pub := m.Public()
			pub.Release, pub.Tap, pub.Taps = nil, nil, nil
			pub.State = "signed"
			b, err := json.MarshalIndent(pub, "", "  ")
			return append(b, '\n'), err
		},
	}
	for name, mk := range gen {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			data, err := mk()
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, data, 0o600); err != nil {
				return nil, err
			}
		}
		sum, _, err := hashFile(p)
		if err != nil {
			return nil, err
		}
		files[name] = sum
	}
	return files, nil
}

func (r *Runner) stageDraft(ctx context.Context, m *contract.Manifest) error {
	want, err := r.releaseFiles(m)
	if err != nil {
		return err
	}
	if err := r.step(m, "draft", func() error { return r.reconcileDraft(ctx, m, want) }); err != nil {
		return err
	}
	if m.Release != nil && !m.Release.Draft {
		return nil // an earlier attempt already published; publish stage verifies
	}
	if err := r.step(m, "upload", func() error { return r.uploadAssets(ctx, m, want) }); err != nil {
		return err
	}
	return r.step(m, "verify-draft", func() error {
		rel, err := r.Forge.GetRelease(ctx, m.Repo, m.Release.ID)
		if err != nil {
			return err
		}
		if rel == nil {
			return fmt.Errorf("draft release %d disappeared", m.Release.ID)
		}
		return r.verifyAssets(m, rel, want)
	})
}

// reconcileDraft finds or creates the draft release for the manifest. A
// release or tag that already exists for this version is adopted only when
// it provably belongs to this run; anything else is a collision.
func (r *Runner) reconcileDraft(ctx context.Context, m *contract.Manifest, want map[string]string) error {
	var rel *GHRelease
	var err error
	if m.Release != nil {
		if rel, err = r.Forge.GetRelease(ctx, m.Repo, m.Release.ID); err != nil {
			return err
		}
	}
	if rel == nil {
		if rel, err = r.Forge.FindRelease(ctx, m.Repo, m.Tag); err != nil {
			return err
		}
	}
	if rel != nil {
		if !rel.Draft {
			// Published, e.g. a publish whose response was lost. Adopt it
			// only if it is exactly our asset set.
			if err := r.verifyAssets(m, rel, want); err != nil {
				return fmt.Errorf("%w: %s is already published with different assets: %v", ErrCollision, m.Tag, err)
			}
			if c, err := r.Forge.TagCommit(ctx, m.Repo, m.Tag); err != nil || c != m.Source.Commit {
				return fmt.Errorf("%w: published tag %s points to %q, want %s (%v)", ErrCollision, m.Tag, c, m.Source.Commit, err)
			}
		} else if rel.Target != m.Source.Commit {
			return fmt.Errorf("%w: draft for %s targets %q, want %s", ErrCollision, m.Tag, rel.Target, m.Source.Commit)
		}
	} else {
		c, err := r.Forge.TagCommit(ctx, m.Repo, m.Tag)
		if err != nil {
			return err
		}
		if c != "" && c != m.Source.Commit {
			return fmt.Errorf("%w: tag %s already points to %s", ErrCollision, m.Tag, c)
		}
		ok, err := r.Forge.CommitExists(ctx, m.Repo, m.Source.Commit)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("commit %s is not on %s (%s); push it before publishing", m.Source.Commit, r.App.ReleaseHost().URL, m.Repo)
		}
		body := fmt.Sprintf("%s %s\n\nBuilt locally from %s. See %s-%s.manifest.json and SHA256SUMS.",
			m.App, m.Version, m.Source.Commit, m.App, m.Version)
		if rel, err = r.Forge.CreateDraft(ctx, m.Repo, m.Tag, m.Source.Commit, body); err != nil {
			return err
		}
	}
	m.Release = &contract.Release{ID: rel.ID, URL: rel.URL, Draft: rel.Draft, Assets: []contract.Asset{}}
	return nil
}

// uploadAssets uploads every missing asset. A draft asset with the right
// name but wrong content (e.g. an interrupted upload) is deleted first;
// that is only ever done while the release is still a draft.
func (r *Runner) uploadAssets(ctx context.Context, m *contract.Manifest, want map[string]string) error {
	rel, err := r.Forge.GetRelease(ctx, m.Repo, m.Release.ID)
	if err != nil {
		return err
	}
	if rel == nil || !rel.Draft {
		return fmt.Errorf("release %d is no longer a draft; refusing to change its assets", m.Release.ID)
	}
	have := map[string]GHAsset{}
	for _, a := range rel.Assets {
		if _, ok := want[a.Name]; !ok {
			return fmt.Errorf("draft %s has unexpected asset %q; remove it or abandon the version", m.Tag, a.Name)
		}
		have[a.Name] = a
	}
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if a, ok := have[name]; ok {
			if a.State == "uploaded" && a.SHA256() == want[name] {
				continue
			}
			if err := r.Forge.DeleteAsset(ctx, m.Repo, rel.ID, a.ID); err != nil {
				return err
			}
		}
		if err := r.Forge.UploadAsset(ctx, m.Repo, rel, filepath.Join(r.artifactDir(m.Version), name)); err != nil {
			return fmt.Errorf("upload %s: %w", name, err)
		}
	}
	return nil
}

// verifyAssets requires the release to hold exactly the expected assets,
// each with the expected SHA-256 as computed by the release host (GitHub reports a digest;
// the Forgejo client hashes the downloaded asset).
func (r *Runner) verifyAssets(m *contract.Manifest, rel *GHRelease, want map[string]string) error {
	if len(rel.Assets) != len(want) {
		return fmt.Errorf("release has %d assets, want %d", len(rel.Assets), len(want))
	}
	for _, a := range rel.Assets {
		sum, ok := want[a.Name]
		switch {
		case !ok:
			return fmt.Errorf("unexpected asset %q", a.Name)
		case a.State != "uploaded":
			return fmt.Errorf("asset %q is %s", a.Name, a.State)
		case a.SHA256() == "":
			return fmt.Errorf("release host reported no digest for %q", a.Name)
		case a.SHA256() != sum:
			return fmt.Errorf("asset %q has sha256 %s, want %s", a.Name, a.SHA256(), sum)
		}
	}
	if m.Release != nil {
		m.Release.Assets = assetsOf(rel)
	}
	return nil
}

func assetsOf(rel *GHRelease) []contract.Asset {
	out := []contract.Asset{}
	for _, a := range rel.Assets {
		out = append(out, contract.Asset{ID: a.ID, Name: a.Name, SHA256: a.SHA256(), URL: a.URL})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *Runner) stagePublish(ctx context.Context, m *contract.Manifest) error {
	want, err := r.releaseFiles(m)
	if err != nil {
		return err
	}
	if err := r.step(m, "publish", func() error {
		rel, err := r.Forge.GetRelease(ctx, m.Repo, m.Release.ID)
		if err != nil {
			return err
		}
		if rel == nil {
			return fmt.Errorf("release %d not found", m.Release.ID)
		}
		if rel.Draft {
			if err := r.verifyAssets(m, rel, want); err != nil {
				// Still a draft, so repairing it is allowed: re-upload
				// mismatched assets, then require a clean verification.
				r.logf("reltool: draft no longer matches (%v); repairing", err)
				if err := r.uploadAssets(ctx, m, want); err != nil {
					return err
				}
				if rel, err = r.Forge.GetRelease(ctx, m.Repo, m.Release.ID); err != nil || rel == nil {
					return fmt.Errorf("reload draft: %v", err)
				}
				if err := r.verifyAssets(m, rel, want); err != nil {
					return fmt.Errorf("refusing to publish: %w", err)
				}
			}
			if perr := r.Forge.Publish(ctx, m.Repo, rel.ID); perr != nil {
				// The outcome is uncertain: reconcile before failing.
				if rel, err = r.Forge.GetRelease(ctx, m.Repo, m.Release.ID); err != nil || rel == nil || rel.Draft {
					return perr
				}
			} else if rel, err = r.Forge.GetRelease(ctx, m.Repo, m.Release.ID); err != nil {
				return err
			}
		}
		if rel == nil || rel.Draft {
			return fmt.Errorf("release %d is still a draft after publishing", m.Release.ID)
		}
		if err := r.verifyAssets(m, rel, want); err != nil {
			return fmt.Errorf("published release does not match: %w", err)
		}
		c, err := r.Forge.TagCommit(ctx, m.Repo, m.Tag)
		if err != nil {
			return err
		}
		if c != m.Source.Commit {
			return fmt.Errorf("%w: tag %s points to %q, want %s", ErrCollision, m.Tag, c, m.Source.Commit)
		}
		m.Release.Draft, m.Release.URL = false, rel.URL
		return nil
	}); err != nil {
		return err
	}
	return r.Store.Finish(ctx, m.App, m.Version, "published")
}
