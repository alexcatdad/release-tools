package contract

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const LocalSchema = "release-tools/local/v1"

// LocalConfig lives outside every checkout (default
// $XDG_CONFIG_HOME/release-tools/config.json). It holds machine-specific
// and identifying details: worker addresses, signing identity names and
// keychain profile names. It never holds secrets themselves.
type LocalConfig struct {
	Schema      string                  `json:"schema"`
	Coordinator string                  `json:"coordinator"`
	StateDir    string                  `json:"state_dir,omitempty"`
	Limits      Limits                  `json:"limits"`
	Workers     []Worker                `json:"workers,omitempty"`
	Signing     map[string]LocalSigning `json:"signing,omitempty"`
}

// Limits bound local resource use for one release run.
type Limits struct {
	MaxParallel   int `json:"max_parallel"`
	MinFreeDiskMB int `json:"min_free_disk_mb"`
}

// Worker is an optional build machine reached over SSH from the
// coordinator. Workers never allocate versions, sign or publish.
// Capabilities must include the OS and arch the worker can build natively
// (e.g. "linux", "amd64") plus any tool tokens targets may require.
// Task is the Go Task command on the worker, inserted verbatim into the
// remote shell command (e.g. "nix run nixpkgs#go-task --"); default "task".
type Worker struct {
	Name         string   `json:"name"`
	SSH          string   `json:"ssh"`
	WorkDir      string   `json:"work_dir"`
	Task         string   `json:"task,omitempty"`
	Capabilities []string `json:"capabilities"`
	MaxJobs      int      `json:"max_jobs"`
	Disabled     bool     `json:"disabled,omitempty"`
}

// TaskCommand returns the worker's Go Task command, applying the default.
func (w Worker) TaskCommand() string {
	if w.Task == "" {
		return "task"
	}
	return w.Task
}

// LocalSigning references signing material by name only: a Developer ID
// identity in the login keychain and a notarytool keychain profile.
type LocalSigning struct {
	Identity      string `json:"identity"`
	NotaryProfile string `json:"notary_profile,omitempty"`
}

func DefaultLocalPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "release-tools", "config.json"), nil
}

func LoadLocal(path string) (*LocalConfig, error) {
	var c LocalConfig
	if err := decodeFile(path, &c); err != nil {
		return nil, err
	}
	return &c, c.Validate()
}

// ResolvedStateDir returns the configured state directory or the default
// $XDG_STATE_HOME/release-tools.
func (c *LocalConfig) ResolvedStateDir() (string, error) {
	if c.StateDir != "" {
		return c.StateDir, nil
	}
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "release-tools"), nil
}

func (c *LocalConfig) Validate() error {
	var p problems
	if c.Schema != LocalSchema {
		p.addf("schema: want %q, got %q", LocalSchema, c.Schema)
	}
	if !idPattern.MatchString(c.Coordinator) {
		p.addf("coordinator: %q is not a lowercase identifier", c.Coordinator)
	}
	if c.StateDir != "" && !filepath.IsAbs(c.StateDir) {
		p.addf("state_dir: must be absolute")
	}
	if c.Limits.MaxParallel < 1 {
		p.addf("limits.max_parallel: must be at least 1")
	}
	if c.Limits.MinFreeDiskMB < 0 {
		p.addf("limits.min_free_disk_mb: must not be negative")
	}
	names := map[string]bool{}
	for i, w := range c.Workers {
		at := "workers[" + strconv.Itoa(i) + "]"
		if !idPattern.MatchString(w.Name) {
			p.addf("%s.name: %q is not a lowercase identifier", at, w.Name)
		}
		if names[w.Name] || w.Name == c.Coordinator {
			p.addf("%s.name: %q is not unique", at, w.Name)
		}
		names[w.Name] = true
		if w.SSH == "" {
			p.addf("%s.ssh: required", at)
		}
		if !filepath.IsAbs(w.WorkDir) {
			p.addf("%s.work_dir: must be absolute", at)
		}
		if w.Task != "" && (strings.TrimSpace(w.Task) == "" || strings.ContainsAny(w.Task, "\n\r")) {
			p.addf("%s.task: must be a single non-blank command line", at)
		}
		if w.MaxJobs < 1 {
			p.addf("%s.max_jobs: must be at least 1", at)
		}
		caps := map[string]bool{}
		for _, cp := range w.Capabilities {
			caps[cp] = true
		}
		if !caps["linux"] && !caps["darwin"] {
			p.addf("%s.capabilities: must include an OS (linux or darwin)", at)
		}
		if !caps["amd64"] && !caps["arm64"] {
			p.addf("%s.capabilities: must include an arch (amd64 or arm64)", at)
		}
	}
	for app, s := range c.Signing {
		if !idPattern.MatchString(app) {
			p.addf("signing: %q is not an app identifier", app)
		}
		if s.Identity == "" {
			p.addf("signing.%s.identity: required", app)
		}
	}
	return p.err()
}

// CanBuild reports whether the worker can build target t natively.
func (w Worker) CanBuild(t Target) bool {
	if w.Disabled {
		return false
	}
	caps := map[string]bool{}
	for _, c := range w.Capabilities {
		caps[c] = true
	}
	if !caps[t.OS] {
		return false
	}
	if t.Arch != "universal" && !caps[t.Arch] {
		return false
	}
	for _, r := range t.Requires {
		if !caps[r] {
			return false
		}
	}
	return true
}
