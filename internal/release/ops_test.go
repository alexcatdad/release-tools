//go:build unix

package release

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// releaseN publishes n consecutive releases, one commit each.
func releaseN(t *testing.T, f *fixture, gh *fakeGitHub, n int) []string {
	t.Helper()
	var versions []string
	for i := 0; i < n; i++ {
		if i > 0 {
			gh.commits[f.commit("content.txt", strings.Repeat("x", i)+"\n")] = true
		}
		m, err := f.runner.Run(context.Background(), "HEAD")
		if err != nil {
			t.Fatalf("release %d: %v", i, err)
		}
		versions = append(versions, m.Version)
	}
	return versions
}

func TestPruneKeepsNewestAndConfirmsRemote(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	versions := releaseN(t, f, gh, 4)
	oldest := versions[0]

	acts, err := f.runner.Prune(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Version != oldest || acts[0].Path != f.runner.artifactDir(oldest) {
		t.Fatalf("dry run = %+v", acts)
	}
	if _, err := os.Stat(f.runner.artifactDir(oldest)); err != nil {
		t.Fatal("dry run deleted artifacts")
	}

	// A published copy that no longer matches blocks pruning.
	for _, r := range gh.releases {
		if r.TagName == "v"+oldest {
			r.Assets[0].Digest = "sha256:" + strings.Repeat("e", 64)
		}
	}
	if _, err := f.runner.Prune(ctx, true); err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("prune with mismatched remote: %v", err)
	}
	if _, err := os.Stat(f.runner.artifactDir(oldest)); err != nil {
		t.Fatal("artifacts deleted without confirmation")
	}
}

func TestPruneApplyAndLogRetention(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	versions := releaseN(t, f, gh, 4)
	if _, err := f.runner.Prune(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.runner.artifactDir(versions[0])); !os.IsNotExist(err) {
		t.Fatal("oldest artifacts kept")
	}
	for _, v := range versions[1:] {
		if _, err := os.Stat(f.runner.artifactDir(v)); err != nil {
			t.Fatalf("%s artifacts pruned", v)
		}
	}
	// Records stay; a pruned release still verifies.
	if probs, err := f.runner.Verify(ctx); err != nil || len(probs) != 0 {
		t.Fatalf("verify after prune: %v %v", probs, err)
	}

	f.now = f.now.Add(LogRetention + time.Hour)
	acts, err := f.runner.Prune(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	logs := 0
	for _, a := range acts {
		if a.Reason == "logs older than retention" {
			logs++
		}
	}
	if logs != 4 {
		t.Fatalf("log prune actions = %+v", acts)
	}
	for _, v := range versions {
		if _, err := f.runner.Store.LoadManifest("fixture", v); err != nil {
			t.Fatalf("manifest %s lost: %v", v, err)
		}
	}
}

func TestPruneNeverTouchesUnfinishedRuns(t *testing.T) {
	f, _, _ := publishFixture(t)
	ctx := context.Background()
	m, err := f.runner.Prepare(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(LogRetention * 2)
	acts, err := f.runner.Prune(ctx, true)
	if err != nil || len(acts) != 0 {
		t.Fatalf("prune of unpublished run: %+v %v", acts, err)
	}
	if _, err := os.Stat(f.runner.artifactDir(m.Version)); err != nil {
		t.Fatal("unpublished artifacts deleted")
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	v := releaseN(t, f, gh, 1)[0]
	p := filepath.Join(f.runner.artifactDir(v), "fixture-"+v+"-linux-amd64.zip")
	if err := os.WriteFile(p, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	probs, err := f.runner.Verify(ctx)
	if err != nil || len(probs) != 1 || !strings.Contains(probs[0], "manifest says") {
		t.Fatalf("verify = %v %v", probs, err)
	}
	if _, err := f.runner.Prune(ctx, true); err != nil {
		t.Fatalf("prune with only artifact drift should still run: %v", err)
	}
}

func TestDeploy(t *testing.T) {
	f, gh, _ := publishFixture(t)
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "deployed")
	t.Setenv("FAKE_DEPLOY_OUT", out)

	if _, err := f.runner.Deploy(ctx, ""); err == nil || !strings.Contains(err.Error(), "no deploy target") {
		t.Fatalf("deploy without target: %v", err)
	}
	f.runner.App.Deploy = &contract.Deploy{Task: "deploy:prod"}
	if _, err := f.runner.Prepare(ctx, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Deploy(ctx, "2026.10.24.1"); err == nil || !strings.Contains(err.Error(), "only published") {
		t.Fatalf("deploy of unpublished: %v", err)
	}
	_ = gh
	if _, err := f.runner.Resume(ctx); err != nil { // stops at signed
		t.Fatal(err)
	}
	if _, err := f.runner.Run(ctx, "HEAD"); err != nil {
		t.Fatal(err)
	}
	m, err := f.runner.Deploy(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	if !strings.HasPrefix(string(data), "2026.10.24.1 "+f.runner.artifactDir("2026.10.24.1")) {
		t.Fatalf("deploy env = %q", data)
	}
	if !hasStepPrefix(m, "deploy@") {
		t.Fatal("deploy not recorded")
	}
}

func hasStepPrefix(m *contract.Manifest, p string) bool {
	for _, s := range m.Steps {
		if strings.HasPrefix(s.Name, p) {
			return true
		}
	}
	return false
}
