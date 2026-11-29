package contract

import (
	"strings"
	"time"

	"github.com/alexcatdad/release-tools/internal/calver"
)

const (
	LedgerSchema    = "release-tools/ledger/v1"
	ManifestSchema  = "release-tools/manifest/v1"
	TapUpdateSchema = "release-tools/tap-update/v1"
)

// validVersion accepts a version release-tools allocated: YYYY.MM.DD.N, or
// a legacy YYYY.M.N reserved before the daily scheme, which stays valid so
// existing ledgers, manifests and pending reservations remain readable.
func validVersion(s string) bool {
	if strings.HasPrefix(s, "v") {
		return false
	}
	_, err := calver.Parse(s)
	return err == nil
}

// Release states, in order. A manifest only moves forward; "abandoned" is
// terminal and may be entered from any state before "published".
var States = []string{
	"reserved", "built", "signed", "staged", "published", "tap-updated", "done",
}

const StateAbandoned = "abandoned"

// Ledger is the per-app version allocation record, written only by the
// coordinator that owns it.
type Ledger struct {
	Schema       string         `json:"schema"`
	App          string         `json:"app"`
	Coordinator  string         `json:"coordinator"`
	Floor        string         `json:"floor,omitempty"`
	Counters     map[string]int `json:"counters"`
	Reservations []Reservation  `json:"reservations"`
}

type Reservation struct {
	Version    string    `json:"version"`
	Commit     string    `json:"commit"`
	ReservedAt time.Time `json:"reserved_at"`
	State      string    `json:"state"`
}

// Manifest records one release version from reservation to completion.
// ReservedAt is the precise UTC time; Version carries its UTC date (only
// year and month for a legacy YYYY.M.N version).
// Provenance is always "local": these builds carry no CI attestation.
type Manifest struct {
	Schema       string         `json:"schema"`
	App          string         `json:"app"`
	Repo         string         `json:"repo"`
	Version      string         `json:"version"`
	Tag          string         `json:"tag"`
	ReservedAt   time.Time      `json:"reserved_at"`
	State        string         `json:"state"`
	Provenance   string         `json:"provenance"`
	Tool         ToolInfo       `json:"tool"`
	Source       Source         `json:"source"`
	Toolchains   []Toolchain    `json:"toolchains"`
	Targets      []TargetResult `json:"targets"`
	Checks       []CheckResult  `json:"checks"`
	Notarization []Notarization `json:"notarization,omitempty"`
	Release      *Release       `json:"release,omitempty"`
	Tap          *TapResult     `json:"tap,omitempty"` // single-tap result (older manifests)
	Taps         []TapResult    `json:"taps,omitempty"`
	Steps        []Step         `json:"steps"`
}

type ToolInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Source pins every build input. Tree is the git tree hash of Commit.
type Source struct {
	Commit     string      `json:"commit"`
	Tree       string      `json:"tree"`
	Submodules []Submodule `json:"submodules,omitempty"`
	LFS        bool        `json:"lfs,omitempty"`
	Locks      []FileHash  `json:"locks"`
	TargetIDs  []string    `json:"target_ids"`
}

type Submodule struct {
	Path   string `json:"path"`
	Commit string `json:"commit"`
}

type FileHash struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type Toolchain struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// TargetResult records where a target was built ("coordinator" or
// "worker"; worker names stay in the private log) and its outputs.
type TargetResult struct {
	ID        string     `json:"id"`
	Builder   string     `json:"builder"`
	Status    string     `json:"status"`
	Artifacts []Artifact `json:"artifacts,omitempty"`
}

// Artifact hashes: InputSHA256 is the build task's output (already
// code-signed by the build for signed targets), SHA256 the final
// distributable bytes after notarization stapling.
type Artifact struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Size        int64  `json:"size"`
	InputSHA256 string `json:"input_sha256,omitempty"`
	SHA256      string `json:"sha256"`
}

type CheckResult struct {
	Task   string `json:"task"`
	Status string `json:"status"`
	Log    string `json:"log,omitempty"`
}

type Notarization struct {
	Artifact     string `json:"artifact"`
	SubmissionID string `json:"submission_id"`
	Status       string `json:"status"`
	Stapled      bool   `json:"stapled"`
}

// Release is the GitHub release. It is created as a draft, every asset is
// uploaded and verified by hash, and only then is it published. Assets are
// immutable once Draft is false.
type Release struct {
	ID     int64   `json:"id"`
	URL    string  `json:"url"`
	Draft  bool    `json:"draft"`
	Assets []Asset `json:"assets"`
}

type Asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

type TapResult struct {
	Repo    string `json:"repo"`
	Kind    string `json:"kind,omitempty"`
	Package string `json:"package,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Status  string `json:"status"`
}

type Step struct {
	Name     string     `json:"name"`
	Status   string     `json:"status"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	Error    string     `json:"error,omitempty"`
}

// TapUpdate is the input release-tools hands to the tap repository's
// updater. It only ever describes a published release.
type TapUpdate struct {
	Schema  string `json:"schema"`
	App     string `json:"app"`
	Kind    string `json:"kind"`
	Package string `json:"package"`
	Version string `json:"version"`
	Tag     string `json:"tag"`
	Repo    string `json:"repo"`
	// Host is the release host origin when it is not GitHub, e.g.
	// "https://forgejo.example.net"; asset URLs are under
	// <host>/<repo>/releases/download/<tag>/. Omitted for GitHub.
	Host   string     `json:"host,omitempty"`
	Assets []TapAsset `json:"assets"`
}

type TapAsset struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	Kind   string `json:"kind"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

func LoadManifest(path string) (*Manifest, error) {
	var m Manifest
	if err := decodeFile(path, &m); err != nil {
		return nil, err
	}
	return &m, m.Validate()
}

func validState(s string) bool {
	return s == StateAbandoned || oneOf(s, States...)
}

// StateIndex returns the position of s in States, or -1.
func StateIndex(s string) int {
	for i, v := range States {
		if v == s {
			return i
		}
	}
	return -1
}

func (m *Manifest) Validate() error {
	var p problems
	if m.Schema != ManifestSchema {
		p.addf("schema: want %q, got %q", ManifestSchema, m.Schema)
	}
	if !idPattern.MatchString(m.App) {
		p.addf("app: %q is not a lowercase identifier", m.App)
	}
	if !repoPattern.MatchString(m.Repo) {
		p.addf("repo: %q is not owner/name", m.Repo)
	}
	if !validVersion(m.Version) {
		p.addf("version: %q is not YYYY.MM.DD.N", m.Version)
	}
	if m.Tag != "v"+m.Version {
		p.addf("tag: want %q, got %q", "v"+m.Version, m.Tag)
	}
	if m.ReservedAt.IsZero() {
		p.addf("reserved_at: required")
	} else if v, err := calver.Parse(m.Version); err == nil && !v.MatchesDate(m.ReservedAt) {
		p.addf("reserved_at: %s does not match the version's date", m.ReservedAt.UTC().Format(time.RFC3339))
	}
	if !validState(m.State) {
		p.addf("state: %q is unknown", m.State)
	}
	if m.Provenance != "local" {
		p.addf("provenance: must be \"local\"")
	}
	if !shaPattern.MatchString(m.Source.Commit) {
		p.addf("source.commit: must be a full 40-character commit hash")
	}
	if !shaPattern.MatchString(m.Source.Tree) {
		p.addf("source.tree: must be a full 40-character tree hash")
	}
	for i, l := range m.Source.Locks {
		if !hashPattern.MatchString(l.SHA256) {
			p.addf("source.locks[%d].sha256: not a SHA-256 hex digest", i)
		}
	}
	if len(m.Source.TargetIDs) == 0 {
		p.addf("source.target_ids: the required target list must be recorded")
	}
	built := StateIndex(m.State) >= StateIndex("built")
	for i, t := range m.Targets {
		if !oneOf(t.Builder, "coordinator", "worker") {
			p.addf("targets[%d].builder: %q must be coordinator or worker", i, t.Builder)
		}
		if built && t.Status != "succeeded" {
			p.addf("targets[%d]: state %q requires every target to have succeeded", i, m.State)
		}
		for j, a := range t.Artifacts {
			if !hashPattern.MatchString(a.SHA256) {
				p.addf("targets[%d].artifacts[%d].sha256: not a SHA-256 hex digest", i, j)
			}
		}
	}
	if built && len(m.Targets) != len(m.Source.TargetIDs) {
		p.addf("targets: %d results for %d required targets", len(m.Targets), len(m.Source.TargetIDs))
	}
	if StateIndex(m.State) >= StateIndex("staged") && m.Release == nil {
		p.addf("release: required once staged")
	}
	if r := m.Release; r != nil {
		if StateIndex(m.State) >= StateIndex("published") && r.Draft {
			p.addf("release.draft: must be false once published")
		}
		for i, a := range r.Assets {
			if !hashPattern.MatchString(a.SHA256) {
				p.addf("release.assets[%d].sha256: not a SHA-256 hex digest", i)
			}
		}
	}
	if StateIndex(m.State) >= StateIndex("tap-updated") {
		if m.Tap != nil && m.Tap.Status != "succeeded" {
			p.addf("tap: the tap result must have succeeded once tap-updated")
		}
		for i, t := range m.Taps {
			if t.Status != "succeeded" {
				p.addf("taps[%d]: %s %s must have succeeded once tap-updated", i, t.Kind, t.Package)
			}
		}
	}
	return p.err()
}

// Public returns a copy suitable for publishing as a release asset: log
// paths and step error text are removed.
func (m Manifest) Public() Manifest {
	out := m
	out.Checks = make([]CheckResult, len(m.Checks))
	for i, c := range m.Checks {
		c.Log = ""
		out.Checks[i] = c
	}
	out.Steps = make([]Step, len(m.Steps))
	for i, s := range m.Steps {
		s.Error = ""
		out.Steps[i] = s
	}
	return out
}

func (l *Ledger) Validate() error {
	var p problems
	if l.Schema != LedgerSchema {
		p.addf("schema: want %q, got %q", LedgerSchema, l.Schema)
	}
	if !idPattern.MatchString(l.App) {
		p.addf("app: %q is not a lowercase identifier", l.App)
	}
	if !idPattern.MatchString(l.Coordinator) {
		p.addf("coordinator: %q is not a lowercase identifier", l.Coordinator)
	}
	seen := map[string]bool{}
	for i, r := range l.Reservations {
		if !validVersion(r.Version) {
			p.addf("reservations[%d].version: %q is not YYYY.MM.DD.N", i, r.Version)
		}
		if seen[r.Version] {
			p.addf("reservations[%d].version: %q reserved twice", i, r.Version)
		}
		seen[r.Version] = true
		if !shaPattern.MatchString(r.Commit) {
			p.addf("reservations[%d].commit: must be a full commit hash", i)
		}
		if !oneOf(r.State, "reserved", "published", StateAbandoned) {
			p.addf("reservations[%d].state: %q must be reserved, published or abandoned", i, r.State)
		}
	}
	return p.err()
}

func (u *TapUpdate) Validate() error {
	var p problems
	if u.Schema != TapUpdateSchema {
		p.addf("schema: want %q, got %q", TapUpdateSchema, u.Schema)
	}
	if !oneOf(u.Kind, "formula", "cask") {
		p.addf("kind: %q must be formula or cask", u.Kind)
	}
	if !validVersion(u.Version) || u.Tag != "v"+u.Version {
		p.addf("version/tag: %q/%q is not YYYY.MM.DD.N with a matching v-prefixed tag", u.Version, u.Tag)
	}
	base := GitHubURL
	if u.Host != "" {
		if !validHostURL(u.Host) || strings.HasSuffix(u.Host, "/") || u.Host == GitHubURL {
			p.addf("host: %q must be a non-GitHub https origin without a trailing slash", u.Host)
		}
		base = u.Host
	}
	if len(u.Assets) == 0 {
		p.addf("assets: at least one asset is required")
	}
	for i, a := range u.Assets {
		if u.Kind == "cask" && a.OS != "darwin" {
			p.addf("assets[%d]: a cask only carries darwin assets", i)
		}
		if !strings.HasPrefix(a.URL, base+"/"+u.Repo+"/releases/download/"+u.Tag+"/") {
			p.addf("assets[%d].url: must be an asset of release %s in %s", i, u.Tag, u.Repo)
		}
		if !hashPattern.MatchString(a.SHA256) {
			p.addf("assets[%d].sha256: not a SHA-256 hex digest", i)
		}
	}
	return p.err()
}
