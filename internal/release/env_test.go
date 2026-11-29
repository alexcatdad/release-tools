//go:build unix

package release

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAppTaskEnvDropsCredentials(t *testing.T) {
	secret := []string{
		"FORGEJO_TOKEN=x", "GH_TOKEN=x", "GITHUB_TOKEN=x", "GH_ENTERPRISE_TOKEN=x", "NODE_AUTH_TOKEN=x",
		"HOMEBREW_GITHUB_API_TOKEN=x", "NPM_TOKEN=x", "npm_config__auth=x", "AWS_SECRET_ACCESS_KEY=x",
		"AWS_ACCESS_KEY_ID=x", "AWS_SESSION_TOKEN=x", "ANTHROPIC_API_KEY=x", "DB_PASSWORD=x", "AC_PASSWORD=x",
		"CLIENT_SECRET=x", "SPARKLE_PRIVATE_KEY=x", "GIT_ASKPASS=x", "SSH_ASKPASS=x", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic x", "GIT_CONFIG_PARAMETERS=x",
		"MACOS_SIGNING_IDENTITY=x", "MACOS_ENTITLEMENTS=x", "FOO_PAT=x", "DOCKER_AUTH_CONFIG=x",
	}
	keep := []string{
		"PATH=/usr/bin", "HOME=/Users/x", "LANG=C", "TERM=xterm", "DEVELOPER_DIR=/Applications/Xcode.app",
		"GOPATH=/go", "GOFLAGS=-mod=mod", "SSH_AUTH_SOCK=/tmp/agent", "TMPDIR=/tmp", "USER=x", "NOVALUE",
	}
	got := appTaskEnv(slices.Concat(secret, keep))
	if !slices.Equal(got, keep) {
		t.Fatalf("appTaskEnv kept %q, want %q", got, keep)
	}
}

// App tasks never see forge tokens or other secrets from the caller's
// shell; a signed build still gets the signing identity it is granted.
func TestAppTasksDoNotInheritCredentials(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(f.root, "env.txt")
	t.Setenv("FAKE_ENV_DUMP", dump)
	for _, k := range []string{"FORGEJO_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "NPM_TOKEN", "AWS_SECRET_ACCESS_KEY", "AC_PASSWORD"} {
		t.Setenv(k, "leaked-"+strings.ToLower(k))
	}
	t.Setenv("MACOS_SIGNING_IDENTITY", "leaked-identity")
	if _, err := f.runner.Prepare(context.Background(), "HEAD"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "leaked-") {
			name, _, _ := strings.Cut(line, "=")
			t.Errorf("app task environment carries %s", name)
		}
	}
	for _, task := range []string{"== check", "== build:darwin-arm64"} {
		if !strings.Contains(string(data), task+"\n") {
			t.Fatalf("task %q did not run", task)
		}
	}
	if !strings.Contains(string(data), "RELEASE_VERSION=") {
		t.Fatal("build identity missing from the task environment")
	}
}
