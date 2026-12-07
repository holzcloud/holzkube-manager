// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package fsstore implements store.Store over 0600 files on disk.
//
// It is the only package in holzkube-manager permitted to know filesystem paths for
// state. Everything above it addresses records by entity and identifier.
package fsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/store/migrate"
)

// Store is the filesystem-backed implementation of store.Store.
type Store struct {
	dir string

	// stopReaper ends the periodic sweep of expired sessions.
	stopReaper chan struct{}

	// release drops the process flock. It is held for the lifetime of the
	// Store and dropped by Close.
	release func() error

	// entityMu is the middle layer of concurrency control: one mutex per
	// record, shared by every entity store so that "users/a" and "sessions/a"
	// are distinct keys.
	entityMu *store.EntityLocks

	users      *userStore
	settings   *settingsStore
	sessions   *sessionStore
	schematics *schematicStore

	clusters        *clusterStore
	clusterSecrets  *clusterSecretStore
	machines        *machineStore
	jobs            *jobStore
	patches         *patchStore
	machineClasses  *machineClassStore
	configBaselines *configBaselineStore
}

// Open prepares dir as a holzkube-manager data directory and returns a Store over it.
// The directory is created 0700 if missing.
//
// The order of the startup steps is load-bearing:
//
//	create dir -> process flock -> permission guard -> sweep temp files
//	-> schema migration -> entity directories
//
// The flock comes first because everything after it writes. The guard runs
// before the migration so that a directory with wrong permissions is refused
// before a backup tarball is written into it. The temp sweep runs before the
// migration because the migration reads state, and a half-written temp file
// left by a crash must never be read as state.
func Open(dir string) (s *Store, err error) {
	if dir == "" {
		return nil, errors.New("fsstore: empty data directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("fsstore: resolve data directory: %w", err)
	}
	if err := os.MkdirAll(abs, dirPerm); err != nil {
		return nil, fmt.Errorf("fsstore: create data directory: %w", err)
	}

	release, err := store.AcquireProcessLock(abs)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = release()
		}
	}()

	if err := Guard(abs); err != nil {
		return nil, err
	}

	if err := sweepTempFiles(abs); err != nil {
		return nil, err
	}

	if err := migrate.Run(abs); err != nil {
		return nil, err
	}

	s = &Store{dir: abs, release: release, entityMu: store.NewEntityLocks()}
	s.users = &userStore{dir: filepath.Join(abs, "users"), locks: s.entityMu}
	s.settings = &settingsStore{path: filepath.Join(abs, "settings.json"), locks: s.entityMu}
	s.sessions = &sessionStore{dir: filepath.Join(abs, "sessions"), locks: s.entityMu}
	s.schematics = &schematicStore{dir: filepath.Join(abs, kindSchematics), locks: s.entityMu}
	s.clusters = newClusterStore(filepath.Join(abs, kindClusters), s.entityMu)
	s.clusterSecrets = newClusterSecretStore(filepath.Join(abs, kindClusterSecrets), s.entityMu)
	s.machines = newMachineStore(filepath.Join(abs, kindMachines), s.entityMu)
	s.jobs = newJobStore(filepath.Join(abs, kindJobs), s.entityMu)
	s.patches = newPatchStore(filepath.Join(abs, kindPatches), s.entityMu)
	s.machineClasses = newMachineClassStore(filepath.Join(abs, kindMachineClasses), s.entityMu)
	s.configBaselines = newConfigBaselineStore(filepath.Join(abs, kindConfigBaselines), s.entityMu)

	for _, sub := range []string{
		s.users.dir, s.sessions.dir, s.schematics.dir,
		s.clusters.dir, s.clusterSecrets.inner.dir, s.machines.dir, s.jobs.dir, s.patches.dir,
		s.machineClasses.dir, s.configBaselines.dir,
	} {
		if err := os.MkdirAll(sub, dirPerm); err != nil {
			return nil, fmt.Errorf("fsstore: create %s: %w", sub, err)
		}
	}

	// Sweep expired sessions here, where the process lock guarantees a single
	// writer and nothing is serving yet. Logged rather than fatal: this is
	// housekeeping with no integrity implication, and refusing to start over
	// one unparsable stale session file would be a worse outcome than the
	// records it leaves behind.
	if n, err := s.sessions.reapExpired(context.Background(), time.Now()); err != nil {
		slog.Warn("could not remove all expired session records",
			slog.String("dir", s.sessions.dir), slog.Any("error", err))
	} else if n > 0 {
		slog.Info("removed expired session records", slog.Int("count", n))
	}

	// And keep sweeping. Every anonymous GET of the identity-provider start
	// route writes a session file, and a sweep only at start lets a scanner
	// grow the directory for as long as the process lives.
	stop := make(chan struct{})
	s.stopReaper = stop
	// Read here, in the caller, not inside the goroutine: a test that swaps the
	// interval back after Close would otherwise race with the goroutine's read.
	interval := reapInterval
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				if _, err := s.sessions.reapExpired(context.Background(), now); err != nil {
					slog.Warn("could not remove expired session records", slog.Any("error", err))
				}
			}
		}
	}()
	return s, nil
}

// reapInterval is how often expired sessions are swept while running; a var so
// the test need not wait ten minutes.
var reapInterval = 10 * time.Minute

// Dir reports the data directory. It is deliberately not part of store.Store:
// callers above the seam have no business with paths.
func (s *Store) Dir() string { return s.dir }

// Users returns the operator account entity.
func (s *Store) Users() store.UserStore { return s.users }

// Settings returns the instance settings entity.
func (s *Store) Settings() store.SettingsStore { return s.settings }

// Sessions returns the server-side session entity.
func (s *Store) Sessions() store.SessionStore { return s.sessions }

// Schematics returns the Image Factory schematic entity.
func (s *Store) Schematics() store.SchematicStore { return s.schematics }

// Clusters returns the managed-cluster entity.
func (s *Store) Clusters() store.ClusterStore { return s.clusters }

// ClusterSecrets returns the cluster PKI entity. Every record it holds is a
// secret; see model.ClusterSecrets for what that forbids.
func (s *Store) ClusterSecrets() store.ClusterSecretStore { return s.clusterSecrets }

// Machines returns the node inventory entity.
func (s *Store) Machines() store.MachineStore { return s.machines }

// Jobs returns the long-running-operation entity.
func (s *Store) Jobs() store.JobStore { return s.jobs }

// Patches returns the reusable-configuration-patch entity.
func (s *Store) Patches() store.PatchStore { return s.patches }

// MachineClasses returns the named-selector entity.
func (s *Store) MachineClasses() store.MachineClassStore { return s.machineClasses }

// ConfigBaselines returns the per-node configuration baseline entity.
func (s *Store) ConfigBaselines() store.ConfigBaselineStore { return s.configBaselines }

// Close releases the process lock. After Close another instance may open the
// same data directory.
func (s *Store) Close() error {
	if s.stopReaper != nil {
		close(s.stopReaper)
		s.stopReaper = nil
	}
	if s.release == nil {
		return nil
	}
	release := s.release
	s.release = nil
	return release()
}

// Entity kinds. They are the first half of every per-entity lock key, which is
// what keeps users/a and sessions/a from contending.
const (
	kindUsers      = "users"
	kindSettings   = "settings"
	kindSessions   = "sessions"
	kindSchematics = "schematics"

	kindClusters        = "clusters"
	kindClusterSecrets  = "cluster-secrets"
	kindMachines        = "machines"
	kindJobs            = "jobs"
	kindPatches         = "patches"
	kindMachineClasses  = "machine-classes"
	kindConfigBaselines = "config-baselines"

	// settingsKey is the id half of the lock key for the settings singleton.
	settingsKey = "singleton"
)

// marshalRecord serializes a record deterministically.
//
// Determinism is not cosmetic here. A repeated Put of an unchanged record must
// produce byte-identical output, so that "the file changed" means the record
// changed; and a pre-migration backup must diff readably against the migrated
// directory. encoding/json emits struct fields in declaration order and sorts
// map keys, so fixing the indentation is the only thing left to pin.
func marshalRecord(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// safeKey rejects any identifier that could escape its entity directory or
// collide with the temp-file prefix used by writeAtomic. Deriving a filename
// from user-controlled input without this check is a path traversal.
func safeKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty", store.ErrInvalidKey)
	}
	if len(key) > 128 {
		return fmt.Errorf("%w: too long", store.ErrInvalidKey)
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_':
		default:
			return fmt.Errorf("%w: %q contains %q", store.ErrInvalidKey, key, r)
		}
	}
	return nil
}

// readJSON loads a record. A missing file is store.ErrNotFound.
func readJSON(path string, out any) error {
	raw, err := os.ReadFile(path) //nolint:gosec // fsstore is the only package that may touch state paths
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.ErrNotFound
		}
		return err
	}
	return json.Unmarshal(raw, out)
}

// listJSON loads every *.json record in dir into out via decode.
func listJSON(dir string, decode func(raw []byte) error) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // see readJSON
		if err != nil {
			// Deleted between the directory read and this open: by a Delete or
			// by the expiry sweep. A record that is gone is not in the list.
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if err := decode(raw); err != nil {
			return err
		}
	}
	return nil
}

// --- users -----------------------------------------------------------------

type userStore struct {
	locks *store.EntityLocks
	dir   string
}

func (u *userStore) path(id model.UserID) (string, error) {
	if err := safeKey(string(id)); err != nil {
		return "", err
	}
	return filepath.Join(u.dir, string(id)+".json"), nil
}

func (u *userStore) Get(_ context.Context, id model.UserID) (model.User, error) {
	p, err := u.path(id)
	if err != nil {
		return model.User{}, err
	}
	var rec model.User
	if err := readJSON(p, &rec); err != nil {
		return model.User{}, err
	}
	return rec, nil
}

func (u *userStore) List(_ context.Context) ([]model.User, error) {
	out := make([]model.User, 0, 1)
	err := listJSON(u.dir, func(raw []byte) error {
		var rec model.User
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

func (u *userStore) Put(_ context.Context, rec model.User) (model.User, error) {
	p, err := u.path(rec.ID)
	if err != nil {
		return model.User{}, err
	}

	defer u.locks.LockEntity(kindUsers, string(rec.ID))()

	var current model.User
	switch err := readJSON(p, &current); {
	case err == nil:
		if rec.Rev != current.Rev {
			return model.User{}, fmt.Errorf("%w: user %s is at rev %d, put carried %d",
				store.ErrConflict, rec.ID, current.Rev, rec.Rev)
		}
	case errors.Is(err, store.ErrNotFound):
		if rec.Rev != 0 {
			return model.User{}, fmt.Errorf("%w: user %s does not exist but put carried rev %d",
				store.ErrConflict, rec.ID, rec.Rev)
		}
	default:
		return model.User{}, err
	}

	rec.Rev++
	raw, err := marshalRecord(rec)
	if err != nil {
		return model.User{}, err
	}
	if err := writeAtomic(p, raw); err != nil {
		return model.User{}, err
	}
	return rec, nil
}

func (u *userStore) Delete(_ context.Context, id model.UserID) error {
	p, err := u.path(id)
	if err != nil {
		return err
	}
	defer u.locks.LockEntity(kindUsers, string(id))()
	if err := removeAndSync(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.ErrNotFound
		}
		return err
	}
	return nil
}

// --- schematics ------------------------------------------------------------

// schematicStore is userStore with the types swapped, deliberately rather than
// generically. The CAS branch structure -- exists, does not exist, unreadable
// -- is the part that must be identical between entities, and a shared generic
// implementation would make it identical by construction at the cost of making
// each entity's key rules and lock kind implicit. Two readable copies with a
// test each is the trade this package already made for sessions.
type schematicStore struct {
	locks *store.EntityLocks
	dir   string
}

// path derives a record path from an id through safeKey, which is what keeps a
// caller-supplied identifier from escaping the entity directory. A
// Factory schematic id is 64 lowercase hex characters and passes unchanged; an
// operator-chosen name never reaches a path at all.
func (sc *schematicStore) path(id model.SchematicID) (string, error) {
	if err := safeKey(string(id)); err != nil {
		return "", err
	}
	return filepath.Join(sc.dir, string(id)+".json"), nil
}

func (sc *schematicStore) Get(_ context.Context, id model.SchematicID) (model.Schematic, error) {
	p, err := sc.path(id)
	if err != nil {
		return model.Schematic{}, err
	}
	var rec model.Schematic
	if err := readJSON(p, &rec); err != nil {
		return model.Schematic{}, err
	}
	return rec, nil
}

func (sc *schematicStore) List(_ context.Context) ([]model.Schematic, error) {
	out := make([]model.Schematic, 0, 1)
	err := listJSON(sc.dir, func(raw []byte) error {
		var rec model.Schematic
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

func (sc *schematicStore) Put(_ context.Context, rec model.Schematic) (model.Schematic, error) {
	p, err := sc.path(rec.ID)
	if err != nil {
		return model.Schematic{}, err
	}

	defer sc.locks.LockEntity(kindSchematics, string(rec.ID))()

	var current model.Schematic
	switch err := readJSON(p, &current); {
	case err == nil:
		if rec.Rev != current.Rev {
			return model.Schematic{}, fmt.Errorf("%w: schematic %s is at rev %d, put carried %d",
				store.ErrConflict, rec.ID, current.Rev, rec.Rev)
		}
	case errors.Is(err, store.ErrNotFound):
		// A non-zero rev for a record that is not there is a conflict rather
		// than a create: it means the caller read a record that has since been
		// deleted, and silently recreating it would undo the deletion.
		if rec.Rev != 0 {
			return model.Schematic{}, fmt.Errorf("%w: schematic %s does not exist but put carried rev %d",
				store.ErrConflict, rec.ID, rec.Rev)
		}
	default:
		return model.Schematic{}, err
	}

	rec.Rev++
	raw, err := marshalRecord(rec)
	if err != nil {
		return model.Schematic{}, err
	}
	if err := writeAtomic(p, raw); err != nil {
		return model.Schematic{}, err
	}
	return rec, nil
}

func (sc *schematicStore) Delete(_ context.Context, id model.SchematicID) error {
	p, err := sc.path(id)
	if err != nil {
		return err
	}
	defer sc.locks.LockEntity(kindSchematics, string(id))()
	if err := removeAndSync(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.ErrNotFound
		}
		return err
	}
	return nil
}

// --- settings --------------------------------------------------------------

type settingsStore struct {
	locks *store.EntityLocks
	path  string
}

func (s *settingsStore) Get(_ context.Context) (model.Settings, error) {
	var rec model.Settings
	if err := readJSON(s.path, &rec); err != nil {
		return model.Settings{}, err
	}
	return rec, nil
}

func (s *settingsStore) Put(_ context.Context, rec model.Settings) (model.Settings, error) {
	defer s.locks.LockEntity(kindSettings, settingsKey)()

	var current model.Settings
	switch err := readJSON(s.path, &current); {
	case err == nil:
		if rec.Rev != current.Rev {
			return model.Settings{}, fmt.Errorf("%w: settings are at rev %d, put carried %d",
				store.ErrConflict, current.Rev, rec.Rev)
		}
	case errors.Is(err, store.ErrNotFound):
		if rec.Rev != 0 {
			return model.Settings{}, fmt.Errorf("%w: settings do not exist but put carried rev %d",
				store.ErrConflict, rec.Rev)
		}
	default:
		return model.Settings{}, err
	}

	rec.Rev++
	raw, err := marshalRecord(rec)
	if err != nil {
		return model.Settings{}, err
	}
	if err := writeAtomic(s.path, raw); err != nil {
		return model.Settings{}, err
	}
	return rec, nil
}

// --- sessions --------------------------------------------------------------

type sessionStore struct {
	locks *store.EntityLocks
	dir   string
}

func (s *sessionStore) path(id string) (string, error) {
	if err := safeKey(id); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, id+".json"), nil
}

func (s *sessionStore) Get(_ context.Context, id string) (model.Session, error) {
	p, err := s.path(id)
	if err != nil {
		return model.Session{}, err
	}
	var rec model.Session
	if err := readJSON(p, &rec); err != nil {
		return model.Session{}, err
	}
	return rec, nil
}

func (s *sessionStore) List(_ context.Context) ([]model.Session, error) {
	out := make([]model.Session, 0, 4)
	err := listJSON(s.dir, func(raw []byte) error {
		var rec model.Session
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

// Put upserts a session. Sessions are rewritten on nearly every request, so
// they carry a revision for consistency with the rest of the store but do not
// enforce CAS: the session manager is the single writer per token, and a
// spurious 409 there would log the operator out for no reason.
func (s *sessionStore) Put(_ context.Context, rec model.Session) (model.Session, error) {
	p, err := s.path(rec.ID)
	if err != nil {
		return model.Session{}, err
	}
	defer s.locks.LockEntity(kindSessions, rec.ID)()

	var current model.Session
	if err := readJSON(p, &current); err == nil {
		rec.Rev = current.Rev
	} else if !errors.Is(err, store.ErrNotFound) {
		return model.Session{}, err
	}

	rec.Rev++
	raw, err := marshalRecord(rec)
	if err != nil {
		return model.Session{}, err
	}
	if err := writeAtomic(p, raw); err != nil {
		return model.Session{}, err
	}
	return rec, nil
}

// reapExpired removes session records whose expiry has passed, and reports how
// many went.
//
// scs runs no background cleanup for a user-supplied Store: the built-in stores
// each start their own goroutine and scsstore starts none. The only deletion
// paths are Find, which drops a session it is asked about after expiry, and
// Delete. A session that is never looked up again -- the normal case, because
// the token left with the browser -- stayed on disk forever, and every login
// added one. Nothing broke, but the count only grew, and with it the cost of
// the three places that call List: InvalidateUser on every password
// change, scsstore.All, and the permission Guard walk at every startup.
func (s *sessionStore) reapExpired(ctx context.Context, now time.Time) (int, error) {
	recs, err := s.List(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, rec := range recs {
		if now.Before(rec.ExpiresAt) {
			continue
		}
		if err := s.Delete(ctx, rec.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func (s *sessionStore) Delete(_ context.Context, id string) error {
	p, err := s.path(id)
	if err != nil {
		return err
	}
	defer s.locks.LockEntity(kindSessions, id)()
	if err := removeAndSync(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}
