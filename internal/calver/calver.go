// Package calver implements the shared YYYY.MM.DD.N version scheme:
// parsing, numeric ordering against legacy versions, allocation of the next
// version for a UTC day, and encoding into native build identifiers.
package calver

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Version is a public release version YYYY.MM.DD.N: UTC date of the
// reservation (month and day zero-padded) and a per-app daily counter
// starting at 1.
//
// Day is zero only for a legacy YYYY.M.N version (monthly counter) that
// release-tools v0.2.x reserved. Those still parse, so ledgers and
// manifests written before the switch stay readable and an unfinished
// legacy reservation can be resumed, but Next never allocates one.
type Version struct {
	Year  int
	Month time.Month
	Day   int
	N     int
}

var (
	dailyPattern  = regexp.MustCompile(`^([0-9]{4})\.(0[1-9]|1[0-2])\.(0[1-9]|[12][0-9]|3[01])\.([1-9][0-9]*)$`)
	legacyPattern = regexp.MustCompile(`^([0-9]{4})\.([1-9]|1[0-2])\.([1-9][0-9]*)$`)
)

// Parse accepts "YYYY.MM.DD.N" or "vYYYY.MM.DD.N" (month and day exactly
// two digits, counter without leading zeros, a real calendar date), and the
// legacy release-tools form "YYYY.M.N". Anything else, including semver and
// unpadded four-part tags such as "2026.9.17.5", is only usable with
// Compare (e.g. as a migration floor).
func Parse(s string) (Version, error) {
	core := strings.TrimPrefix(s, "v")
	if m := dailyPattern.FindStringSubmatch(core); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		n, err := strconv.Atoi(m[4])
		if err != nil {
			return Version{}, fmt.Errorf("%q: counter out of range", s)
		}
		if t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC); t.Day() != d {
			return Version{}, fmt.Errorf("%q: %04d-%02d-%02d is not a calendar date", s, y, mo, d)
		}
		return Version{Year: y, Month: time.Month(mo), Day: d, N: n}, nil
	}
	if m := legacyPattern.FindStringSubmatch(core); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		n, err := strconv.Atoi(m[3])
		if err != nil {
			return Version{}, fmt.Errorf("%q: counter out of range", s)
		}
		return Version{Year: y, Month: time.Month(mo), N: n}, nil
	}
	return Version{}, fmt.Errorf("%q is not a YYYY.MM.DD.N version", s)
}

// Legacy reports whether v is a pre-daily YYYY.M.N version.
func (v Version) Legacy() bool { return v.Day == 0 }

func (v Version) String() string {
	if v.Legacy() {
		return fmt.Sprintf("%d.%d.%d", v.Year, int(v.Month), v.N)
	}
	return fmt.Sprintf("%04d.%02d.%02d.%d", v.Year, int(v.Month), v.Day, v.N)
}

func (v Version) Tag() string { return "v" + v.String() }

// MatchesDate reports whether v was allocated on the UTC day (or, for a
// legacy version, in the UTC month) of t.
func (v Version) MatchesDate(t time.Time) bool {
	t = t.UTC()
	if v.Year != t.Year() || v.Month != t.Month() {
		return false
	}
	return v.Legacy() || v.Day == t.Day()
}

// CounterKey identifies the ledger counter v belongs to: "2026-11-05" for
// a daily version, "2026-10" for a legacy monthly one.
func (v Version) CounterKey() string {
	if v.Legacy() {
		return MonthKey(v.Year, v.Month)
	}
	return DayKey(v.Year, v.Month, v.Day)
}

func MonthKey(year int, month time.Month) string { return fmt.Sprintf("%04d-%02d", year, int(month)) }

func DayKey(year int, month time.Month, day int) string {
	return fmt.Sprintf("%04d-%02d-%02d", year, int(month), day)
}

// Compare orders dotted numeric versions component by component; missing
// components count as zero and leading zeros are ignored. An optional "v"
// prefix and any pre-release or build suffix ("-rc.1", "+meta") are
// ignored, so legacy semver tags compare with CalVer:
// 1.12.3 < 2026.9.17.5 < 2026.10.3 < 2026.11.05.1 < 2026.11.05.2.
func Compare(a, b string) (int, error) {
	pa, err := numericCore(a)
	if err != nil {
		return 0, err
	}
	pb, err := numericCore(b)
	if err != nil {
		return 0, err
	}
	return compareParts(pa, pb), nil
}

func compareParts(pa, pb []uint64) int {
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y uint64
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return 0
}

func numericCore(s string) ([]uint64, error) {
	core := strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	if core == "" {
		return nil, fmt.Errorf("%q has no numeric version", s)
	}
	parts := strings.Split(core, ".")
	out := make([]uint64, len(parts))
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a dotted numeric version", s)
		}
		out[i] = n
	}
	return out, nil
}

// Allocation is the input to Next. Counters maps DayKey to the last counter
// allocated that UTC day (MonthKey entries from legacy ledgers are kept but
// not consulted). Floor is the highest pre-CalVer release (or empty).
// Existing lists every version already reserved or tagged for the app, in
// any scheme; the result sorts strictly above all of them. StartCounter
// optionally forces a minimum counter.
type Allocation struct {
	Now          time.Time
	Counters     map[string]int
	Floor        string
	Existing     []string
	StartCounter int
}

var ErrFloorInFuture = errors.New("migration floor or an existing version is above the current day")

// Next returns the next version for the UTC day of a.Now. The result is
// above every counter already allocated that day and strictly above the
// floor and every existing version.
func Next(a Allocation) (Version, error) {
	now := a.Now.UTC()
	v := Version{Year: now.Year(), Month: now.Month(), Day: now.Day()}
	v.N = a.Counters[v.CounterKey()] + 1
	if a.StartCounter > v.N {
		v.N = a.StartCounter
	}

	// The effective floor is the highest of the floor and existing versions.
	var floor []uint64
	var floorStr string
	for _, s := range append([]string{a.Floor}, a.Existing...) {
		if s == "" {
			continue
		}
		p, err := numericCore(s)
		if err != nil {
			return Version{}, err
		}
		if floor == nil || compareParts(p, floor) > 0 {
			floor, floorStr = p, s
		}
	}
	if floor == nil {
		return v, nil
	}
	cand, _ := numericCore(v.String())
	if compareParts(cand, floor) > 0 {
		return v, nil
	}
	// The floor shares or exceeds today. Only a floor on the same day with
	// a counter can be cleared by raising the counter.
	if len(floor) < 4 || floor[0] != uint64(v.Year) || floor[1] != uint64(v.Month) || floor[2] != uint64(v.Day) {
		return Version{}, fmt.Errorf("%w: %s, today %s", ErrFloorInFuture, floorStr, v.CounterKey())
	}
	if floor[3] >= math.MaxInt32 {
		return Version{}, fmt.Errorf("counter above %s out of range", floorStr)
	}
	v.N = int(floor[3]) + 1
	return v, nil
}
