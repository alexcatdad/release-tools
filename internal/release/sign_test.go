//go:build unix

package release

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// Fake Apple tools. A file counts as signed when the build wrote the
// fixture identity into it; a zip "contains" Fixture.app whose payload is
// the zip's bytes; stapling appends a ticket. Every call is logged as one
// token to $FAKE_TOOL_LOG.
var fakeTools = map[string]string{
	"codesign": `#!/bin/sh
echo codesign >> "$FAKE_TOOL_LOG"
for p; do :; done
f=$p; [ -d "$p" ] && f=$p/Contents/payload
grep -q '^sig=Developer ID' "$f" || { echo "$p: code object is not signed at all" >&2; exit 1; }
`,
	"pkgutil": `#!/bin/sh
echo pkgutil >> "$FAKE_TOOL_LOG"
grep -q '^sig=Developer ID' "$2" && echo "Status: signed by a developer certificate" || { echo "Status: no signature"; exit 1; }
`,
	"ditto": `#!/bin/sh
echo "ditto$1" >> "$FAKE_TOOL_LOG"
case "$1" in
-x) mkdir -p "$4/Fixture.app/Contents" && cp "$3" "$4/Fixture.app/Contents/payload" ;;
-c) shift 2; [ "$1" = --keepParent ] && shift
    if [ -d "$1" ]; then cat "$1"/Contents/* > "$2"; else cp "$1" "$2"; fi ;;
*) exit 2 ;;
esac
`,
	"xcrun": `#!/bin/sh
echo "xcrun-$1-$2" >> "$FAKE_TOOL_LOG"
case "$1 $2" in
"notarytool submit") [ -f "$3" ] || exit 1
  echo '{"id":"sub-0001","message":"Successfully uploaded file","path":"'"$3"'"}' ;;
"notarytool wait")
  if [ "$FAKE_NOTARY" = interrupt ] && [ ! -f "$FAKE_STATE/interrupted" ]; then
    touch "$FAKE_STATE/interrupted"; echo "connection lost" >&2; exit 1
  fi
  st=Accepted; [ "$FAKE_NOTARY" = invalid ] && st=Invalid
  echo '{"id":"'"$3"'","status":"'"$st"'","message":"Processing complete"}' ;;
"notarytool log") echo '{"jobId":"'"$3"'","status":"Invalid","issues":[{"message":"The signature is invalid."}]}' ;;
"stapler staple") if [ -d "$3" ]; then echo ticket > "$3/Contents/ticket"; else echo ticket >> "$3"; fi ;;
"stapler validate") if [ -d "$3" ]; then [ -f "$3/Contents/ticket" ]; else grep -q '^ticket$' "$3"; fi ;;
*) exit 2 ;;
esac
`,
}

const fixtureIdentity = "Developer ID Application: Example (EXAMPLE123)"

// enableSigning installs the fake tools first on PATH and configures
// signing for the darwin target.
func (f *fixture) enableSigning(notarize, staple bool) {
	f.t.Helper()
	bin := filepath.Join(f.root, "signbin")
	stateDir := filepath.Join(f.root, "fakestate")
	for _, d := range []string{bin, stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	for name, script := range fakeTools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	f.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.t.Setenv("FAKE_TOOL_LOG", filepath.Join(f.root, "tools.log"))
	f.t.Setenv("FAKE_STATE", stateDir)
	f.t.Setenv("FAKE_NOTARY", "")
	f.runner.App.Signing = &contract.Signing{MacOS: &contract.MacOSSigning{
		Targets: []string{"darwin-arm64"}, Entitlements: "packaging/entitlements.plist", Notarize: notarize, Staple: staple}}
	f.runner.Local.Signing = map[string]contract.LocalSigning{"fixture": {Identity: fixtureIdentity, NotaryProfile: "fixture-notary"}}
	if err := f.runner.App.Validate(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) toolCalls() []string {
	data, _ := os.ReadFile(filepath.Join(f.root, "tools.log"))
	return strings.Fields(string(data))
}

func (f *fixture) artifact(m *contract.Manifest, target string) contract.Artifact {
	for _, tr := range m.Targets {
		if tr.ID == target {
			return tr.Artifacts[0]
		}
	}
	f.t.Fatalf("no target %s", target)
	return contract.Artifact{}
}

func TestSignNotarizeStapleZip(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, true)
	t.Setenv("MACOS_SIGNING_IDENTITY", "inherited-from-shell")
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "signed" {
		t.Fatalf("state = %s", m.State)
	}
	a := f.artifact(m, "darwin-arm64")
	file := filepath.Join(f.runner.artifactDir(m.Version), a.Name)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	sum, size, _ := hashFile(file)
	if a.SHA256 != sum || a.Size != size || a.InputSHA256 == a.SHA256 {
		t.Fatalf("hashes: input %s final %s file %s", a.InputSHA256, a.SHA256, sum)
	}
	if !strings.Contains(string(data), "sig="+fixtureIdentity+"\n") || !strings.HasSuffix(string(data), "ticket\n") {
		t.Fatalf("artifact not signed and stapled: %q", data)
	}
	if !strings.Contains(string(data), "/src/packaging/entitlements.plist\n") {
		t.Fatalf("entitlements path not passed: %q", data)
	}
	if n := m.Notarization; len(n) != 1 || n[0] != (contract.Notarization{Artifact: a.Name, SubmissionID: "sub-0001", Status: "Accepted", Stapled: true}) {
		t.Fatalf("notarization = %+v", n)
	}

	// The unsigned target gets no identity, not even one from the shell.
	l := f.artifact(m, "linux-amd64")
	ldata, _ := os.ReadFile(filepath.Join(f.runner.artifactDir(m.Version), l.Name))
	if !strings.Contains(string(ldata), "sig=none\nent=\n") || l.InputSHA256 != l.SHA256 {
		t.Fatalf("unsigned target: %q %+v", ldata, l)
	}

	calls := f.toolCalls()
	if count(calls, "xcrun-notarytool-submit") != 1 || count(calls, "xcrun-notarytool-wait") != 1 ||
		count(calls, "xcrun-stapler-staple") != 1 || count(calls, "xcrun-stapler-validate") != 1 {
		t.Fatalf("tool calls: %v", calls)
	}
	for _, s := range []string{"sign:", "notarize:", "staple:"} {
		found := false
		for _, st := range m.Steps {
			found = found || (st.Name == s+a.Name && st.Status == "succeeded")
		}
		if !found {
			t.Errorf("step %s%s missing: %+v", s, a.Name, m.Steps)
		}
	}
	if entries, _ := os.ReadDir(f.runner.artifactDir(m.Version)); len(entries) != 2 {
		t.Fatalf("artifacts dir: %v", entries)
	}
	if entries, _ := os.ReadDir(f.runner.workDir(m.Version)); len(entries) != 0 {
		t.Fatalf("work dir not cleaned: %v", entries)
	}
}

func TestSignDmg(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, true)
	t.Setenv("FAKE_DARWIN_EXT", "dmg")
	f.runner.App.Targets[0].Artifacts = []contract.ArtifactSpec{{Name: "fixture-{version}-darwin-arm64.dmg", Kind: "dmg"}}
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	a := f.artifact(m, "darwin-arm64")
	data, _ := os.ReadFile(filepath.Join(f.runner.artifactDir(m.Version), a.Name))
	if !strings.HasSuffix(string(data), "ticket\n") || a.InputSHA256 == a.SHA256 || !m.Notarization[0].Stapled {
		t.Fatalf("dmg not stapled: %q %+v %+v", data, a, m.Notarization)
	}
	calls := f.toolCalls()
	if count(calls, "ditto-x") != 0 || count(calls, "codesign") != 1 || count(calls, "xcrun-stapler-staple") != 1 {
		t.Fatalf("tool calls: %v", calls)
	}
}

func TestUnsignedArtifactFails(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, false)
	t.Setenv("FAKE_UNSIGNED", "1")
	m, err := f.runner.Prepare(context.Background(), "HEAD")
	if err == nil || !strings.Contains(err.Error(), "is not validly signed") {
		t.Fatalf("got %v", err)
	}
	if m.State != "built" || count(f.toolCalls(), "xcrun-notarytool-submit") != 0 {
		t.Fatalf("state %s, calls %v", m.State, f.toolCalls())
	}
}

func TestNotarizationRejected(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, true)
	t.Setenv("FAKE_NOTARY", "invalid")
	ctx := context.Background()
	_, err := f.runner.Prepare(ctx, "HEAD")
	if err == nil || !strings.Contains(err.Error(), "sub-0001 is Invalid") {
		t.Fatalf("got %v", err)
	}
	m, _ := f.runner.Store.LoadManifest("fixture", "2026.10.24.1")
	name := f.artifact(m, "darwin-arm64").Name
	log, err := os.ReadFile(filepath.Join(f.runner.logDir(m.Version), "notary-"+name+".json"))
	if err != nil || !strings.Contains(string(log), "signature is invalid") {
		t.Fatalf("notary log: %q, %v", log, err)
	}
	if m.State != "built" || m.Notarization[0].Status != "Invalid" {
		t.Fatalf("manifest: %s %+v", m.State, m.Notarization)
	}
	// A rejected submission is final: resume neither resubmits nor waits.
	if _, err := f.runner.Resume(ctx); err == nil {
		t.Fatal("resume accepted a rejected submission")
	}
	calls := f.toolCalls()
	if count(calls, "xcrun-notarytool-submit") != 1 || count(calls, "xcrun-notarytool-wait") != 1 {
		t.Fatalf("tool calls: %v", calls)
	}
}

func TestNotarizationResumeWaitsOnSameSubmission(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, true)
	t.Setenv("FAKE_NOTARY", "interrupt")
	ctx := context.Background()
	if _, err := f.runner.Prepare(ctx, "HEAD"); err == nil || !strings.Contains(err.Error(), "resume waits on the same submission") {
		t.Fatalf("got %v", err)
	}
	m, _ := f.runner.Store.LoadManifest("fixture", "2026.10.24.1")
	if len(m.Notarization) != 1 || m.Notarization[0].SubmissionID != "sub-0001" || m.Notarization[0].Status != "In Progress" {
		t.Fatalf("submission not recorded before waiting: %+v", m.Notarization)
	}
	m, err := f.runner.Resume(ctx)
	if err != nil || m.State != "signed" || m.Notarization[0].Status != "Accepted" {
		t.Fatalf("resume = %+v, %v", m, err)
	}
	calls := f.toolCalls()
	if count(calls, "xcrun-notarytool-submit") != 1 || count(calls, "xcrun-notarytool-wait") != 2 {
		t.Fatalf("tool calls: %v", calls)
	}
	if count(f.taskCalls(), "build:darwin-arm64") != 1 {
		t.Fatalf("resume rebuilt: %v", f.taskCalls())
	}
}

func TestSigningPreflight(t *testing.T) {
	f := newFixture(t)
	f.enableSigning(true, false)
	f.runner.Local.Signing["fixture"] = contract.LocalSigning{Identity: fixtureIdentity}
	f.runner.HostOS = "linux"
	rep, err := f.runner.Check(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	msg := rep.Err().Error()
	for _, want := range []string{"no local notary_profile", "darwin coordinator"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %s", want, msg)
		}
	}
	if strings.Contains(msg, fixtureIdentity) {
		t.Errorf("preflight leaked the identity: %s", msg)
	}
}
