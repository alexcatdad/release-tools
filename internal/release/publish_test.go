//go:build unix

package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// fakeGitHub is an in-memory GitHub with fault injection. A fault named
// "<op>:after" performs the operation and then reports an error, which is
// how an uncertain remote outcome looks to the client.
type fakeGitHub struct {
	mu       sync.Mutex
	commits  map[string]bool
	tags     map[string]string
	releases map[int64]*GHRelease
	nextID   int64
	faults   map[string]int
	calls    []string
}

func newFakeGitHub(commits ...string) *fakeGitHub {
	g := &fakeGitHub{commits: map[string]bool{}, tags: map[string]string{}, releases: map[int64]*GHRelease{}, nextID: 100, faults: map[string]int{}}
	for _, c := range commits {
		g.commits[c] = true
	}
	return g
}

func (g *fakeGitHub) fault(op string) error {
	if g.faults[op] > 0 {
		g.faults[op]--
		return fmt.Errorf("injected fault %s", op)
	}
	return nil
}

func (g *fakeGitHub) record(op string) { g.calls = append(g.calls, op) }

func clone(r *GHRelease) *GHRelease {
	c := *r
	c.Assets = append([]GHAsset(nil), r.Assets...)
	return &c
}

func (g *fakeGitHub) CommitExists(_ context.Context, _, sha string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.commits[sha], nil
}

func (g *fakeGitHub) TagCommit(_ context.Context, _, tag string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tags[tag], nil
}

func (g *fakeGitHub) FindRelease(_ context.Context, _, tag string) (*GHRelease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.releases {
		if r.TagName == tag {
			return clone(r), nil
		}
	}
	return nil, nil
}

func (g *fakeGitHub) GetRelease(_ context.Context, _ string, id int64) (*GHRelease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r, ok := g.releases[id]; ok {
		return clone(r), nil
	}
	return nil, nil
}

func (g *fakeGitHub) CreateDraft(_ context.Context, repo, tag, commit, _ string) (*GHRelease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.record("create")
	if err := g.fault("create:before"); err != nil {
		return nil, err
	}
	g.nextID++
	r := &GHRelease{ID: g.nextID, TagName: tag, Target: commit, Draft: true,
		URL: "https://github.com/" + repo + "/releases/tag/" + tag}
	g.releases[r.ID] = r
	if err := g.fault("create:after"); err != nil {
		return nil, err
	}
	return clone(r), nil
}

func (g *fakeGitHub) UploadAsset(_ context.Context, repo string, rel *GHRelease, path string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	name := filepath.Base(path)
	g.record("upload " + name)
	r := g.releases[rel.ID]
	if r == nil || !r.Draft {
		return errors.New("not a draft")
	}
	for _, a := range r.Assets {
		if a.Name == name {
			return errors.New("asset exists: " + name) // gh without --clobber
		}
	}
	if err := g.fault("upload:before"); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	g.nextID++
	r.Assets = append(r.Assets, GHAsset{ID: g.nextID, Name: name, Size: int64(len(data)), State: "uploaded",
		Digest: "sha256:" + hex.EncodeToString(sum[:]),
		URL:    "https://github.com/" + repo + "/releases/download/" + r.TagName + "/" + name})
	return g.fault("upload:after")
}

func (g *fakeGitHub) DeleteAsset(_ context.Context, _ string, _, id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.record("delete")
	for _, r := range g.releases {
		for i, a := range r.Assets {
			if a.ID == id {
				if !r.Draft {
					return errors.New("published assets are immutable")
				}
				r.Assets = append(r.Assets[:i], r.Assets[i+1:]...)
				return nil
			}
		}
	}
	return errors.New("no such asset")
}

func (g *fakeGitHub) Publish(_ context.Context, _ string, id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.record("publish")
	if err := g.fault("publish:before"); err != nil {
		return err
	}
	r := g.releases[id]
	r.Draft = false
	if _, ok := g.tags[r.TagName]; !ok {
		g.tags[r.TagName] = r.Target
	}
	return g.fault("publish:after")
}

func (g *fakeGitHub) count(prefix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// fakeTapUpdater follows the tap contract: exit 3 for a regression, 4 for
// the same version with different content, 0 (and no change) when the
// update is already applied.
const fakeTapUpdater = `#!/bin/sh
set -eu
doc=$1
pkg=$(sed -n 's/^  "package": "\(.*\)",$/\1/p' "$doc")
ver=$(sed -n 's/^  "version": "\(.*\)",$/\1/p' "$doc")
sums=$(sed -n 's/^      "sha256": "\(.*\)"$/\1/p' "$doc" | tr '\n' ' ')
f="Formula/$pkg.rb"
new="version \"$ver\"
sha256s \"$sums\""
if [ -f "$f" ]; then
  cur=$(sed -n 's/^version "\(.*\)"$/\1/p' "$f")
  if [ "$cur" = "$ver" ]; then
    [ "$(cat "$f")" = "$new" ] && exit 0
    echo "version $ver present with different assets" >&2; exit 4
  fi
  low=$(printf '%s\n%s\n' "$cur" "$ver" | sort -t. -k1,1n -k2,2n -k3,3n -k4,4n | head -n1)
  [ "$low" = "$cur" ] || { echo "tap has $cur" >&2; exit 3; }
fi
mkdir -p Formula
printf '%s\n' "$new" > "$f"
`

type tapFixture struct {
	origin string // bare repository acting as the remote
	peek   string // separate clone used by tests to inspect or race
}

func newTapFixture(t *testing.T) *tapFixture {
	t.Helper()
	root := t.TempDir()
	tf := &tapFixture{origin: filepath.Join(root, "tap.git"), peek: filepath.Join(root, "peek")}
	seed := filepath.Join(root, "seed")
	run(t, root, "git", "init", "-q", "--bare", "-b", "main", tf.origin)
	run(t, root, "git", "init", "-q", "-b", "main", seed)
	if err := os.MkdirAll(filepath.Join(seed, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "apply-release-update"), []byte(fakeTapUpdater), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "Formula-other.rb"), []byte("unrelated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "git", "add", "-A")
	run(t, seed, "git", "commit", "-q", "-m", "seed")
	run(t, seed, "git", "push", "-q", tf.origin, "main")
	run(t, root, "git", "clone", "-q", tf.origin, tf.peek)
	return tf
}

func (tf *tapFixture) formula(t *testing.T) string {
	t.Helper()
	run(t, tf.peek, "git", "pull", "-q", "--ff-only")
	data, _ := os.ReadFile(filepath.Join(tf.peek, "Formula", "fixture.rb"))
	return string(data)
}

func publishFixture(t *testing.T) (*fixture, *fakeGitHub, *tapFixture) {
	t.Helper()
	// The tap commit uses the ambient git identity; give tests their own so
	// they do not depend on (or use) the machine's git config.
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "fixture", "GIT_AUTHOR_EMAIL": "fixture@example.test",
		"GIT_COMMITTER_NAME": "fixture", "GIT_COMMITTER_EMAIL": "fixture@example.test",
	} {
		t.Setenv(k, v)
	}
	f := newFixture(t)
	head := run(t, f.repo, "git", "rev-parse", "HEAD")
	gh := newFakeGitHub(head)
	tf := newTapFixture(t)
	f.runner.Forge = gh
	f.runner.TapURL = func(string) string { return tf.origin }
	f.runner.App.Tap = &contract.Tap{Repo: "example-org/homebrew-tap", Kind: "formula", Package: "fixture"}
	return f, gh, tf
}

func TestRunPublishesVerifiedReleaseAndUpdatesTap(t *testing.T) {
	f, gh, tf := publishFixture(t)
	ctx := context.Background()
	m, err := f.runner.Run(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "done" || m.Release == nil || m.Release.Draft || len(m.Taps) != 1 || m.Taps[0].Status != "succeeded" {
		t.Fatalf("manifest: state=%s release=%+v tap=%+v", m.State, m.Release, m.Taps)
	}
	if len(m.Release.Assets) != 4 { // two artifacts, SHA256SUMS, manifest
		t.Fatalf("assets: %+v", m.Release.Assets)
	}
	if gh.tags["v2026.10.24.1"] != m.Source.Commit {
		t.Fatal("tag does not point to the source commit")
	}
	formula := tf.formula(t)
	if !strings.Contains(formula, `version "2026.10.24.1"`) {
		t.Fatalf("formula = %q", formula)
	}
	l, _ := f.runner.Store.LoadLedger("fixture")
	if l.Reservations[0].State != "published" {
		t.Fatalf("ledger: %+v", l.Reservations)
	}
	// A finished release leaves nothing to resume.
	if _, err := f.runner.Resume(ctx); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("resume after done: %v", err)
	}
}

func TestPublishRequiresCommitOnGitHub(t *testing.T) {
	f, gh, _ := publishFixture(t)
	gh.commits = map[string]bool{}
	_, err := f.runner.Run(context.Background(), "HEAD")
	if err == nil || !strings.Contains(err.Error(), "push it before publishing") {
		t.Fatalf("got %v", err)
	}
	if gh.count("create") != 0 {
		t.Fatal("draft created for an unpushed commit")
	}
}

func TestUncertainCreateIsReconciled(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	gh.faults["create:after"] = 1
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("injected create fault not surfaced")
	}
	m, err := f.runner.Resume(ctx)
	if err != nil || m.State != "done" {
		t.Fatalf("resume: %v, %+v", err, m)
	}
	if gh.count("create") != 1 || len(gh.releases) != 1 {
		t.Fatalf("draft created %d times, %d releases", gh.count("create"), len(gh.releases))
	}
}

func TestInterruptedUploadResumesWithoutDuplicates(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	gh.faults["upload:after"] = 1
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("injected upload fault not surfaced")
	}
	if _, err := f.runner.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if n := gh.count("upload "); n != 4 {
		t.Fatalf("uploads = %d, want exactly one per asset", n)
	}
}

func TestCorruptDraftAssetIsRepairedBeforePublishing(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	gh.faults["publish:before"] = 1
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("injected publish fault not surfaced")
	}
	// Corrupt one draft asset, as a truncated upload would.
	for _, r := range gh.releases {
		r.Assets[0].Digest = "sha256:" + strings.Repeat("0", 64)
	}
	m, err := f.runner.Resume(ctx)
	if err != nil || m.State != "done" {
		t.Fatalf("resume: %v", err)
	}
	if gh.count("delete") != 1 || gh.count("upload ") != 5 {
		t.Fatalf("repair: deletes=%d uploads=%d", gh.count("delete"), gh.count("upload "))
	}
}

func TestAbandonRefusedWhileDraftExists(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	gh.faults["publish:before"] = 1
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("injected publish fault not surfaced")
	}
	if err := f.runner.Abandon(ctx, "2026.10.24.1"); err == nil || !strings.Contains(err.Error(), "draft release") {
		t.Fatalf("abandon with draft: %v", err)
	}
}

func TestUncertainPublishIsReconciled(t *testing.T) {
	f, gh, tf := publishFixture(t)
	ctx := context.Background()
	gh.faults["publish:after"] = 1
	m, err := f.runner.Run(ctx, "HEAD")
	if err != nil {
		t.Fatalf("publish whose response was lost should reconcile in the same run: %v", err)
	}
	if m.State != "done" || gh.count("publish") != 1 || !strings.Contains(tf.formula(t), "2026.10.24.1") {
		t.Fatalf("state=%s publishes=%d", m.State, gh.count("publish"))
	}
}

func TestCollisionsBlockPublication(t *testing.T) {
	t.Run("tag on another commit", func(t *testing.T) {
		f, gh, _ := publishFixture(t)
		gh.tags["v2026.10.24.1"] = strings.Repeat("f", 40)
		if _, err := f.runner.Run(context.Background(), "HEAD"); !errors.Is(err, ErrCollision) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("published release with other assets", func(t *testing.T) {
		f, gh, _ := publishFixture(t)
		head := run(t, f.repo, "git", "rev-parse", "HEAD")
		gh.releases[1] = &GHRelease{ID: 1, TagName: "v2026.10.24.1", Target: head, Draft: false,
			Assets: []GHAsset{{ID: 2, Name: "other.zip", State: "uploaded", Digest: "sha256:" + strings.Repeat("a", 64)}}}
		gh.tags["v2026.10.24.1"] = head
		if _, err := f.runner.Run(context.Background(), "HEAD"); !errors.Is(err, ErrCollision) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unexpected asset in draft", func(t *testing.T) {
		f, gh, _ := publishFixture(t)
		head := run(t, f.repo, "git", "rev-parse", "HEAD")
		gh.releases[1] = &GHRelease{ID: 1, TagName: "v2026.10.24.1", Target: head, Draft: true,
			Assets: []GHAsset{{ID: 2, Name: "stray.txt", State: "uploaded"}}}
		if _, err := f.runner.Run(context.Background(), "HEAD"); err == nil || !strings.Contains(err.Error(), "unexpected asset") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestFailedTapResumesWithoutRebuilding(t *testing.T) {
	f, gh, tf := publishFixture(t)
	ctx := context.Background()
	// The tap is unreachable, so the first attempt fails after publication.
	f.runner.TapURL = func(string) string { return filepath.Join(t.TempDir(), "missing.git") }
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("tap failure not surfaced")
	}
	m, _ := f.runner.Store.LoadManifest("fixture", "2026.10.24.1")
	if m.State != "published" {
		t.Fatalf("state after tap failure = %s", m.State)
	}
	builds := count(f.taskCalls(), "build:darwin-arm64")
	f.runner.TapURL = func(string) string { return tf.origin }
	m, err := f.runner.Resume(ctx)
	if err != nil || m.State != "done" {
		t.Fatalf("resume: %v %+v", err, m)
	}
	if count(f.taskCalls(), "build:darwin-arm64") != builds || gh.count("create") != 1 || gh.count("upload ") != 4 {
		t.Fatal("tap resume rebuilt or republished")
	}
	if !strings.Contains(tf.formula(t), "2026.10.24.1") {
		t.Fatal("tap not updated")
	}
}

func TestTapRejectsRegression(t *testing.T) {
	f, _, tf := publishFixture(t)
	// The tap already carries a newer version.
	if err := os.MkdirAll(filepath.Join(tf.peek, "Formula"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tf.peek, "Formula", "fixture.rb"), []byte("version \"2026.11.01.1\"\nsha256s \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, tf.peek, "git", "add", "-A")
	run(t, tf.peek, "git", "commit", "-q", "-m", "newer")
	run(t, tf.peek, "git", "push", "-q", "origin", "main")
	if _, err := f.runner.Run(context.Background(), "HEAD"); !errors.Is(err, ErrTapRegression) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(tf.formula(t), "2026.11.01.1") {
		t.Fatal("tap regressed")
	}
}

func TestTapPushRaceIsRetried(t *testing.T) {
	f, _, tf := publishFixture(t)
	ctx := context.Background()
	// Prepare first so the race lands between clone and push.
	if _, err := f.runner.Prepare(ctx, "HEAD"); err != nil {
		t.Fatal(err)
	}
	// A concurrent unrelated tap change lands on the remote.
	if err := os.WriteFile(filepath.Join(tf.peek, "Formula-other.rb"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, tf.peek, "git", "commit", "-qam", "unrelated")
	run(t, tf.peek, "git", "push", "-q", "origin", "main")
	// Pre-create a stale managed clone so the first push is rejected.
	stale := f.runner.tapDir("example-org/homebrew-tap")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	run(t, filepath.Dir(stale), "git", "clone", "-q", tf.origin, stale)
	m, err := f.runner.Resume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "signed" {
		t.Fatalf("resume after prepare must stop at signed, got %s", m.State)
	}
	if m, err = f.runner.Run(ctx, "HEAD"); err != nil || m.State != "done" {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(tf.formula(t), "2026.10.24.1") {
		t.Fatal("tap not updated")
	}
	data, _ := os.ReadFile(filepath.Join(tf.peek, "Formula-other.rb"))
	if string(data) != "changed\n" {
		t.Fatal("unrelated tap change overwritten")
	}
}

func TestMultipleTapsReceiveTheirTargets(t *testing.T) {
	f, _, tf := publishFixture(t)
	f.runner.App.Tap = &contract.Tap{Repo: "example-org/homebrew-tap", Kind: "cask", Package: "fixture"}
	f.runner.App.Taps = []contract.Tap{{Repo: "example-org/homebrew-tap", Kind: "formula", Package: "fixture-cli", Targets: []string{"linux-amd64"}}}
	if err := f.runner.App.Validate(); err != nil {
		t.Fatal(err)
	}
	m, err := f.runner.Run(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Taps) != 2 || m.Taps[0].Status != "succeeded" || m.Taps[1].Status != "succeeded" {
		t.Fatalf("taps: %+v", m.Taps)
	}
	sha := func(id string) string {
		for _, tr := range m.Targets {
			if tr.ID == id {
				return tr.Artifacts[0].SHA256
			}
		}
		return ""
	}
	tf.formula(t) // pull
	cask, _ := os.ReadFile(filepath.Join(tf.peek, "Formula", "fixture.rb"))
	cli, _ := os.ReadFile(filepath.Join(tf.peek, "Formula", "fixture-cli.rb"))
	if !strings.Contains(string(cask), sha("darwin-arm64")) || strings.Contains(string(cask), sha("linux-amd64")) {
		t.Fatalf("cask got wrong assets: %s", cask)
	}
	if !strings.Contains(string(cli), sha("linux-amd64")) || strings.Contains(string(cli), sha("darwin-arm64")) {
		t.Fatalf("formula got wrong assets: %s", cli)
	}
}

func TestTapTargetValidation(t *testing.T) {
	f, _, _ := publishFixture(t)
	f.runner.App.Taps = []contract.Tap{
		{Repo: "example-org/homebrew-tap", Kind: "formula", Package: "fixture"},
		{Repo: "example-org/homebrew-tap", Kind: "cask", Package: "x", Targets: []string{"linux-amd64"}},
		{Repo: "example-org/homebrew-tap", Kind: "formula", Package: "y", Targets: []string{"nope"}},
	}
	err := f.runner.App.Validate()
	for _, want := range []string{"configured twice", "casks take only darwin", `unknown target "nope"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in %v", want, err)
		}
	}
}
