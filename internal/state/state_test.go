//go:build unix

package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexcatdad/release-tools/internal/contract"
)

const app = "example-app"

var (
	oct = time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC)
	nov = time.Date(2026, 11, 1, 0, 0, 1, 0, time.UTC)
)

func commit(c byte) string { return strings.Repeat(string(c), 40) }

func newStore(t *testing.T) Store {
	return Store{Root: t.TempDir(), Coordinator: "coordinator-mac"}
}

func TestReserveRetryKeepsIdentity(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	r1, err := s.Reserve(ctx, app, commit('a'), nil, oct)
	if err != nil || r1.Version != "2026.10.24.1" {
		t.Fatalf("first reserve = %+v, %v", r1, err)
	}
	// A retry for the same commit, even on a later day, keeps the version.
	r2, err := s.Reserve(ctx, app, commit('a'), nil, nov)
	if err != nil || r2 != r1 {
		t.Fatalf("retry = %+v, %v; want %+v", r2, err, r1)
	}
	if _, err := s.Reserve(ctx, app, commit('b'), nil, oct); !errors.Is(err, ErrPending) {
		t.Fatalf("different commit while pending: %v", err)
	}
	if _, err := os.Stat(s.RunDir(app, r1.Version)); err != nil {
		t.Fatalf("run dir: %v", err)
	}
}

func TestFinishAndRollover(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	r, _ := s.Reserve(ctx, app, commit('a'), nil, oct)
	if err := s.Finish(ctx, app, r.Version, "published"); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, app, r.Version, "published"); err != nil {
		t.Fatalf("finishing twice must be idempotent: %v", err)
	}
	if err := s.Finish(ctx, app, r.Version, contract.StateAbandoned); err == nil {
		t.Fatal("published version abandoned")
	}
	r2, _ := s.Reserve(ctx, app, commit('b'), nil, oct)
	if r2.Version != "2026.10.24.2" {
		t.Fatalf("second release = %s", r2.Version)
	}
	// An abandoned counter is never reused.
	if err := s.Finish(ctx, app, r2.Version, contract.StateAbandoned); err != nil {
		t.Fatal(err)
	}
	r3, _ := s.Reserve(ctx, app, commit('b'), nil, oct)
	if r3.Version != "2026.10.24.3" {
		t.Fatalf("after abandon = %s", r3.Version)
	}
	_ = s.Finish(ctx, app, r3.Version, "published")
	r4, _ := s.Reserve(ctx, app, commit('c'), nil, nov)
	if r4.Version != "2026.11.01.1" {
		t.Fatalf("rollover = %s", r4.Version)
	}
	if err := s.Finish(ctx, app, "2026.12.01.1", "published"); !errors.Is(err, ErrUnknownVersion) {
		t.Fatalf("unknown version: %v", err)
	}
}

// A ledger written by v0.2.x (monthly counters, YYYY.M.N reservations)
// stays readable, a pending legacy reservation keeps its version, and new
// versions sort above every legacy one.
func TestLegacyLedgerMigrates(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	legacy := `{"schema":"release-tools/ledger/v1","app":"` + app + `","coordinator":"coordinator-mac",
"floor":"0.3.0","counters":{"2026-11":7},"reservations":[
{"version":"2026.10.3","commit":"` + commit('a') + `","reserved_at":"2026-10-24T09:00:00Z","state":"published"},
{"version":"2026.11.7","commit":"` + commit('b') + `","reserved_at":"2026-11-01T09:00:00Z","state":"reserved"}]}`
	if err := os.MkdirAll(s.AppDir(app), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ledgerPath(app), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC)
	r, err := s.Reserve(ctx, app, commit('b'), nil, day)
	if err != nil || r.Version != "2026.11.7" {
		t.Fatalf("pending legacy reservation = %+v, %v", r, err)
	}
	if err := s.Finish(ctx, app, r.Version, contract.StateAbandoned); err != nil {
		t.Fatal(err)
	}
	// The abandoned legacy 2026.11.7 sorts above every 2026.11.06.N, so
	// that day cannot allocate; 2026.11.07.1 already sorts above it.
	if _, err := s.Preview(app, nil, time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("allocated below an existing legacy version")
	}
	if p, err := s.Preview(app, nil, time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)); err != nil || p.String() != "2026.11.07.1" {
		t.Fatalf("preview on the legacy counter's day = %s, %v", p, err)
	}
	r2, err := s.Reserve(ctx, app, commit('c'), nil, day)
	if err != nil || r2.Version != "2026.11.08.1" {
		t.Fatalf("first daily reservation = %+v, %v", r2, err)
	}
	l, _ := s.LoadLedger(app)
	if l.Counters["2026-11"] != 7 || l.Counters["2026-11-08"] != 1 {
		t.Fatalf("counters = %v", l.Counters)
	}
}

func TestMigrationFloorIsPersisted(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	m := &contract.Migration{Floor: "2026.10.24.5"}
	p, err := s.Preview(app, m, oct)
	if err != nil || p.String() != "2026.10.24.6" {
		t.Fatalf("preview = %s, %v", p, err)
	}
	if _, err := os.Stat(s.ledgerPath(app)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview must not write state")
	}
	r, err := s.Reserve(ctx, app, commit('a'), m, oct)
	if err != nil || r.Version != "2026.10.24.6" {
		t.Fatalf("reserve = %+v, %v", r, err)
	}
	// Dropping the migration block later must not lower the floor.
	_ = s.Finish(ctx, app, r.Version, "published")
	l, _ := s.LoadLedger(app)
	if l.Floor != "2026.10.24.5" {
		t.Fatalf("floor not persisted: %q", l.Floor)
	}
}

func TestWrongCoordinator(t *testing.T) {
	s := newStore(t)
	if _, err := s.Reserve(context.Background(), app, commit('a'), nil, oct); err != nil {
		t.Fatal(err)
	}
	other := Store{Root: s.Root, Coordinator: "other-mac"}
	if _, err := other.Reserve(context.Background(), app, commit('b'), nil, oct); !errors.Is(err, ErrWrongCoordinator) {
		t.Fatalf("got %v", err)
	}
}

func TestCorruptLedgerIsRejected(t *testing.T) {
	s := newStore(t)
	if err := os.MkdirAll(s.AppDir(app), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ledgerPath(app), []byte(`{"schema":"release-tools/ledger/v1","extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(context.Background(), app, commit('a'), nil, oct); err == nil {
		t.Fatal("corrupt ledger accepted")
	}
}

func TestLockTimesOut(t *testing.T) {
	s := newStore(t)
	held, err := s.LockApp(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := s.Reserve(ctx, app, commit('a'), nil, oct); !errors.Is(err, ErrLocked) {
		t.Fatalf("got %v", err)
	}
	// The tap lock is independent of app locks.
	tl, err := s.LockTap(ctx)
	if err != nil {
		t.Fatalf("tap lock blocked by app lock: %v", err)
	}
	_ = tl.Release()
}

// Concurrent reservations from separate goroutines (separate lock file
// descriptors) never hand out the same version.
func TestConcurrentReservationsInProcess(t *testing.T) {
	s := newStore(t)
	const n = 12
	var wg sync.WaitGroup
	versions := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			versions[i], errs[i] = reserveAndPublish(ctx, s, fmt.Sprintf("%040x", i+1))
		}(i)
	}
	wg.Wait()
	assertDistinct(t, versions, errs)
}

// Separate processes sharing one state root, as concurrent worktrees do,
// serialize through the OS lock.
func TestConcurrentReservationsAcrossProcesses(t *testing.T) {
	if os.Getenv("RELTOOL_STATE_HELPER") != "" {
		t.Skip("helper process")
	}
	root := t.TempDir()
	const n = 6
	var wg sync.WaitGroup
	versions := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperReserve$")
			cmd.Env = append(os.Environ(),
				"RELTOOL_STATE_HELPER=1",
				"RELTOOL_STATE_ROOT="+root,
				"RELTOOL_STATE_COMMIT="+fmt.Sprintf("%040x", i+1),
			)
			out, err := cmd.Output()
			for _, line := range strings.Split(string(out), "\n") {
				if v, ok := strings.CutPrefix(line, "VERSION="); ok {
					versions[i] = v
				}
			}
			if err != nil {
				errs[i] = fmt.Errorf("helper %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	assertDistinct(t, versions, errs)
	if _, err := os.Stat(filepath.Join(root, app, "ledger.json")); err != nil {
		t.Fatal(err)
	}
}

func TestHelperReserve(t *testing.T) {
	if os.Getenv("RELTOOL_STATE_HELPER") == "" {
		t.Skip("only runs as a helper process")
	}
	s := Store{Root: os.Getenv("RELTOOL_STATE_ROOT"), Coordinator: "coordinator-mac"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	v, err := reserveAndPublish(ctx, s, os.Getenv("RELTOOL_STATE_COMMIT"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("VERSION=" + v)
}

func assertDistinct(t *testing.T, versions []string, errs []error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := append([]string(nil), versions...)
	sort.Slice(got, func(i, j int) bool {
		var a, b int
		_, _ = fmt.Sscanf(got[i], "2026.10.24.%d", &a)
		_, _ = fmt.Sscanf(got[j], "2026.10.24.%d", &b)
		return a < b
	})
	for i, v := range got {
		if want := fmt.Sprintf("2026.10.24.%d", i+1); v != want {
			t.Fatalf("versions %v: want a gapless distinct sequence, got %s at %d", got, v, i)
		}
	}
}

func TestWriteJSONLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.json")
	for i := 0; i < 3; i++ {
		if err := WriteJSON(path, map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftover files: %v", entries)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"i": 2`) {
		t.Fatalf("content = %s", data)
	}
}

// reserveAndPublish models a release run that waits while another
// worktree's release is unfinished, then reserves and publishes.
func reserveAndPublish(ctx context.Context, s Store, c string) (string, error) {
	for {
		r, err := s.Reserve(ctx, app, c, nil, oct)
		if errors.Is(err, ErrPending) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if err != nil {
			return "", err
		}
		return r.Version, s.Finish(ctx, app, r.Version, "published")
	}
}
