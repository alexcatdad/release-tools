package calver

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParse(t *testing.T) {
	v, err := Parse("v2026.11.05.12")
	if err != nil || v != (Version{2026, time.November, 5, 12}) || v.String() != "2026.11.05.12" || v.Tag() != "v2026.11.05.12" {
		t.Fatalf("Parse = %+v, %v", v, err)
	}
	if v.Legacy() || v.CounterKey() != "2026-11-05" {
		t.Fatalf("daily version: legacy=%v key=%s", v.Legacy(), v.CounterKey())
	}
	for _, bad := range []string{
		"2026.11.5.1", "2026.1.05.1", "2026.11.05.0", "2026.11.05.01", "2026.13.05.1", "2026.11.00.1",
		"2026.11.31.1", "2026.02.29.1", "2026.11.32.1", "26.11.05.1", "2026.11.05", "2026.11.05.1-rc.1",
		"2026.11.05.99999999999999999999", "2026.9.17.5", "1.12.3", "0.1.0-rc.6",
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
	if _, err := Parse("2028.02.29.1"); err != nil {
		t.Errorf("leap day rejected: %v", err)
	}
}

func TestParseLegacy(t *testing.T) {
	v, err := Parse("v2026.10.3")
	if err != nil || v != (Version{Year: 2026, Month: time.October, N: 3}) || !v.Legacy() {
		t.Fatalf("Parse legacy = %+v, %v", v, err)
	}
	if v.String() != "2026.10.3" || v.Tag() != "v2026.10.3" || v.CounterKey() != "2026-10" {
		t.Fatalf("legacy round trip: %s %s %s", v, v.Tag(), v.CounterKey())
	}
	for _, bad := range []string{"2026.09.1", "2026.10.0", "2026.10.01"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
}

func TestMatchesDate(t *testing.T) {
	v, _ := Parse("2026.11.05.1")
	if !v.MatchesDate(at("2026-11-05T23:59:59Z")) || v.MatchesDate(at("2026-11-06T00:00:00Z")) || !v.MatchesDate(at("2026-11-06T00:30:00+01:00")) {
		t.Error("daily version must match only its UTC day")
	}
	l, _ := Parse("2026.10.3")
	if !l.MatchesDate(at("2026-10-24T09:00:00Z")) || l.MatchesDate(at("2026-11-01T00:00:00Z")) {
		t.Error("legacy version must match its UTC month")
	}
}

func TestCompareMigrationOrdering(t *testing.T) {
	// The owner's migration path: every existing tag sorts below the first
	// daily version, and daily versions order by date then counter.
	strict := []string{
		"0.1.0-rc.6", "0.1.1", "0.3.0", "1.12.3", "2026.9.17.5", "2026.10.3",
		"2026.11.05.1", "2026.11.05.2", "2026.11.05.10", "2026.11.06.1", "2026.12.01.1", "2027.01.01.1",
	}
	for i := 1; i < len(strict); i++ {
		c, err := Compare(strict[i-1], strict[i])
		if err != nil {
			t.Fatal(err)
		}
		if c >= 0 {
			t.Errorf("%s should sort below %s", strict[i-1], strict[i])
		}
	}
	for _, eq := range [][2]string{{"2026.09.17.5", "2026.9.17.5"}, {"v1.12.3", "1.12.3"}, {"v2026.11.05.1", "2026.11.5.1"}} {
		if c, _ := Compare(eq[0], eq[1]); c != 0 {
			t.Errorf("%s must equal %s", eq[0], eq[1])
		}
	}
	if _, err := Compare("main", "1.0"); err == nil {
		t.Error("non-numeric version accepted")
	}
}

func TestNext(t *testing.T) {
	now := at("2026-11-05T09:00:00Z")
	cases := []struct {
		name string
		a    Allocation
		want string
	}{
		{"first release", Allocation{Now: now}, "2026.11.05.1"},
		{"second release same day", Allocation{Now: now, Counters: map[string]int{"2026-11-05": 1}}, "2026.11.05.2"},
		{"day rollover", Allocation{Now: at("2026-11-06T00:00:00Z"), Counters: map[string]int{"2026-11-05": 7}}, "2026.11.06.1"},
		{"year rollover", Allocation{Now: at("2027-01-01T00:00:00Z"), Counters: map[string]int{"2026-12-31": 2}}, "2027.01.01.1"},
		{"utc not local", Allocation{Now: at("2026-11-05T23:30:00-02:00")}, "2026.11.06.1"},
		{"legacy month counter ignored", Allocation{Now: now, Counters: map[string]int{"2026-11": 4}}, "2026.11.05.1"},
		{"semver floor", Allocation{Now: now, Floor: "1.12.3"}, "2026.11.05.1"},
		{"rc floor", Allocation{Now: now, Floor: "0.1.1"}, "2026.11.05.1"},
		{"legacy daily floor", Allocation{Now: now, Floor: "2026.9.17.5"}, "2026.11.05.1"},
		{"legacy monthly tag", Allocation{Now: now, Existing: []string{"2026.10.3"}}, "2026.11.05.1"},
		{"legacy monthly tag this month below today", Allocation{Now: now, Existing: []string{"2026.11.4"}}, "2026.11.05.1"},
		{"legacy monthly tag equal to today", Allocation{Now: now, Existing: []string{"2026.11.5"}}, "2026.11.05.1"},
		{"floor same day", Allocation{Now: now, Floor: "2026.11.5.3"}, "2026.11.05.4"},
		{"existing padded tag same day", Allocation{Now: now, Existing: []string{"2026.11.05.6", "2026.11.05.2"}}, "2026.11.05.7"},
		{"counter already above floor", Allocation{Now: now, Floor: "2026.11.5.3", Counters: map[string]int{"2026-11-05": 20}}, "2026.11.05.21"},
		{"start counter", Allocation{Now: now, StartCounter: 5}, "2026.11.05.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Next(tc.a)
			if err != nil || v.String() != tc.want {
				t.Fatalf("Next = %s, %v; want %s", v, err, tc.want)
			}
		})
	}
	for name, a := range map[string]Allocation{
		"future floor":            {Now: now, Floor: "2026.11.06.1"},
		"legacy counter past day": {Now: now, Existing: []string{"2026.11.7"}},
		"future month":            {Now: now, Floor: "2026.12"},
	} {
		if _, err := Next(a); !errors.Is(err, ErrFloorInFuture) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if _, err := Next(Allocation{Now: now, Existing: []string{"main"}}); err == nil {
		t.Error("non-numeric existing version accepted")
	}
}

func TestEncode(t *testing.T) {
	v, _ := Parse("2026.11.05.3")
	ids, err := Encode(v, at("2026-11-05T09:15:00+02:00"), strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"MACOS_BUNDLE_VERSION=2026.1105.3",
		"MACOS_SHORT_VERSION=2026.1105.3",
		"RELEASE_COMMIT=" + strings.Repeat("a", 40),
		"RELEASE_DATE=2026-11-05T07:15:00Z",
		"RELEASE_TAG=v2026.11.05.3",
		"RELEASE_VERSION=2026.11.05.3",
		"RPM_RELEASE=1",
		"RPM_VERSION=2026.11.05.3",
	}
	if got := ids.Env(); !slices.Equal(got, want) {
		t.Fatalf("Env =\n%v\nwant\n%v", got, want)
	}
}

func TestEncodeLegacy(t *testing.T) {
	v, _ := Parse("2026.10.3")
	ids, err := Encode(v, at("2026-10-24T09:15:00Z"), "")
	if err != nil {
		t.Fatal(err)
	}
	if ids.Version != "2026.10.3" || ids.MacOSBundleVersion != "2026.10.3" || ids.MacOSShortVersion != "2026.10.3" || ids.RPMVersion != "2026.10.3" {
		t.Fatalf("legacy ids changed: %+v", ids)
	}
}

func TestAppleVersionMonotonic(t *testing.T) {
	// Apple bundle versions are at most three non-negative integers without
	// leading zeros, and must increase with every release.
	ordered := []string{
		"2026.01.05.1", "2026.01.05.2", "2026.01.31.1", "2026.02.01.1", "2026.09.30.9",
		"2026.10.01.1", "2026.11.05.1", "2026.11.05.2", "2026.11.05.10", "2026.11.06.1", "2026.12.31.1", "2027.01.01.1",
	}
	prev := ""
	for _, s := range ordered {
		v, err := Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		a := v.AppleVersion()
		parts := strings.Split(a, ".")
		if len(parts) != 3 {
			t.Fatalf("%s -> %s is not three components", s, a)
		}
		for _, p := range parts {
			if strings.HasPrefix(p, "0") {
				t.Fatalf("%s -> %s has a leading zero", s, a)
			}
		}
		if prev != "" {
			if c, _ := Compare(prev, a); c >= 0 {
				t.Errorf("bundle version %s does not sort above %s", a, prev)
			}
		}
		prev = a
	}
	// The legacy floor tags all sort below the first daily bundle version.
	first, _ := Parse("2026.11.05.1")
	for _, old := range []string{"1.12.3", "0.1.1", "2026.9.17.5", "2026.10.3"} {
		if c, _ := Compare(old, first.AppleVersion()); c >= 0 {
			t.Errorf("%s does not sort below %s", old, first.AppleVersion())
		}
	}
}

func TestEncodeLimits(t *testing.T) {
	for _, v := range []Version{
		{1999, time.January, 1, 1},
		{2026, 13, 1, 1},
		{2026, time.November, 31, 1},
		{2026, time.November, 5, 0},
		{2026, time.November, 5, 1 << 31},
		{Year: 2026, Month: time.October, N: 0},
	} {
		if _, err := Encode(v, time.Now(), ""); err == nil {
			t.Errorf("Encode(%+v) accepted", v)
		}
	}
}
