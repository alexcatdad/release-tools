//go:build unix

package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// Forge is the subset of release host operations publication needs. GHCLI
// shells out to the local, already authenticated gh CLI; Forgejo talks to a
// Forgejo instance's REST API. Tests use an in-memory fake with fault
// injection and a fake Forgejo HTTP server.
type Forge interface {
	CommitExists(ctx context.Context, repo, sha string) (bool, error)
	// TagCommit returns the commit a tag points to, or "" if absent.
	TagCommit(ctx context.Context, repo, tag string) (string, error)
	// FindRelease returns the release (draft or published) for tag, or nil.
	FindRelease(ctx context.Context, repo, tag string) (*GHRelease, error)
	GetRelease(ctx context.Context, repo string, id int64) (*GHRelease, error)
	CreateDraft(ctx context.Context, repo, tag, commit, body string) (*GHRelease, error)
	UploadAsset(ctx context.Context, repo string, rel *GHRelease, path string) error
	// DeleteAsset removes an asset from a draft release.
	DeleteAsset(ctx context.Context, repo string, releaseID, id int64) error
	Publish(ctx context.Context, repo string, id int64) error
}

type GHRelease struct {
	ID      int64     `json:"id"`
	TagName string    `json:"tag_name"`
	Target  string    `json:"target_commitish"`
	Draft   bool      `json:"draft"`
	URL     string    `json:"html_url"`
	Assets  []GHAsset `json:"assets"`
}

type GHAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:<hex>"
	State  string `json:"state"`
	URL    string `json:"browser_download_url"`
}

// SHA256 returns the hex digest GitHub computed for the asset, if any.
func (a GHAsset) SHA256() string {
	return strings.TrimPrefix(a.Digest, "sha256:")
}

var errNotFound = errors.New("not found")

// newForge returns the production client for the app's release host.
func newForge(app *contract.AppConfig) Forge {
	if app != nil {
		if h := app.ReleaseHost(); h.Kind == "forgejo" {
			return NewForgejo(h.URL)
		}
	}
	return GHCLI{}
}

// GHCLI implements GitHub with the gh CLI.
type GHCLI struct {
	Exe string // default "gh"
}

func (g GHCLI) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	exe := g.Exe
	if exe == "" {
		exe = "gh"
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		// GitHub answers 422 rather than 404 for an unknown commit SHA.
		if strings.Contains(msg, "HTTP 404") || strings.Contains(msg, "No commit found for SHA") {
			return nil, errNotFound
		}
		return nil, fmt.Errorf("gh %s: %w: %s", args[0], err, msg)
	}
	return stdout.Bytes(), nil
}

func (g GHCLI) api(ctx context.Context, v any, args ...string) error {
	out, err := g.run(ctx, nil, append([]string{"api"}, args...)...)
	if err != nil || v == nil {
		return err
	}
	return json.Unmarshal(out, v)
}

func (g GHCLI) CommitExists(ctx context.Context, repo, sha string) (bool, error) {
	err := g.api(ctx, nil, "repos/"+repo+"/commits/"+sha, "--silent")
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (g GHCLI) TagCommit(ctx context.Context, repo, tag string) (string, error) {
	var ref struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	err := g.api(ctx, &ref, "repos/"+repo+"/git/ref/tags/"+tag)
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if ref.Object.Type == "tag" { // annotated: peel to the commit
		var obj struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := g.api(ctx, &obj, "repos/"+repo+"/git/tags/"+ref.Object.SHA); err != nil {
			return "", err
		}
		return obj.Object.SHA, nil
	}
	return ref.Object.SHA, nil
}

// FindRelease lists releases because drafts are not addressable by tag.
func (g GHCLI) FindRelease(ctx context.Context, repo, tag string) (*GHRelease, error) {
	out, err := g.run(ctx, nil, "api", "--paginate", "--slurp", "repos/"+repo+"/releases?per_page=100")
	if err != nil {
		return nil, err
	}
	var pages [][]GHRelease
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, err
	}
	var found *GHRelease
	for _, page := range pages {
		for i := range page {
			if page[i].TagName != tag {
				continue
			}
			if found != nil {
				return nil, fmt.Errorf("more than one release uses tag %s", tag)
			}
			found = &page[i]
		}
	}
	return found, nil
}

func (g GHCLI) GetRelease(ctx context.Context, repo string, id int64) (*GHRelease, error) {
	var r GHRelease
	err := g.api(ctx, &r, "repos/"+repo+"/releases/"+strconv.FormatInt(id, 10))
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	return &r, err
}

func (g GHCLI) CreateDraft(ctx context.Context, repo, tag, commit, body string) (*GHRelease, error) {
	var r GHRelease
	err := g.api(ctx, &r, "-X", "POST", "repos/"+repo+"/releases",
		"-f", "tag_name="+tag, "-f", "target_commitish="+commit, "-f", "name="+tag,
		"-f", "body="+body, "-F", "draft=true", "-F", "prerelease=false")
	return &r, err
}

// UploadAsset uploads to the release by tag (gh resolves drafts too). It
// never passes --clobber, so an existing asset is never replaced.
func (g GHCLI) UploadAsset(ctx context.Context, repo string, rel *GHRelease, path string) error {
	_, err := g.run(ctx, nil, "release", "upload", rel.TagName, path, "--repo", repo)
	return err
}

func (g GHCLI) DeleteAsset(ctx context.Context, repo string, _, id int64) error {
	return g.api(ctx, nil, "-X", "DELETE", "repos/"+repo+"/releases/assets/"+strconv.FormatInt(id, 10), "--silent")
}

func (g GHCLI) Publish(ctx context.Context, repo string, id int64) error {
	return g.api(ctx, nil, "-X", "PATCH", "repos/"+repo+"/releases/"+strconv.FormatInt(id, 10), "-F", "draft=false", "-F", "make_latest=true", "--silent")
}
