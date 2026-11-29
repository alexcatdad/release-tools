//go:build fjlive

package release

import (
	"context"
	"os"
	"testing"
)

// TestForgejoReadOnly exercises the Forgejo client's read paths against a
// real instance with the token ForgejoToken finds. It performs no writes.
// Run with:
//
//	RELTOOL_FJ_URL=https://forgejo.example.net RELTOOL_LIVE_REPO=owner/name RELTOOL_LIVE_TAG=vX \
//	  go test -tags fjlive -run TestForgejoReadOnly ./internal/release/
func TestForgejoReadOnly(t *testing.T) {
	base, repo, tag := os.Getenv("RELTOOL_FJ_URL"), os.Getenv("RELTOOL_LIVE_REPO"), os.Getenv("RELTOOL_LIVE_TAG")
	if base == "" || repo == "" || tag == "" {
		t.Skip("RELTOOL_FJ_URL, RELTOOL_LIVE_REPO and RELTOOL_LIVE_TAG not set")
	}
	ctx := context.Background()
	fj := NewForgejo(base)
	commit, err := fj.TagCommit(ctx, repo, tag)
	if err != nil || len(commit) != 40 {
		t.Fatalf("TagCommit = %q, %v", commit, err)
	}
	if ok, err := fj.CommitExists(ctx, repo, commit); err != nil || !ok {
		t.Fatalf("CommitExists(%s) = %v, %v", commit, ok, err)
	}
	if ok, err := fj.CommitExists(ctx, repo, "0000000000000000000000000000000000000000"); err != nil || ok {
		t.Fatalf("CommitExists(zero) = %v, %v", ok, err)
	}
	if c, err := fj.TagCommit(ctx, repo, "v0.0.0-reltool-absent"); err != nil || c != "" {
		t.Fatalf("absent tag = %q, %v", c, err)
	}
	if r, err := fj.FindRelease(ctx, repo, "v0.0.0-reltool-absent"); err != nil || r != nil {
		t.Fatalf("FindRelease(absent) = %+v, %v", r, err)
	}
}
