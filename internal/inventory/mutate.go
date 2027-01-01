// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// SetLock opens or closes a cluster's read-only mutation lock.
//
// Unlocking is itself a destructive route -- it is what makes every other
// destructive route reachable -- so it sits behind the sudo window and is
// audited like one. The lock is enforced server-side at the route; a
// lock the UI merely honours is not a lock, which is the same argument that
// put dry-run into the transport rather than into a handler.
func (s *Service) SetLock(ctx context.Context, id model.ClusterID, locked bool) (model.Cluster, error) {
	c, err := s.deps.Store.Clusters().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.Cluster{}, ErrNotFound
		}
		return model.Cluster{}, err
	}
	if c.Locked == locked {
		return c, nil
	}
	c.Locked = locked
	return s.deps.Store.Clusters().Put(ctx, c)
}

// SetActAs records whose name this cluster's Kubernetes requests arrive under.
//
// It is stored rather than derived because it is the CLUSTER's idea of the user
// -- what its authenticator produces, prefix and all -- and this product cannot
// know that. Setting it to the wrong string is a cluster where every screen is
// refused, which is why the route that calls this offers a preview first.
func (s *Service) SetActAs(
	ctx context.Context, id model.ClusterID, user string, groups []string,
) (model.Cluster, error) {
	c, err := s.deps.Store.Clusters().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.Cluster{}, ErrNotFound
		}
		return model.Cluster{}, err
	}
	c.ActAs = strings.TrimSpace(user)
	c.ActAsGroups = groups
	if c.ActAs == "" {
		// No user means no groups either: groups without a user would be sent
		// with nothing to attach them to, which the API server refuses in a way
		// nobody could read back to this setting.
		c.ActAsGroups = nil
	}
	return s.deps.Store.Clusters().Put(ctx, c)
}

// SetBackupSchedule stores a cluster's etcd snapshot schedule. It is not gated
// by the cluster's read-only lock: it changes nothing on any node, and an
// imported cluster is exactly the one whose operator wants it backed up.
func (s *Service) SetBackupSchedule(
	ctx context.Context, id model.ClusterID, sched model.BackupSchedule,
) (model.Cluster, error) {
	c, err := s.deps.Store.Clusters().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.Cluster{}, ErrNotFound
		}
		return model.Cluster{}, err
	}
	sched.Since = s.deps.Now().UTC()
	if !sched.Enabled() {
		// "Off" is the absence of a record, so a cluster that never had a
		// schedule and one that turned it off are the same file.
		c.BackupSchedule = nil
	} else {
		c.BackupSchedule = &sched
	}
	return s.deps.Store.Clusters().Put(ctx, c)
}

// CheckLock is what the route middleware asks before a mutating cluster-scoped
// operation runs.
//
// A machine that belongs to no cluster is not locked: there is no cluster to
// have adopted it read-only, and refusing would make an unassigned machine
// permanently untouchable.
func (s *Service) CheckLock(ctx context.Context, id model.ClusterID) error {
	if id == "" {
		return nil
	}
	c, err := s.deps.Store.Clusters().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	if c.Locked {
		return fmt.Errorf("%w: %s was adopted read-only; unlock it before changing anything on it",
			ErrClusterLocked, c.Name)
	}
	return nil
}

// SetMachineLock marks a node upgrades skip, or clears the mark.
//
// It is deliberately **not** gated behind the cluster's read-only lock, and
// that is the one thing worth arguing about here. A locked cluster refuses
// mutation *of its nodes*; this changes nothing on any node. It is a note
// holzkube-manager keeps about what it should not do, and refusing to let an
// operator write that note on a cluster they have marked read-only would be
// refusing them the safer of the two states.
//
// A lock carries a reason because a lock nobody can explain is a lock the next
// person clears because it is in the way.
func (s *Service) SetMachineLock(
	ctx context.Context,
	id model.MachineID,
	locked bool,
	reason string,
) (MachineView, error) {
	rec, err := s.deps.Store.Machines().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return MachineView{}, ErrNotFound
		}
		return MachineView{}, err
	}

	rec.Locked = locked
	rec.LockReason = reason
	if !locked {
		// Cleared rather than kept: a reason left behind on an unlocked node
		// reads as a lock that is still in force.
		rec.LockReason = ""
	}

	saved, err := s.deps.Store.Machines().Put(ctx, rec)
	if err != nil {
		return MachineView{}, err
	}

	s.deps.Logger.Info("machine lock changed",
		slog.String("machine", string(id)),
		slog.Bool("locked", locked),
		slog.String("reason", reason))

	return s.viewOf(saved), nil
}

// ClusterOfMachine reports which cluster a machine belongs to, so that a route
// scoped to a node can be checked against its cluster's lock.
func (s *Service) ClusterOfMachine(ctx context.Context, id model.MachineID) (model.ClusterID, error) {
	rec, err := s.deps.Store.Machines().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", ErrNotFound
		}
		return "", err
	}
	return rec.Cluster, nil
}

// ForgetMachine removes a machine from the inventory.
//
// It removes the record and touches the machine not at all: there is no cordon,
// no drain and no reset here (those are node actions of their own). It happens
// only on an explicit operator action and never on a timer -- no TTL, no
// "unreachable for N days, therefore gone". A record that disappears on its own
// is exactly the record an operator needed during the outage that made it
// disappear.
func (s *Service) ForgetMachine(ctx context.Context, id model.MachineID) error {
	if err := s.deps.Store.Machines().Delete(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}

	// Its observers end with it: left running they would ask a node that is no
	// longer in the inventory, for the life of the process.
	s.mu.Lock()
	delete(s.observed, id)
	sup := s.supervised[id]
	delete(s.supervised, id)
	s.mu.Unlock()
	if sup != nil {
		sup.cancel()
	}
	return nil
}

// ForgetCluster removes a cluster, its secrets and its machines' membership.
//
// The machines survive as unassigned records rather than being deleted with
// the cluster: they are physical machines that still exist, and a screen that
// forgets them because a cluster was removed has lost the inventory's point.
func (s *Service) ForgetCluster(ctx context.Context, id model.ClusterID) error {
	if _, err := s.deps.Store.Clusters().Get(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}

	machines, err := s.deps.Store.Machines().List(ctx)
	if err != nil {
		return err
	}
	for _, m := range machines {
		if m.Cluster != id {
			continue
		}
		if err := s.unassign(ctx, m.ID); err != nil {
			return err
		}
	}

	// Secrets first, then the cluster: the invariant worth preserving under a
	// partial failure is "no bundle without its cluster", because an orphaned
	// bundle is cluster PKI on disk that nothing refers to and nothing will
	// ever clean up.
	if err := s.deps.Store.ClusterSecrets().Delete(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return s.deps.Store.Clusters().Delete(ctx, id)
}

// unassign takes one machine out of its cluster, and retries the whole
// read-decide-write rather than the write.
//
// A supervisor is observing every machine in the inventory the entire time, so
// a record read here is a record a heartbeat may write a snapshot onto a
// millisecond later -- and the Put then carries a revision that no longer
// exists. Without this, forgetting a cluster failed with "revision conflict"
// whenever a refresh landed in that window, which is a coin toss weighted by
// how busy the machine is: it never happened on the operator's Pi and failed on
// the first CI run that had the test for it. The operator would have seen the
// cluster stay, with an error naming a revision.
//
// Retrying the read too is what makes it correct rather than merely luckier:
// the snapshot the heartbeat just wrote is kept, and only the cluster field is
// taken off the record that is actually stored. It is the same loop
// recordMachine uses, for the same reason.
func (s *Service) unassign(ctx context.Context, id model.MachineID) error {
	for range writeAttempts {
		rec, err := s.deps.Store.Machines().Get(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// Forgotten by somebody else in the meantime, which is the
				// outcome this was aiming at.
				return nil
			}
			return err
		}
		if rec.Cluster == "" {
			return nil
		}
		rec.Cluster = ""

		switch _, err := s.deps.Store.Machines().Put(ctx, rec); {
		case err == nil:
			return nil
		case errors.Is(err, store.ErrConflict):
			continue
		default:
			return err
		}
	}
	return fmt.Errorf("%w: the record for machine %s changed under %d successive attempts while "+
		"its cluster was being forgotten", store.ErrConflict, id, writeAttempts)
}

// AddManual records a machine the operator named by address.
//
// It is the always-available second way into the inventory: after an
// import the membership fills itself, but a cluster with discovery switched
// off, or a cluster that is entirely down, leaves the operator with an address
// and nothing else. It is deliberately not a subnet scan -- that is a
// different capability and belongs where maintenance-mode machines have to be
// found.
func (s *Service) AddManual(ctx context.Context, cluster model.ClusterID, addr string) (model.Machine, error) {
	creds, err := s.clusterCreds(ctx, cluster)
	if err != nil {
		return model.Machine{}, err
	}

	provisional := talos.Target{
		Cluster: cluster,
		Machine: model.MachineID("manual:" + addr),
		Addr:    addr,
	}

	cc, err := talos.NewClusterClient(ctx, s.deps.Dialer, provisional, creds, s.deps.Mode)
	if err != nil {
		return model.Machine{}, err
	}
	defer cc.Close() //nolint:errcheck // the verdict is not a close error's to change

	facts, err := cc.NodeFacts(ctx)
	if err != nil {
		return model.Machine{}, err
	}

	role := model.RoleWorker
	if members, err := cc.Members(ctx); err == nil {
		for _, m := range members {
			// Matched on the HOSTNAME. A Talos cluster.Member is named after
			// the node's hostname, so this used to compare that string against
			// a UUID and never match -- which meant every machine added by
			// address was filed as a worker, control-plane nodes included, and
			// a worker is excluded from the etcd reads only control-plane
			// nodes get. Same confusion as the one adoptMembers carried.
			if m.Hostname != "" && m.Hostname == facts.Hostname && m.ControlPlane {
				role = model.RoleControlPlane
			}
		}
	} else {
		// Without a membership list the role is not known, and guessing
		// "worker" would silently exclude a control-plane node from the etcd
		// reads that only control-plane nodes get.
		role = model.RoleUnknown
	}

	rec, err := s.recordMachine(ctx, cluster, facts, addr, role)
	if err != nil {
		return model.Machine{}, err
	}
	s.deps.Logger.Info("machine added by address",
		slog.String("machine", string(rec.ID)), slog.String("addr", addr))
	return rec, nil
}

// Connect opens a cluster client to one machine in the inventory.
//
// It is the one way anything outside this package reaches a node, and that is
// deliberate: the credentials belong to the cluster, the address is a hint on
// the machine record, and a caller that assembled either itself would be a
// second answer to "how do we reach a node" that nothing keeps in step with
// the first. The stream readers are one such caller; the jobs are another.
//
// Because it is the one way, it is also the one place the observer of the
// configuration drift watch is hung on a client (SetApplyObserver): the
// configuration service, the Kubernetes upgrade and the CA rotation all get
// their client here, and none of them has to remember anything.
//
// The caller owns the returned client and must Close it.
func (s *Service) Connect(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
	rec, err := s.deps.Store.Machines().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	creds, err := s.clusterCreds(ctx, rec.Cluster)
	if err != nil {
		// Named, because the bare store error is "record not found" and that
		// sentence tells an operator nothing about which record or why. The
		// two ways to get here are both worth distinguishing: a machine in no
		// cluster has no credentials to be found, and a machine in a cluster
		// whose secrets are gone is a cluster that was forgotten or a data
		// directory that was restored from an incomplete backup.
		if errors.Is(err, store.ErrNotFound) {
			if rec.Cluster == "" {
				return nil, fmt.Errorf("inventory: %s belongs to no cluster, so there are no "+
					"credentials to reach it with. Assign it to one, or provision it", id)
			}
			return nil, fmt.Errorf("inventory: cluster %s has no stored PKI, so %s cannot be "+
				"reached. The cluster record exists and its secrets do not, which is what a "+
				"forgotten cluster or a restore from an incomplete backup looks like",
				rec.Cluster, id)
		}
		return nil, err
	}

	cc, err := talos.NewClusterClient(ctx, s.deps.Dialer, talos.Target{
		Cluster: rec.Cluster,
		Machine: rec.ID,
		Addr:    rec.Addr,

		VerifyMachine: true,
	}, creds, s.deps.Mode)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	observer := s.applyObserver
	s.mu.Unlock()
	if observer != nil {
		cc.SetApplyObserver(observer)
	}
	return cc, nil
}

// SetApplyObserver gives the inventory the observer every client from Connect
// carries: the configuration drift watch hears each configuration this
// installation sends to a node, before the RPC and with its result. A setter
// because the watch is built after the inventory, from its connector. Nil takes
// it away again; a client that was already given out keeps the one it was given.
func (s *Service) SetApplyObserver(o talos.ApplyObserver) {
	s.mu.Lock()
	s.applyObserver = o
	s.mu.Unlock()
}
