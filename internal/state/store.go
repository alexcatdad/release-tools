//go:build unix

package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alexcatdad/release-tools/internal/calver"
	"github.com/alexcatdad/release-tools/internal/contract"
)

// Store is the state root, e.g. $XDG_STATE_HOME/release-tools:
//
//	<root>/tap.lock
//	<root>/<app>/app.lock
//	<root>/<app>/ledger.json
//	<root>/<app>/runs/<version>/
type Store struct {
	Root        string
	Coordinator string
}

var (
	ErrWrongCoordinator = errors.New("ledger belongs to another coordinator; hand over state explicitly")
	ErrPending          = errors.New("another version is reserved and unfinished; resume or abandon it first")
	ErrUnknownVersion   = errors.New("version is not reserved in the ledger")
)

func (s Store) AppDir(app string) string     { return filepath.Join(s.Root, app) }
func (s Store) ledgerPath(app string) string { return filepath.Join(s.AppDir(app), "ledger.json") }
func (s Store) RunDir(app, version string) string {
	return filepath.Join(s.AppDir(app), "runs", version)
}

// LockApp serializes every ledger and run mutation for one app across
// processes and worktrees.
func (s Store) LockApp(ctx context.Context, app string) (*Lock, error) {
	return Acquire(ctx, filepath.Join(s.AppDir(app), "app.lock"))
}

// LockTap serializes tap mutations across all apps.
func (s Store) LockTap(ctx context.Context) (*Lock, error) {
	return Acquire(ctx, filepath.Join(s.Root, "tap.lock"))
}

// LoadLedger reads an app's ledger, or returns a new empty one owned by
// this coordinator. Callers that write must hold the app lock.
func (s Store) LoadLedger(app string) (*contract.Ledger, error) {
	data, err := os.ReadFile(s.ledgerPath(app))
	if errors.Is(err, os.ErrNotExist) {
		return &contract.Ledger{
			Schema:       contract.LedgerSchema,
			App:          app,
			Coordinator:  s.Coordinator,
			Counters:     map[string]int{},
			Reservations: []contract.Reservation{},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var l contract.Ledger
	if err := contract.Decode(data, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", s.ledgerPath(app), err)
	}
	if err := l.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", s.ledgerPath(app), err)
	}
	if l.Coordinator != s.Coordinator {
		return nil, fmt.Errorf("%w (ledger %q, this machine %q)", ErrWrongCoordinator, l.Coordinator, s.Coordinator)
	}
	if l.Counters == nil {
		l.Counters = map[string]int{}
	}
	return &l, nil
}

func (s Store) saveLedger(l *contract.Ledger) error {
	if err := l.Validate(); err != nil {
		return err
	}
	return WriteJSON(s.ledgerPath(l.App), l)
}

// Preview returns the version Reserve would allocate now, without writing
// anything. It is safe for read-only preflight.
func (s Store) Preview(app string, m *contract.Migration, now time.Time) (calver.Version, error) {
	l, err := s.LoadLedger(app)
	if err != nil {
		return calver.Version{}, err
	}
	return next(l, m, now)
}

func next(l *contract.Ledger, m *contract.Migration, now time.Time) (calver.Version, error) {
	// Every version the ledger ever reserved (published, abandoned or a
	// legacy YYYY.M.N one) is a floor: the next version sorts above all of
	// them even if counters were lost or the scheme changed in between.
	existing := make([]string, 0, len(l.Reservations))
	for _, r := range l.Reservations {
		existing = append(existing, r.Version)
	}
	a := calver.Allocation{Now: now, Counters: l.Counters, Floor: l.Floor, Existing: existing}
	if m != nil {
		a.StartCounter = m.StartCounter
		if a.Floor == "" {
			a.Floor = m.Floor
		} else if m.Floor != "" {
			if c, err := calver.Compare(m.Floor, a.Floor); err == nil && c > 0 {
				a.Floor = m.Floor
			}
		}
	}
	return calver.Next(a)
}

// Reserve allocates a version for commit, or returns the existing
// unfinished reservation for the same commit so retries keep their
// identity. An unfinished reservation for a different commit blocks new
// allocations.
func (s Store) Reserve(ctx context.Context, app, commit string, m *contract.Migration, now time.Time) (contract.Reservation, error) {
	lock, err := s.LockApp(ctx, app)
	if err != nil {
		return contract.Reservation{}, err
	}
	defer func() { _ = lock.Release() }()

	l, err := s.LoadLedger(app)
	if err != nil {
		return contract.Reservation{}, err
	}
	for _, r := range l.Reservations {
		if r.State != "reserved" {
			continue
		}
		if r.Commit == commit {
			return r, nil
		}
		return contract.Reservation{}, fmt.Errorf("%w: %s at %s", ErrPending, r.Version, r.Commit)
	}
	v, err := next(l, m, now)
	if err != nil {
		return contract.Reservation{}, err
	}
	if m != nil && m.Floor != "" && l.Floor == "" {
		l.Floor = m.Floor
	}
	r := contract.Reservation{Version: v.String(), Commit: commit, ReservedAt: now.UTC(), State: "reserved"}
	l.Counters[v.CounterKey()] = v.N
	l.Reservations = append(l.Reservations, r)
	if err := os.MkdirAll(s.RunDir(app, r.Version), 0o700); err != nil {
		return contract.Reservation{}, err
	}
	return r, s.saveLedger(l)
}

// Finish marks a reservation published or abandoned. A published version
// can never be abandoned, and an abandoned one is never reused: its
// counter stays consumed.
func (s Store) Finish(ctx context.Context, app, version, state string) error {
	if state != "published" && state != contract.StateAbandoned {
		return fmt.Errorf("invalid final state %q", state)
	}
	lock, err := s.LockApp(ctx, app)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	l, err := s.LoadLedger(app)
	if err != nil {
		return err
	}
	for i, r := range l.Reservations {
		if r.Version != version {
			continue
		}
		if r.State == state {
			return nil
		}
		if r.State != "reserved" {
			return fmt.Errorf("%s is already %s", version, r.State)
		}
		l.Reservations[i].State = state
		return s.saveLedger(l)
	}
	return fmt.Errorf("%w: %s", ErrUnknownVersion, version)
}

func (s Store) manifestPath(app, version string) string {
	return filepath.Join(s.RunDir(app, version), "manifest.json")
}

// SaveManifest validates and atomically writes a run's manifest. Callers
// hold the app lock.
func (s Store) SaveManifest(m *contract.Manifest) error {
	if err := m.Validate(); err != nil {
		return fmt.Errorf("manifest %s: %w", m.Version, err)
	}
	return WriteJSON(s.manifestPath(m.App, m.Version), m)
}

// LoadManifest returns the manifest for version, or os.ErrNotExist.
func (s Store) LoadManifest(app, version string) (*contract.Manifest, error) {
	data, err := os.ReadFile(s.manifestPath(app, version))
	if err != nil {
		return nil, err
	}
	var m contract.Manifest
	if err := contract.Decode(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.manifestPath(app, version), err)
	}
	return &m, m.Validate()
}

// Pending returns the app's unfinished reservation, if any.
func (s Store) Pending(app string) (*contract.Reservation, error) {
	l, err := s.LoadLedger(app)
	if err != nil {
		return nil, err
	}
	for _, r := range l.Reservations {
		if r.State == "reserved" {
			return &r, nil
		}
	}
	return nil, nil
}
