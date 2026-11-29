package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionEncode(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"version", "encode", "v2026.11.05.3"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MACOS_BUNDLE_VERSION=2026.1105.3\n", "MACOS_SHORT_VERSION=2026.1105.3\n", "RELEASE_VERSION=2026.11.05.3\n", "RELEASE_TAG=v2026.11.05.3\n", "RPM_VERSION=2026.11.05.3\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
	if err := run([]string{"version", "encode", "2026.11.5.1"}, &out); err == nil {
		t.Error("zero-padded version accepted")
	}
}

func TestVersionNextIsReadOnly(t *testing.T) {
	stateDir := t.TempDir()
	local := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"schema":"release-tools/local/v1","coordinator":"coordinator-mac","state_dir":"` + stateDir + `","limits":{"max_parallel":1,"min_free_disk_mb":0}}`
	if err := os.WriteFile(local, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	now := time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC)
	if err := versionNext([]string{"--app", "../../examples/app/release.json", "--local", local}, &out, now); err != nil {
		t.Fatal(err)
	}
	if out.String() != "2026.10.24.1\n" {
		t.Fatalf("next = %q", out.String())
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Fatalf("version next wrote state: %v", entries)
	}
}
