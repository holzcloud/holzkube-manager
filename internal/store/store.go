// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package store defines holzkube-manager's persistence seam.
//
// The interface is deliberately entity-shaped and never path-shaped:
// store.Users().Get(ctx, id), never store.ReadFile("users/x.json"). No method
// here accepts or returns a filesystem path. That is what makes the eventual
// fsstore -> sqlitestore swap a single new implementation with zero changes
// above. Any os.ReadFile outside internal/store/fsstore is an architecture bug.
package store

import (
	"context"
	"errors"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

var (
	// ErrNotFound is returned when a record does not exist.
	ErrNotFound = errors.New("store: record not found")

	// ErrConflict is returned when a Put carries a Rev that is not the stored
	// one. Callers map it to 409 Conflict.
	ErrConflict = errors.New("store: revision conflict")

	// ErrInvalidKey is returned for a key that cannot address a record.
	ErrInvalidKey = errors.New("store: invalid key")

	// ErrAlreadyRunning is returned when the data directory is already held by
	// another process. It is a refusal to start, not a retryable condition:
	// two instances on one directory is a corruption path that no in-process
	// locking can detect.
	ErrAlreadyRunning = errors.New("store: data directory already in use by another process")
)

// TempFilePrefix marks a record that is being written and is not yet in place.
//
// The prefix is part of the crash contract, not an implementation detail: a
// process killed between writing the temporary file and renaming it leaves one
// behind, and the next start must recognise and remove it rather than ever
// read it as state. It lives here because everything that creates such a file
// (fsstore, migrate, tlsx) and everything that must recognise one (the startup
// sweeper, the backup exclusion) needs the same string. A package that invents
// its own prefix writes files nothing sweeps -- which for tlsx meant orphaned
// private keys.
const TempFilePrefix = ".holzkube-manager-tmp-"

// Store is the root of the persistence seam.
type Store interface {
	Users() UserStore
	Settings() SettingsStore
	Sessions() SessionStore
	Schematics() SchematicStore

	// Clusters, ClusterSecrets and Machines are the inventory (the store seam's
	// second use). They are three entities and not one because a cluster's
	// secrets must be reachable only by code that asks for them by name: a
	// handler that serialises a Cluster cannot leak PKI it never loaded.
	Clusters() ClusterStore
	ClusterSecrets() ClusterSecretStore
	Machines() MachineStore

	// Jobs holds long-running operations. They are records and not goroutines
	// because the engine's whole claim is that a restart can say where a job
	// was, and a goroutine that died says nothing.
	Jobs() JobStore

	// Patches holds reusable configuration patches. The entity is ordinary;
	// what is not is that nothing ever deletes from it in the normal course of
	// things -- an edit writes a new version and marks the old superseded, so
	// that "what exactly was applied in March" has an answer.
	Patches() PatchStore

	// MachineClasses holds named label selectors over the inventory. It is an
	// entity of its own rather than a field on a cluster because a class is a
	// question about the whole fleet, and the thing that points at one is the
	// cluster definition rather than the other way round.
	MachineClasses() MachineClassStore

	// ConfigBaselines holds, per node, the last configuration the daemon knew
	// the node to have, for drift detection. Get does not report a damaged
	// record as a missing one: a baseline that cannot be read is an error and
	// not ErrNotFound, so that a caller never mistakes it for a first sight and
	// overwrites it.
	ConfigBaselines() ConfigBaselineStore

	Close() error
}

// ClusterStore holds the managed clusters.
type ClusterStore interface {
	Get(ctx context.Context, id model.ClusterID) (model.Cluster, error)
	List(ctx context.Context) ([]model.Cluster, error)
	Put(ctx context.Context, rec model.Cluster) (model.Cluster, error)
	Delete(ctx context.Context, id model.ClusterID) error
}

// ClusterSecretStore holds cluster PKI and joining material, keyed by the same
// id as the cluster it belongs to.
//
// It has no List, and the absence is the point: nothing legitimately needs
// every cluster's secrets at once, and a method that hands them out in bulk is
// a method some future screen will call. Deleting a cluster deletes its
// secrets through the cluster service, which is the only caller that knows
// both ids are the same one.
type ClusterSecretStore interface {
	Get(ctx context.Context, id model.ClusterID) (model.ClusterSecrets, error)
	Put(ctx context.Context, rec model.ClusterSecrets) (model.ClusterSecrets, error)
	Delete(ctx context.Context, id model.ClusterID) error
}

// JobStore holds long-running operations.
type JobStore interface {
	Get(ctx context.Context, id model.JobID) (model.Job, error)
	List(ctx context.Context) ([]model.Job, error)
	Put(ctx context.Context, rec model.Job) (model.Job, error)
	Delete(ctx context.Context, id model.JobID) error
}

// PatchStore holds reusable configuration patches.
type PatchStore interface {
	Get(ctx context.Context, id model.PatchID) (model.Patch, error)
	List(ctx context.Context) ([]model.Patch, error)
	Put(ctx context.Context, rec model.Patch) (model.Patch, error)
	Delete(ctx context.Context, id model.PatchID) error
}

// MachineClassStore holds the named selectors.
type MachineClassStore interface {
	Get(ctx context.Context, id model.MachineClassID) (model.MachineClass, error)
	List(ctx context.Context) ([]model.MachineClass, error)
	Put(ctx context.Context, rec model.MachineClass) (model.MachineClass, error)
	Delete(ctx context.Context, id model.MachineClassID) error
}

// ConfigBaselineStore holds one baseline per node, keyed by the machine id.
type ConfigBaselineStore interface {
	Get(ctx context.Context, id model.MachineID) (model.ConfigBaseline, error)
	List(ctx context.Context) ([]model.ConfigBaseline, error)
	Put(ctx context.Context, rec model.ConfigBaseline) (model.ConfigBaseline, error)
	Delete(ctx context.Context, id model.MachineID) error
}

// MachineStore holds the node inventory, flat and keyed by UUID.
type MachineStore interface {
	Get(ctx context.Context, id model.MachineID) (model.Machine, error)
	List(ctx context.Context) ([]model.Machine, error)
	Put(ctx context.Context, rec model.Machine) (model.Machine, error)
	Delete(ctx context.Context, id model.MachineID) error
}

// UserStore holds operator accounts.
type UserStore interface {
	Get(ctx context.Context, id model.UserID) (model.User, error)
	List(ctx context.Context) ([]model.User, error)
	Put(ctx context.Context, rec model.User) (model.User, error)
	Delete(ctx context.Context, id model.UserID) error
}

// SettingsStore holds the singleton settings record. It has no List or Delete
// because there is exactly one, always: a singleton with a List method is an
// invitation to write code that assumes otherwise.
type SettingsStore interface {
	Get(ctx context.Context) (model.Settings, error)
	Put(ctx context.Context, rec model.Settings) (model.Settings, error)
}

// SchematicStore holds Image Factory schematics.
//
// Schematics are persisted through this seam rather than as an ad-hoc file or
// a column bolted onto something else, so that reshaping the record later costs
// a migration and not an edit. It carries the same fixed method set as
// UserStore for the same reason: what it must not become is a query interface.
// The moment a caller can ask for "the schematics for cluster X, usable only,
// newest first", the filter lives in the store and the swap to another backend
// stops being a single new implementation.
type SchematicStore interface {
	Get(ctx context.Context, id model.SchematicID) (model.Schematic, error)
	List(ctx context.Context) ([]model.Schematic, error)
	Put(ctx context.Context, rec model.Schematic) (model.Schematic, error)
	Delete(ctx context.Context, id model.SchematicID) error
}

// SessionStore holds server-side sessions. It backs the session manager, so
// that session state travels through the same seam as everything else rather
// than reaching around it to the filesystem.
type SessionStore interface {
	Get(ctx context.Context, id string) (model.Session, error)
	List(ctx context.Context) ([]model.Session, error)
	Put(ctx context.Context, rec model.Session) (model.Session, error)
	Delete(ctx context.Context, id string) error
}
