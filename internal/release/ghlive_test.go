//go:build ghlive

package release

import (
	"context"
	"os"
	"testing"
)

// TestGHCLIReadOnly exercises the gh adapter's read paths against a real
// public release. It performs no writes. Run with:
//
//	RELTOOL_LIVE_REPO=owner/name RELTOOL_LIVE_TAG=vX go test -tags ghlive ./internal/release/
func TestGHCLIReadOnly(t *testing.T) {
	repo, tag := os.Getenv("RELTOOL_LIVE_REPO"), os.Getenv("RELTOOL_LIVE_TAG")
	if repo == "" || tag == "" {
		t.Skip("RELTOOL_LIVE_REPO and RELTOOL_LIVE_TAG not set")
	}
	ctx := context.Background()
	g := GHCLI{}

	commit, err := g.TagCommit(ctx, repo, tag)
	if err != nil || len(commit) != 40 {
		t.Fatalf("TagCommit = %q, %v", commit, err)
	}
	if ok, err := g.CommitExists(ctx, repo, commit); err != nil || !ok {
		t.Fatalf("CommitExists(%s) = %v, %v", commit, ok, err)
	}
	if ok, err := g.CommitExists(ctx, repo, "0000000000000000000000000000000000000000"); err != nil || ok {
		t.Fatalf("CommitExists(zero) = %v, %v", ok, err)
	}
	if c, err := g.TagCommit(ctx, repo, "v0.0.0-reltool-absent"); err != nil || c != "" {
		t.Fatalf("absent tag = %q, %v", c, err)
	}

	rel, err := g.FindRelease(ctx, repo, tag)
	if err != nil || rel == nil {
		t.Fatalf("FindRelease = %+v, %v", rel, err)
	}
	if rel.Draft || rel.TagName != tag || len(rel.Assets) == 0 {
		t.Fatalf("release = %+v", rel)
	}
	for _, a := range rel.Assets {
		if len(a.SHA256()) != 64 || a.State != "uploaded" {
			t.Errorf("asset %s: digest %q state %q", a.Name, a.Digest, a.State)
		}
	}
	got, err := g.GetRelease(ctx, repo, rel.ID)
	if err != nil || got == nil || got.ID != rel.ID || len(got.Assets) != len(rel.Assets) {
		t.Fatalf("GetRelease = %+v, %v", got, err)
	}
	if missing, err := g.GetRelease(ctx, repo, 1); err != nil || missing != nil {
		t.Fatalf("GetRelease(1) = %+v, %v", missing, err)
	}
	if r, err := g.FindRelease(ctx, repo, "v0.0.0-reltool-absent"); err != nil || r != nil {
		t.Fatalf("FindRelease(absent) = %+v, %v", r, err)
	}
}
