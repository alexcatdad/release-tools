package contract

import (
	"path/filepath"
	"strings"
	"testing"
)

func mustLoadApp(t *testing.T) *AppConfig {
	t.Helper()
	c, err := LoadApp("../../examples/app/release.json")
	if err != nil {
		t.Fatalf("example app config: %v", err)
	}
	return c
}

func TestExamplesValidate(t *testing.T) {
	mustLoadApp(t)
	if _, err := LoadLocal("../../examples/local/config.json"); err != nil {
		t.Fatalf("example local config: %v", err)
	}
	if _, err := LoadManifest("../../examples/manifest.json"); err != nil {
		t.Fatalf("example manifest: %v", err)
	}
}

func TestDecodeRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	var c AppConfig
	if err := decode([]byte(`{"schema":"x","surprise":1}`), &c); err == nil {
		t.Fatal("unknown field accepted")
	}
	if err := decode([]byte(`{"schema":"x"} {}`), &c); err == nil {
		t.Fatal("trailing document accepted")
	}
}

func TestReleaseHost(t *testing.T) {
	c := mustLoadApp(t)
	if h := c.ReleaseHost(); h.Kind != "github" || h.URL != GitHubURL {
		t.Fatalf("default host = %+v", h)
	}
	if got := c.ReleaseHost().DownloadURL("o/r", "v2026.11.05.1", "a.zip"); got != "https://github.com/o/r/releases/download/v2026.11.05.1/a.zip" {
		t.Fatalf("github download URL = %s", got)
	}
	c.Host = &Host{Kind: "forgejo", URL: "https://forgejo.example.net/"}
	if err := c.Validate(); err != nil {
		t.Fatalf("forgejo host rejected: %v", err)
	}
	if got := c.ReleaseHost().DownloadURL("o/r", "v2026.11.05.1", "a.zip"); got != "https://forgejo.example.net/o/r/releases/download/v2026.11.05.1/a.zip" {
		t.Fatalf("forgejo download URL = %s", got)
	}
	for _, h := range []Host{
		{Kind: "gitlab", URL: "https://gitlab.com"},
		{Kind: "forgejo"},
		{Kind: "forgejo", URL: "http://forgejo.example.net"},
		{Kind: "forgejo", URL: "https://forgejo.example.net/sub"},
		{Kind: "forgejo", URL: "https://user:pw@forgejo.example.net"},
		{Kind: "forgejo", URL: "https://forgejo.example.net?x=1"},
		{Kind: "github", URL: "https://github.example.com"},
	} {
		c.Host = &h
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "host.") {
			t.Errorf("host %+v accepted: %v", h, err)
		}
	}
}

func TestMigrationFloors(t *testing.T) {
	// The floors of the apps migrating to YYYY.MM.DD.N, plus padded forms.
	for _, floor := range []string{"1.12.3", "0.1.1", "0.3.0", "2026.10.3", "2026.9.17.5", "2026.09.17.5", "2026.11.05.1", "7"} {
		c := mustLoadApp(t)
		c.Migration = &Migration{Floor: floor}
		if err := c.Validate(); err != nil {
			t.Errorf("floor %q rejected: %v", floor, err)
		}
	}
}

func TestAppValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*AppConfig)
		want   string
	}{
		{"schema", func(c *AppConfig) { c.Schema = "v0" }, "schema"},
		{"no targets", func(c *AppConfig) { c.Targets = nil }, "at least one target"},
		{"implicit min os", func(c *AppConfig) { c.Targets[0].MinOS = "" }, "min_os"},
		{"duplicate target", func(c *AppConfig) { c.Targets[1].ID = c.Targets[0].ID }, "duplicate target"},
		{"universal linux", func(c *AppConfig) { c.Targets[1].Arch = "universal" }, "universal"},
		{"reserved artifact name", func(c *AppConfig) { c.Targets[0].Artifacts[0].Name = "SHA256SUMS" }, "reserved"},
		{"artifact path", func(c *AppConfig) { c.Targets[0].Artifacts[0].Name = "../{version}.zip" }, "plain file name"},
		{"shared artifact", func(c *AppConfig) { c.Targets[1].Artifacts[0] = c.Targets[0].Artifacts[0] }, "more than one target"},
		{"prefixed floor", func(c *AppConfig) { c.Migration.Floor = "v1.2.3" }, "migration.floor"},
		{"suffixed floor", func(c *AppConfig) { c.Migration.Floor = "0.1.0-rc.6" }, "migration.floor"},
		{"five-part floor", func(c *AppConfig) { c.Migration.Floor = "2026.11.05.1.1" }, "migration.floor"},
		{"overflowing floor", func(c *AppConfig) { c.Migration.Floor = "99999999999999999999" }, "migration.floor"},
		{"sign linux", func(c *AppConfig) { c.Signing.MacOS.Targets = []string{"linux-amd64"} }, "not a darwin target"},
		{"sign on worker", func(c *AppConfig) { c.Targets[0].Runs = "worker" }, "signing credentials"},
		{"staple without notarize", func(c *AppConfig) { c.Signing.MacOS.Notarize = false; c.Signing.MacOS.Staple = true }, "requires notarize"},
		{"staple binary only", func(c *AppConfig) {
			c.Signing.MacOS.Staple = true
			c.Targets[0].Artifacts = []ArtifactSpec{{Name: "app-{version}", Kind: "binary"}, {Name: "app-{version}.tar.gz", Kind: "tar.gz"}}
		}, "no zip, dmg or pkg artifact to staple"},
		{"sign rpm", func(c *AppConfig) { c.Targets[0].Artifacts[0].Kind = "rpm" }, "cannot be signed"},
		{"entitlements outside repo", func(c *AppConfig) { c.Signing.MacOS.Entitlements = "../e.plist" }, "inside the repository"},
		{"cask without darwin", func(c *AppConfig) {
			c.Tap.Kind = "cask"
			c.Signing = nil
			c.Targets = c.Targets[1:]
		}, "casks take only darwin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := mustLoadApp(t)
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestLocalValidationAndWorkerMatching(t *testing.T) {
	c, err := LoadLocal("../../examples/local/config.json")
	if err != nil {
		t.Fatal(err)
	}
	app := mustLoadApp(t)
	darwin, linux := app.Targets[0], app.Targets[1]
	fedora, nix := c.Workers[0], c.Workers[1]
	if !fedora.CanBuild(linux) {
		t.Error("fedora worker should build the linux target")
	}
	if fedora.CanBuild(darwin) {
		t.Error("linux worker must not build a darwin target")
	}
	if nix.CanBuild(linux) {
		t.Error("disabled worker without rpmbuild must not build")
	}

	if fedora.TaskCommand() != "task" || nix.TaskCommand() != "nix run nixpkgs#go-task --" {
		t.Errorf("task commands = %q, %q", fedora.TaskCommand(), nix.TaskCommand())
	}

	c.Workers[0].Capabilities = []string{"rpmbuild"}
	c.Workers[1].Name = c.Coordinator
	c.Workers[1].Task = "task\nrm -rf /"
	c.Limits.MaxParallel = 0
	err = c.Validate()
	for _, want := range []string{"must include an OS", "must include an arch", "not unique", "max_parallel", "workers[1].task"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
}

func TestManifestValidation(t *testing.T) {
	load := func(t *testing.T) *Manifest {
		m, err := LoadManifest("../../examples/manifest.json")
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	cases := []struct {
		name   string
		mutate func(*Manifest)
		want   string
	}{
		{"padded counter", func(m *Manifest) { m.Version, m.Tag = "2026.10.24.01", "v2026.10.24.01" }, "YYYY.MM.DD.N"},
		{"unpadded day", func(m *Manifest) { m.Version, m.Tag = "2026.10.4.1", "v2026.10.4.1" }, "YYYY.MM.DD.N"},
		{"legacy leading zero", func(m *Manifest) { m.Version, m.Tag = "2026.09.1", "v2026.09.1" }, "YYYY.MM.DD.N"},
		{"prefixed version", func(m *Manifest) { m.Version, m.Tag = "v2026.10.24.1", "vv2026.10.24.1" }, "YYYY.MM.DD.N"},
		{"tag mismatch", func(m *Manifest) { m.Tag = "v2026.10.24.2" }, "tag"},
		{"day mismatch", func(m *Manifest) { m.ReservedAt = m.ReservedAt.AddDate(0, 0, 1) }, "version's date"},
		{"legacy month mismatch", func(m *Manifest) {
			m.Version, m.Tag = "2026.10.1", "v2026.10.1"
			m.ReservedAt = m.ReservedAt.AddDate(0, 1, 0)
		}, "version's date"},
		{"ci provenance", func(m *Manifest) { m.Provenance = "github-actions" }, "provenance"},
		{"short commit", func(m *Manifest) { m.Source.Commit = "abc123" }, "source.commit"},
		{"missing target", func(m *Manifest) { m.Source.TargetIDs = append(m.Source.TargetIDs, "linux-amd64") }, "required targets"},
		{"failed target", func(m *Manifest) { m.Targets[0].Status = "failed" }, "every target"},
		{"published draft", func(m *Manifest) { m.Release.Draft = true }, "draft"},
		{"staged without release", func(m *Manifest) { m.State = "staged"; m.Release = nil }, "required once staged"},
		{"tap failed", func(m *Manifest) { m.State = "tap-updated"; m.Tap = &TapResult{Status: "failed"} }, "tap"},
	}
	// A manifest written by v0.2.x (legacy YYYY.M.N) must stay valid.
	legacy := load(t)
	legacy.Version, legacy.Tag = "2026.10.1", "v2026.10.1"
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy manifest rejected: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := load(t)
			tc.mutate(m)
			err := m.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPublicManifestRedacts(t *testing.T) {
	m := Manifest{
		Checks: []CheckResult{{Task: "check", Log: "/private/log"}},
		Steps:  []Step{{Name: "upload", Error: "dial tcp worker:22"}},
	}
	p := m.Public()
	if p.Checks[0].Log != "" || p.Steps[0].Error != "" {
		t.Fatalf("public manifest leaks: %+v", p)
	}
	if m.Checks[0].Log == "" {
		t.Fatal("Public mutated the original")
	}
}

func TestLedgerAndTapUpdate(t *testing.T) {
	commit := strings.Repeat("a", 40)
	l := Ledger{
		Schema: LedgerSchema, App: "example-app", Coordinator: "coordinator-mac",
		Counters: map[string]int{"2026-10": 1, "2026-11-05": 1},
		Reservations: []Reservation{
			{Version: "2026.10.1", Commit: commit, State: "published"},
			{Version: "2026.11.05.1", Commit: commit, State: "published"},
		},
	}
	if err := l.Validate(); err != nil {
		t.Fatalf("ledger mixing legacy and daily versions rejected: %v", err)
	}
	l.Reservations = append(l.Reservations, Reservation{Version: "2026.11.05.1", Commit: commit, State: "reserved"})
	if err := l.Validate(); err == nil || !strings.Contains(err.Error(), "reserved twice") {
		t.Fatalf("want duplicate reservation error, got %v", err)
	}

	u := TapUpdate{
		Schema: TapUpdateSchema, App: "example-app", Kind: "cask", Package: "example-app",
		Version: "2026.11.05.1", Tag: "v2026.11.05.1", Repo: "example-org/example-app",
		Assets: []TapAsset{{
			OS: "darwin", Arch: "arm64", Kind: "zip",
			URL:    "https://github.com/example-org/example-app/releases/download/v2026.11.05.1/a.zip",
			SHA256: strings.Repeat("b", 64),
		}},
	}
	if err := u.Validate(); err != nil {
		t.Fatalf("valid tap update rejected: %v", err)
	}
	fj := u
	fj.Assets = []TapAsset{u.Assets[0]}
	fj.Host = "https://forgejo.example.net"
	if err := fj.Validate(); err == nil || !strings.Contains(err.Error(), "must be an asset of release") {
		t.Fatalf("github URL accepted for a forgejo host: %v", err)
	}
	fj.Assets[0].URL = "https://forgejo.example.net/example-org/example-app/releases/download/v2026.11.05.1/a.zip"
	if err := fj.Validate(); err != nil {
		t.Fatalf("forgejo tap update rejected: %v", err)
	}
	for _, h := range []string{"https://github.com", "http://forgejo.example.net", "https://forgejo.example.net/"} {
		fj.Host = h
		if err := fj.Validate(); err == nil || !strings.Contains(err.Error(), "host:") {
			t.Errorf("host %q accepted: %v", h, err)
		}
	}
	u.Assets[0].OS = "linux"
	u.Assets[0].URL = "https://example.test/tmp/a.zip"
	err := u.Validate()
	for _, want := range []string{"only carries darwin", "must be an asset of release"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
}

func TestDefaultPathsHonourXDG(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	p, err := DefaultLocalPath()
	if err != nil || p != filepath.Join(dir, "release-tools", "config.json") {
		t.Fatalf("DefaultLocalPath = %q, %v", p, err)
	}
	s, err := (&LocalConfig{}).ResolvedStateDir()
	if err != nil || s != filepath.Join(dir, "release-tools") {
		t.Fatalf("ResolvedStateDir = %q, %v", s, err)
	}
}

func TestUnversionedArtifactNamesAllowed(t *testing.T) {
	c := mustLoadApp(t)
	c.Targets[0].Artifacts[0].Name = "example-app-darwin-arm64.zip"
	if err := c.Validate(); err != nil {
		t.Fatalf("unversioned name rejected: %v", err)
	}
}
