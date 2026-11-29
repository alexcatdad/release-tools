//go:build unix

package release

import (
	"slices"
	"strings"
)

// appTaskEnv returns the caller's environment with credentials removed, for
// the app-owned tasks reltool runs (check, build, validate). Those tasks
// run third-party tooling (package managers, go run, linters), so they
// must not see the forge tokens reltool itself uses, or any other secret
// in the caller's shell. Signing variables are dropped too: signingEnv
// grants them only to the build tasks of signed targets.
//
// This is a denylist, not an allowlist: app toolchains depend on a wide,
// app-specific set of variables (PATH, HOME, DEVELOPER_DIR, GOPATH,
// package-manager homes, version managers), and losing one would surface
// only as a failed release.
func appTaskEnv(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return isSecretEnv(name)
	})
}

// secretEnvNames are credential variables whose names the patterns in
// isSecretEnv do not catch.
var secretEnvNames = []string{
	envIdentity, envEntitlements,
	"GIT_ASKPASS", "SSH_ASKPASS", "SUDO_ASKPASS", "NETRC",
	"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", // may carry http.extraHeader credentials
	"DOCKER_AUTH_CONFIG",
}

// secretEnvParts mark a variable as a credential wherever they appear in
// its name: GH_TOKEN, GITHUB_TOKEN, FORGEJO_TOKEN, NODE_AUTH_TOKEN,
// HOMEBREW_GITHUB_API_TOKEN, AWS_SECRET_ACCESS_KEY, *_PASSWORD, *_API_KEY…
var secretEnvParts = []string{
	"TOKEN", "SECRET", "PASSWORD", "PASSWD", "PASSPHRASE", "CREDENTIAL",
	"API_KEY", "APIKEY", "ACCESS_KEY", "PRIVATE_KEY", "SIGNING_KEY",
}

func isSecretEnv(name string) bool {
	n := strings.ToUpper(name)
	if slices.Contains(secretEnvNames, n) {
		return true
	}
	if strings.HasPrefix(n, "GIT_CONFIG_KEY_") || strings.HasPrefix(n, "GIT_CONFIG_VALUE_") {
		return true
	}
	if strings.HasSuffix(n, "_AUTH") || strings.HasSuffix(n, "_PAT") {
		return true
	}
	for _, p := range secretEnvParts {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}
