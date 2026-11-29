//go:build unix

package release

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alexcatdad/release-tools/internal/contract"
)

// Signing environment handed only to the build task of signed targets.
const (
	envIdentity     = "MACOS_SIGNING_IDENTITY"
	envEntitlements = "MACOS_ENTITLEMENTS"
)

// execTool is the default Runner.Exec: it returns stdout and folds stderr
// into the error.
func execTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, err
}

func (r *Runner) macSigning() *contract.MacOSSigning {
	if s := r.App.Signing; s != nil {
		return s.MacOS
	}
	return nil
}

func (r *Runner) signsTarget(id string) bool {
	ms := r.macSigning()
	return ms != nil && slices.Contains(ms.Targets, id)
}

// signingEnv returns the build environment for a signed target, or nil.
// The build task signs with it; reltool only verifies afterwards.
func (r *Runner) signingEnv(t contract.Target, base string) []string {
	if !r.signsTarget(t.ID) {
		return nil
	}
	env := []string{envIdentity + "=" + r.Local.Signing[r.App.App].Identity}
	if e := r.macSigning().Entitlements; e != "" {
		env = append(env, envEntitlements+"="+filepath.Join(base, "src", e))
	}
	return env
}

// stageSign verifies, notarizes and staples every artifact of every signed
// target. Each operation is its own step, so a resumed run skips finished
// work; a notarization submission is recorded before waiting on it and is
// never repeated.
func (r *Runner) stageSign(ctx context.Context, m *contract.Manifest) error {
	ms := r.macSigning()
	if ms == nil {
		return r.step(m, "sign", func() error { return nil })
	}
	if err := os.MkdirAll(r.logDir(m.Version), 0o700); err != nil {
		return err
	}
	for ti := range m.Targets {
		if !r.signsTarget(m.Targets[ti].ID) {
			continue
		}
		for ai := range m.Targets[ti].Artifacts {
			if err := r.signArtifact(ctx, m, ms, &m.Targets[ti].Artifacts[ai]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) signArtifact(ctx context.Context, m *contract.Manifest, ms *contract.MacOSSigning, a *contract.Artifact) error {
	file := filepath.Join(r.artifactDir(m.Version), a.Name)
	logPath := filepath.Join(r.logDir(m.Version), "sign-"+a.Name+".log")
	if err := r.step(m, "sign:"+a.Name, func() error { return r.verify(ctx, m, a, file, logPath) }); err != nil {
		return err
	}
	if ms.Notarize {
		if err := r.step(m, "notarize:"+a.Name, func() error { return r.notarize(ctx, m, a, file, logPath) }); err != nil {
			return err
		}
	}
	if ms.Staple && contract.Stapleable(a.Kind) {
		if err := r.step(m, "staple:"+a.Name, func() error { return r.staple(ctx, m, a, file, logPath) }); err != nil {
			return err
		}
	}
	// InputSHA256 stays the build output; SHA256 is what gets distributed.
	sum, size, err := hashFile(file)
	if err != nil {
		return err
	}
	a.SHA256, a.Size = sum, size
	return nil
}

// tool runs an external tool through r.Exec and appends its output to the
// artifact's private log. Errors name the operation and the log, never the
// arguments, so identity and profile names stay out of step errors.
func (r *Runner) tool(ctx context.Context, logPath, op, name string, args ...string) ([]byte, error) {
	out, err := r.Exec(ctx, name, args...)
	if f, ferr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
		fmt.Fprintf(f, "$ %s\n%s", op, out)
		if err != nil {
			fmt.Fprintf(f, "error: %v\n", err)
		}
		_ = f.Close()
	}
	if err != nil {
		return out, fmt.Errorf("%s failed (see %s)", op, logPath)
	}
	return out, nil
}

// verify fails unless the artifact carries a valid signature. Archives are
// extracted and every app bundle and Mach-O file inside is checked.
func (r *Runner) verify(ctx context.Context, m *contract.Manifest, a *contract.Artifact, file, logPath string) error {
	notSigned := func(err error) error { return fmt.Errorf("artifact %s is not validly signed: %w", a.Name, err) }
	switch a.Kind {
	case "pkg":
		out, err := r.tool(ctx, logPath, "pkgutil --check-signature", "pkgutil", "--check-signature", file)
		if err == nil && bytes.Contains(out, []byte("no signature")) {
			err = fmt.Errorf("pkgutil reports no signature (see %s)", logPath)
		}
		if err != nil {
			return notSigned(err)
		}
	case "dmg":
		if _, err := r.tool(ctx, logPath, "codesign --verify", "codesign", "--verify", "--strict", file); err != nil {
			return notSigned(err)
		}
	case "binary":
		if _, err := r.tool(ctx, logPath, "codesign --verify", "codesign", "--verify", "--strict", "--deep", file); err != nil {
			return notSigned(err)
		}
	case "zip", "tar.gz":
		dir, cleanup, err := r.extract(ctx, m, a, file, logPath)
		if err != nil {
			return err
		}
		defer cleanup()
		items, err := codeItems(dir)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return fmt.Errorf("artifact %s contains no app bundle or Mach-O file to verify", a.Name)
		}
		for _, it := range items {
			if _, err := r.tool(ctx, logPath, "codesign --verify", "codesign", "--verify", "--strict", "--deep", it); err != nil {
				return notSigned(err)
			}
		}
	default:
		return fmt.Errorf("artifact %s: kind %s cannot be signed", a.Name, a.Kind)
	}
	return nil
}

// extract unpacks a zip (ditto) or tar.gz into a fresh directory under the
// run's work directory.
func (r *Runner) extract(ctx context.Context, m *contract.Manifest, a *contract.Artifact, file, logPath string) (string, func(), error) {
	dir := filepath.Join(r.workDir(m.Version), "sign-"+a.Name)
	if err := os.RemoveAll(dir); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	var err error
	if a.Kind == "zip" {
		_, err = r.tool(ctx, logPath, "ditto -x", "ditto", "-x", "-k", file, dir)
	} else {
		_, err = r.tool(ctx, logPath, "tar -x", "tar", "-xzf", file, "-C", dir)
	}
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("artifact %s: %w", a.Name, err)
	}
	return dir, cleanup, nil
}

// codeItems lists the app bundles and loose Mach-O files under dir.
func codeItems(dir string) ([]string, error) {
	var items []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && strings.HasSuffix(d.Name(), ".app"):
			items = append(items, p)
			return filepath.SkipDir
		case d.Type().IsRegular() && isMachO(p):
			items = append(items, p)
		}
		return nil
	})
	return items, err
}

func isMachO(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var b [4]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	switch binary.BigEndian.Uint32(b[:]) {
	case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe, 0xcafebabe, 0xbebafeca:
		return true
	}
	return false
}

// notaryResult is the subset of notarytool's JSON output reltool reads.
type notaryResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

const notarySubmitted = "In Progress"

func notarization(m *contract.Manifest, name string) *contract.Notarization {
	for i := range m.Notarization {
		if m.Notarization[i].Artifact == name {
			return &m.Notarization[i]
		}
	}
	m.Notarization = append(m.Notarization, contract.Notarization{Artifact: name})
	return &m.Notarization[len(m.Notarization)-1]
}

// notarize submits the artifact once, records the submission id before
// waiting, then waits on that id. A resumed run only waits.
func (r *Runner) notarize(ctx context.Context, m *contract.Manifest, a *contract.Artifact, file, logPath string) error {
	profile := r.Local.Signing[r.App.App].NotaryProfile
	n := notarization(m, a.Name)
	if n.SubmissionID == "" {
		if err := r.submit(ctx, m, a, n, file, profile, logPath); err != nil {
			return err
		}
	}
	if n.Status != "Accepted" && n.Status != "Invalid" && n.Status != "Rejected" {
		out, err := r.tool(ctx, logPath, "notarytool wait", "xcrun", "notarytool", "wait", n.SubmissionID,
			"--keychain-profile", profile, "--output-format", "json")
		var res notaryResult
		if json.Unmarshal(out, &res) == nil && res.Status != "" {
			n.Status = res.Status
			if serr := r.Store.SaveManifest(m); serr != nil {
				return serr
			}
		}
		if err != nil && res.Status == "" {
			return fmt.Errorf("artifact %s: notarization %s: %w; resume waits on the same submission", a.Name, n.SubmissionID, err)
		}
	}
	switch n.Status {
	case "Accepted":
		return nil
	case "Invalid", "Rejected":
		return r.notaryFailed(ctx, m, a, n, profile, logPath)
	}
	return fmt.Errorf("artifact %s: notarization %s is %q; resume waits on the same submission", a.Name, n.SubmissionID, n.Status)
}

func (r *Runner) submit(ctx context.Context, m *contract.Manifest, a *contract.Artifact, n *contract.Notarization, file, profile, logPath string) error {
	// The notary service accepts zip, dmg and pkg; loose binaries and
	// tarballs are submitted as a temporary zip of their content.
	upload := file
	if a.Kind == "binary" || a.Kind == "tar.gz" {
		dir := filepath.Join(r.workDir(m.Version), "notarize-"+a.Name)
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		src := file
		if a.Kind == "tar.gz" {
			ex, cleanup, err := r.extract(ctx, m, a, file, logPath)
			if err != nil {
				return err
			}
			defer cleanup()
			src = ex
		}
		upload = filepath.Join(dir, "upload.zip")
		if _, err := r.tool(ctx, logPath, "ditto -c", "ditto", "-c", "-k", "--keepParent", src, upload); err != nil {
			return fmt.Errorf("artifact %s: %w", a.Name, err)
		}
	}
	out, err := r.tool(ctx, logPath, "notarytool submit", "xcrun", "notarytool", "submit", upload,
		"--keychain-profile", profile, "--output-format", "json")
	if err != nil {
		return fmt.Errorf("artifact %s: %w", a.Name, err)
	}
	var res notaryResult
	if err := json.Unmarshal(out, &res); err != nil || res.ID == "" {
		return fmt.Errorf("artifact %s: notarytool submit returned no submission id (see %s)", a.Name, logPath)
	}
	n.SubmissionID, n.Status = res.ID, notarySubmitted
	return r.Store.SaveManifest(m)
}

// notaryFailed saves the notary log for a rejected submission into the
// run's logs and reports the failure.
func (r *Runner) notaryFailed(ctx context.Context, m *contract.Manifest, a *contract.Artifact, n *contract.Notarization, profile, logPath string) error {
	dst := filepath.Join(r.logDir(m.Version), "notary-"+a.Name+".json")
	out, err := r.tool(ctx, logPath, "notarytool log", "xcrun", "notarytool", "log", n.SubmissionID,
		"--keychain-profile", profile)
	if err == nil {
		err = os.WriteFile(dst, out, 0o600)
	}
	if err != nil {
		return fmt.Errorf("artifact %s: notarization %s is %s; fetching its log: %w", a.Name, n.SubmissionID, n.Status, err)
	}
	return fmt.Errorf("artifact %s: notarization %s is %s (see %s)", a.Name, n.SubmissionID, n.Status, dst)
}

// staple attaches the notarization ticket. The work happens on a copy in
// the artifacts directory that replaces the original only once stapled
// and validated.
func (r *Runner) staple(ctx context.Context, m *contract.Manifest, a *contract.Artifact, file, logPath string) error {
	tmp := filepath.Join(filepath.Dir(file), ".staple-"+a.Name)
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	target := tmp
	switch a.Kind {
	case "dmg", "pkg":
		if err := copyFile(file, tmp); err != nil {
			return err
		}
	case "zip":
		dir, cleanup, err := r.extract(ctx, m, a, file, logPath)
		if err != nil {
			return err
		}
		defer cleanup()
		if target, err = topApp(dir); err != nil {
			return fmt.Errorf("artifact %s: %w", a.Name, err)
		}
	default:
		return fmt.Errorf("artifact %s: kind %s cannot be stapled", a.Name, a.Kind)
	}
	if _, err := r.tool(ctx, logPath, "stapler staple", "xcrun", "stapler", "staple", target); err != nil {
		return fmt.Errorf("artifact %s: %w", a.Name, err)
	}
	if _, err := r.tool(ctx, logPath, "stapler validate", "xcrun", "stapler", "validate", target); err != nil {
		return fmt.Errorf("artifact %s: %w", a.Name, err)
	}
	if a.Kind == "zip" {
		if _, err := r.tool(ctx, logPath, "ditto -c", "ditto", "-c", "-k", "--keepParent", target, tmp); err != nil {
			return fmt.Errorf("artifact %s: %w", a.Name, err)
		}
	}
	if err := os.Rename(tmp, file); err != nil {
		return err
	}
	notarization(m, a.Name).Stapled = true
	return nil
}

// topApp returns the single app bundle at the top of an extracted zip.
func topApp(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var apps []string
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".app") {
			apps = append(apps, filepath.Join(dir, e.Name()))
		}
	}
	if len(apps) != 1 {
		return "", fmt.Errorf("staple needs exactly one .app at the top of the zip, found %d", len(apps))
	}
	return apps[0], nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
