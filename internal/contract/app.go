package contract

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/alexcatdad/release-tools/internal/calver"
)

const AppSchema = "release-tools/app/v1"

// AppConfig is committed in each application repository as release.json.
// It holds only public, non-identifying information.
type AppConfig struct {
	Schema    string     `json:"schema"`
	App       string     `json:"app"`
	Repo      string     `json:"repo"`
	Host      *Host      `json:"host,omitempty"`
	Checks    []string   `json:"checks"`
	Targets   []Target   `json:"targets"`
	Migration *Migration `json:"migration,omitempty"`
	Signing   *Signing   `json:"signing,omitempty"`
	Tap       *Tap       `json:"tap,omitempty"`
	Taps      []Tap      `json:"taps,omitempty"`
	Deploy    *Deploy    `json:"deploy,omitempty"`
}

// Host is where releases are published: GitHub (the default) or a
// Forgejo instance. Repo names the repository on that host. The source
// commit must be pushed there before publishing.
type Host struct {
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
}

const GitHubURL = "https://github.com"

// ReleaseHost returns the configured host with defaults applied: GitHub at
// https://github.com when unset, and the URL without a trailing slash.
func (c *AppConfig) ReleaseHost() Host {
	if c.Host == nil || c.Host.Kind == "" || c.Host.Kind == "github" {
		return Host{Kind: "github", URL: GitHubURL}
	}
	return Host{Kind: c.Host.Kind, URL: strings.TrimSuffix(c.Host.URL, "/")}
}

// DownloadURL is the public URL of a release asset. GitHub and Forgejo use
// the same form: <host>/<owner>/<repo>/releases/download/<tag>/<name>.
func (h Host) DownloadURL(repo, tag, name string) string {
	return h.URL + "/" + repo + "/releases/download/" + tag + "/" + name
}

// validHostURL accepts an https origin with no credentials, path, query or
// fragment, e.g. https://forgejo.example.net.
func validHostURL(s string) bool {
	u, err := url.Parse(strings.TrimSuffix(s, "/"))
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery
}

// Target is one distributable build. Where it may be built:
//
//	local  - only on the coordinator (default; required for macOS signing inputs)
//	any    - on the coordinator or on a worker that has the capabilities
//	worker - only on a worker (e.g. a native Fedora build)
type Target struct {
	ID           string         `json:"id"`
	OS           string         `json:"os"`
	Arch         string         `json:"arch"`
	MinOS        string         `json:"min_os"`
	Runs         string         `json:"runs,omitempty"`
	Requires     []string       `json:"requires,omitempty"`
	BuildTask    string         `json:"build_task"`
	ValidateTask string         `json:"validate_task,omitempty"`
	Packages     []string       `json:"packages,omitempty"`
	Artifacts    []ArtifactSpec `json:"artifacts"`
}

// ArtifactSpec names a file the build task must write into $RELEASE_OUT.
// "{version}" in Name, if present, is replaced with the reserved version.
// Names only need to be unique within a release, so apps may keep
// unversioned names that existing package definitions expect.
type ArtifactSpec struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Migration seeds CalVer above an app's existing releases.
// Floor is the numeric core of the highest existing release, in any dotted
// numeric scheme with up to four components, zero-padded or not (e.g.
// "1.12.3", "0.1.1", "2026.10.3", "2026.9.17.5" or "2026.09.17.5"); the
// first YYYY.MM.DD.N version must sort above it.
type Migration struct {
	Floor        string `json:"floor"`
	StartCounter int    `json:"start_counter,omitempty"`
}

type Signing struct {
	MacOS *MacOSSigning `json:"macos,omitempty"`
}

// MacOSSigning lists the darwin targets to sign. The signing identity and
// notary profile come from the local config, never from the repository.
type MacOSSigning struct {
	Targets      []string `json:"targets"`
	Entitlements string   `json:"entitlements,omitempty"`
	Notarize     bool     `json:"notarize"`
	Staple       bool     `json:"staple"`
}

// Tap describes a Homebrew package updated after publication. Targets
// optionally limits which targets' artifacts it receives (default: every
// eligible target; casks only ever receive darwin targets).
type Tap struct {
	Repo    string   `json:"repo"`
	Kind    string   `json:"kind"`
	Package string   `json:"package"`
	Targets []string `json:"targets,omitempty"`
}

// AllTaps returns `tap` followed by `taps`.
func (c *AppConfig) AllTaps() []Tap {
	var out []Tap
	if c.Tap != nil {
		out = append(out, *c.Tap)
	}
	return append(out, c.Taps...)
}

// Includes reports whether the tap receives target tg's artifacts.
func (t Tap) Includes(tg Target) bool {
	if t.Kind == "cask" && tg.OS != "darwin" {
		return false
	}
	if len(t.Targets) == 0 {
		return true
	}
	for _, id := range t.Targets {
		if id == tg.ID {
			return true
		}
	}
	return false
}

type Deploy struct {
	Task string `json:"task"`
}

var (
	floorPattern    = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
	artifactPattern = regexp.MustCompile(`^[A-Za-z0-9._{}+-]+$`)
)

func LoadApp(path string) (*AppConfig, error) {
	var c AppConfig
	if err := decodeFile(path, &c); err != nil {
		return nil, err
	}
	return &c, c.Validate()
}

func (c *AppConfig) Validate() error {
	var p problems
	if c.Schema != AppSchema {
		p.addf("schema: want %q, got %q", AppSchema, c.Schema)
	}
	if !idPattern.MatchString(c.App) {
		p.addf("app: %q is not a lowercase identifier", c.App)
	}
	if !repoPattern.MatchString(c.Repo) {
		p.addf("repo: %q is not owner/name", c.Repo)
	}
	if h := c.Host; h != nil {
		switch h.Kind {
		case "github":
			if h.URL != "" && strings.TrimSuffix(h.URL, "/") != GitHubURL {
				p.addf("host.url: github releases are always on %s", GitHubURL)
			}
		case "forgejo":
			if !validHostURL(h.URL) {
				p.addf("host.url: %q must be an https origin without path, e.g. https://forgejo.example.net", h.URL)
			}
		default:
			p.addf("host.kind: %q must be github or forgejo", h.Kind)
		}
	}
	for i, t := range c.Checks {
		if strings.TrimSpace(t) == "" {
			p.addf("checks[%d]: empty task name", i)
		}
	}
	if len(c.Targets) == 0 {
		p.addf("targets: at least one target is required")
	}
	targets := map[string]Target{}
	artifacts := map[string]bool{}
	for i, t := range c.Targets {
		at := func(field string) string { return "targets[" + strconv.Itoa(i) + "]." + field }
		if !idPattern.MatchString(t.ID) {
			p.addf("%s: %q is not a lowercase identifier", at("id"), t.ID)
		}
		if _, dup := targets[t.ID]; dup {
			p.addf("%s: duplicate target %q", at("id"), t.ID)
		}
		targets[t.ID] = t
		if !oneOf(t.OS, "darwin", "linux") {
			p.addf("%s: %q must be darwin or linux", at("os"), t.OS)
		}
		if !oneOf(t.Arch, "arm64", "amd64", "universal") {
			p.addf("%s: %q must be arm64, amd64 or universal", at("arch"), t.Arch)
		}
		if t.Arch == "universal" && t.OS != "darwin" {
			p.addf("%s: universal is only valid for darwin", at("arch"))
		}
		if t.MinOS == "" {
			p.addf("%s: minimum OS must be declared explicitly", at("min_os"))
		}
		if !oneOf(t.Runs, "", "local", "any", "worker") {
			p.addf("%s: %q must be local, any or worker", at("runs"), t.Runs)
		}
		if t.BuildTask == "" {
			p.addf("%s: required", at("build_task"))
		}
		if len(t.Artifacts) == 0 {
			p.addf("%s: at least one artifact is required", at("artifacts"))
		}
		for j, a := range t.Artifacts {
			if !artifactPattern.MatchString(a.Name) || strings.Contains(a.Name, "..") {
				p.addf("%s[%d].name: %q must be a plain file name", at("artifacts"), j, a.Name)
			}
			if a.Name == "SHA256SUMS" || strings.HasSuffix(a.Name, ".manifest.json") {
				p.addf("%s[%d].name: %q is reserved for files reltool adds to every release", at("artifacts"), j, a.Name)
			}
			if artifacts[a.Name] {
				p.addf("%s[%d].name: %q is produced by more than one target", at("artifacts"), j, a.Name)
			}
			artifacts[a.Name] = true
			if !oneOf(a.Kind, "binary", "tar.gz", "zip", "dmg", "pkg", "rpm") {
				p.addf("%s[%d].kind: %q is not a supported artifact kind", at("artifacts"), j, a.Kind)
			}
		}
	}
	if m := c.Migration; m != nil {
		if !floorPattern.MatchString(m.Floor) {
			p.addf("migration.floor: %q must be 1 to 4 dotted numbers without prefix or suffix", m.Floor)
		} else if _, err := calver.Compare(m.Floor, m.Floor); err != nil {
			p.addf("migration.floor: %v", err)
		}
		if m.StartCounter < 0 {
			p.addf("migration.start_counter: must not be negative")
		}
	}
	if s := c.Signing; s != nil && s.MacOS != nil {
		if len(s.MacOS.Targets) == 0 {
			p.addf("signing.macos.targets: at least one target is required")
		}
		for _, id := range s.MacOS.Targets {
			t, ok := targets[id]
			if !ok {
				p.addf("signing.macos.targets: unknown target %q", id)
			} else if t.OS != "darwin" {
				p.addf("signing.macos.targets: %q is not a darwin target", id)
			} else if t.Runs == "worker" {
				p.addf("signing.macos.targets: %q must be built where signing credentials live (runs: local or any)", id)
			}
		}
		if e := s.MacOS.Entitlements; e != "" && !filepath.IsLocal(e) {
			p.addf("signing.macos.entitlements: %q must be a path inside the repository", e)
		}
		if s.MacOS.Staple && !s.MacOS.Notarize {
			p.addf("signing.macos.staple: requires notarize")
		}
		for _, id := range s.MacOS.Targets {
			t, ok := targets[id]
			if !ok {
				continue
			}
			stapleable := false
			for _, a := range t.Artifacts {
				if !oneOf(a.Kind, "binary", "tar.gz", "zip", "dmg", "pkg") {
					p.addf("signing.macos.targets: %q artifact %q of kind %s cannot be signed", id, a.Name, a.Kind)
				}
				stapleable = stapleable || Stapleable(a.Kind)
			}
			if s.MacOS.Staple && !stapleable {
				p.addf("signing.macos.staple: target %q has no zip, dmg or pkg artifact to staple", id)
			}
		}
	}
	seenTaps := map[string]bool{}
	for i, t := range c.AllTaps() {
		at := "tap"
		if c.Tap == nil || i > 0 {
			at = "taps[" + strconv.Itoa(i-boolInt(c.Tap != nil)) + "]"
		}
		if !repoPattern.MatchString(t.Repo) {
			p.addf("%s.repo: %q is not owner/name", at, t.Repo)
		}
		if !oneOf(t.Kind, "formula", "cask") {
			p.addf("%s.kind: %q must be formula or cask", at, t.Kind)
		}
		if !idPattern.MatchString(t.Package) {
			p.addf("%s.package: %q is not a lowercase identifier", at, t.Package)
		}
		key := t.Repo + "/" + t.Kind + "/" + t.Package
		if seenTaps[key] {
			p.addf("%s: %s %s in %s is configured twice", at, t.Kind, t.Package, t.Repo)
		}
		seenTaps[key] = true
		for _, id := range t.Targets {
			if _, ok := targets[id]; !ok {
				p.addf("%s.targets: unknown target %q", at, id)
			}
		}
		eligible := false
		for _, tg := range c.Targets {
			eligible = eligible || t.Includes(tg)
		}
		if !eligible {
			p.addf("%s: no target supplies artifacts for this %s (casks take only darwin targets)", at, t.Kind)
		}
	}
	if d := c.Deploy; d != nil && d.Task == "" {
		p.addf("deploy.task: required when deploy is set")
	}
	return p.err()
}

// Stapleable reports whether a notarization ticket can be stapled to an
// artifact of this kind (a zip is stapled through the app inside it).
func Stapleable(kind string) bool {
	return oneOf(kind, "zip", "dmg", "pkg")
}

// RunsOn reports where a target may build, applying the default.
func (t Target) RunsOn() string {
	if t.Runs == "" {
		return "local"
	}
	return t.Runs
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
