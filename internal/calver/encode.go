package calver

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"time"
)

// BuildIDs are the values passed to app build tasks as environment
// variables. RELEASE_VERSION and RELEASE_TAG carry the full four-part
// version; native identifiers are derived from it under each format's
// constraints.
type BuildIDs struct {
	Version            string
	Tag                string
	Date               string // reservation time, RFC 3339 UTC
	Commit             string
	MacOSShortVersion  string // CFBundleShortVersionString
	MacOSBundleVersion string // CFBundleVersion
	RPMVersion         string
	RPMRelease         string
}

var rpmVersionPattern = regexp.MustCompile(`^[A-Za-z0-9._+~^]+$`)

// AppleVersion maps v onto Apple's at-most-three-integer bundle version:
// YYYY.MMDD.N with MMDD written as a plain integer (no leading zero), e.g.
// 2026.11.05.1 -> 2026.1105.1 and 2026.01.05.2 -> 2026.105.2. Integer
// comparison of the result orders exactly like the four-part version, so
// it is monotonic. A legacy YYYY.M.N version is already three integers and
// maps to itself.
func (v Version) AppleVersion() string {
	if v.Legacy() {
		return v.String()
	}
	return fmt.Sprintf("%d.%d.%d", v.Year, int(v.Month)*100+v.Day, v.N)
}

// Encode derives and checks every native identifier for v.
func Encode(v Version, reservedAt time.Time, commit string) (BuildIDs, error) {
	if err := checkLimits(v); err != nil {
		return BuildIDs{}, err
	}
	s := v.String()
	apple := v.AppleVersion()
	ids := BuildIDs{
		Version:            s,
		Tag:                v.Tag(),
		Date:               reservedAt.UTC().Format(time.RFC3339),
		Commit:             commit,
		MacOSShortVersion:  apple,
		MacOSBundleVersion: apple,
		// rpmvercmp compares digit runs numerically and ignores leading
		// zeros, so the padded four-part version orders correctly.
		RPMVersion: s,
		RPMRelease: "1",
	}
	if !rpmVersionPattern.MatchString(ids.RPMVersion) {
		return BuildIDs{}, fmt.Errorf("rpm: %q has characters not allowed in Version", ids.RPMVersion)
	}
	return ids, nil
}

// checkLimits enforces the narrowest native constraints: the version must
// be a real UTC calendar date (or a legacy year and month), and every
// integer that reaches a native identifier (year, MMDD, counter) must fit
// a signed 32-bit integer for tools that parse them as such. Apple's limit
// of three components is met by construction in AppleVersion.
func checkLimits(v Version) error {
	if v.Year < 2000 || v.Year > 9999 {
		return fmt.Errorf("year %d out of range", v.Year)
	}
	if v.Month < time.January || v.Month > time.December {
		return fmt.Errorf("month %d out of range", v.Month)
	}
	if !v.Legacy() {
		if t := time.Date(v.Year, v.Month, v.Day, 0, 0, 0, 0, time.UTC); v.Day < 1 || t.Day() != v.Day {
			return fmt.Errorf("day %d out of range for %04d-%02d", v.Day, v.Year, int(v.Month))
		}
	}
	if v.N < 1 || v.N > math.MaxInt32 {
		return fmt.Errorf("counter %d out of range", v.N)
	}
	return nil
}

// Env returns the build environment for app tasks, sorted by name.
func (b BuildIDs) Env() []string {
	m := map[string]string{
		"RELEASE_VERSION":      b.Version,
		"RELEASE_TAG":          b.Tag,
		"RELEASE_DATE":         b.Date,
		"RELEASE_COMMIT":       b.Commit,
		"MACOS_SHORT_VERSION":  b.MacOSShortVersion,
		"MACOS_BUNDLE_VERSION": b.MacOSBundleVersion,
		"RPM_VERSION":          b.RPMVersion,
		"RPM_RELEASE":          b.RPMRelease,
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
