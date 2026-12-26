// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

// The automated etcd restore: wipe the etcd data of every control-plane node,
// then recover one of them from a snapshot and let the others join it.
//
// The order of the steps is the safety property:
//
//  1. check the snapshot and every control-plane node. Nothing has changed, and
//     every refusal that can be known stands here.
//  2. wipe. All nodes are told at once: a node wiped while the others still
//     have a quorum would join them again and copy the old data back.
//  3. wait until every node has rebooted and has no etcd data. The reset call
//     only starts a reset, so its success says nothing.
//  4. send the snapshot to one node and ask it to recover.
//  5. wait for a healthy cluster. The recovery call, too, only starts it.
//
// No node is wiped once a recovery has been sent, by this job or by a later
// one, until the restored cluster was seen healthy or an administrator settled
// it. Every failure says what state the cluster is in and what to do next.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// JobKindEtcdRestore is the automated restore.
const JobKindEtcdRestore = model.JobKind("cluster.restore-etcd")

const (
	// RestoreBudget is how long each of the two waits lasts: for the wiped
	// nodes to come back, and for the recovered cluster to be healthy. A wiped
	// node has to pull the etcd image again.
	RestoreBudget = 15 * time.Minute

	// RestorePoll is the pause between two looks.
	RestorePoll = 5 * time.Second

	// rebootMargin is how much later a boot time has to be to count as a new
	// boot: a node's idea of when it booted moves a little with its clock.
	rebootMargin = 5 * time.Second

	restoreReadTimeout = 30 * time.Second
)

const (
	restoreParamSnapshot = "snapshot"
	restoreParamTarget   = "target"
	restoreParamNodes    = "nodes"
	restoreParamVolumes  = "volumes"
	restoreParamAck      = "acknowledged"
	restoreParamSafety   = "safety"
	restoreParamInstance = "instance"

	keepRestoreSnapshots = 2
)

// RestoreNode is one control-plane node of a restore plan.
type RestoreNode struct {
	Machine  model.MachineID `json:"machine"`
	Hostname string          `json:"hostname,omitempty"`

	// HasEtcdData says the node will be wiped; one without is left alone.
	HasEtcdData bool `json:"has_etcd_data"`

	// Volumes are what a wipe of this node names.
	Volumes []string `json:"volumes"`
}

// RestorePlan is what an administrator confirms.
type RestorePlan struct {
	Cluster  model.ClusterID `json:"cluster"`
	Snapshot StagedSnapshot  `json:"snapshot"`
	Target   model.MachineID `json:"target"`
	Nodes    []RestoreNode   `json:"nodes"`

	// RecoverySent says an earlier restore sent a recovery and was never seen
	// to succeed. This one wipes nothing.
	RecoverySent bool `json:"recovery_sent"`

	// EtcdAnswers says etcd still answers on a node, so a copy of it is taken
	// before anything is wiped.
	EtcdAnswers bool `json:"etcd_answers"`

	// Acknowledge is what the administrator has to name as known before this
	// can be confirmed, and Warnings what they are only told.
	Acknowledge []string `json:"acknowledge"`
	Warnings    []string `json:"warnings"`

	instance string
}

// NodeIDs are the plan's nodes, sorted.
func (p RestorePlan) NodeIDs() []model.MachineID {
	ids := make([]model.MachineID, 0, len(p.Nodes))
	for _, n := range p.Nodes {
		ids = append(ids, n.Machine)
	}
	slices.Sort(ids)
	return ids
}

// Params is what a confirmation is bound to and what the job stores.
func (p RestorePlan) Params() map[string]string {
	ids := make([]string, 0, len(p.Nodes))
	volumes := make([]string, 0, len(p.Nodes))
	for _, n := range p.Nodes {
		ids = append(ids, string(n.Machine))
		volumes = append(volumes, string(n.Machine)+":"+strings.Join(n.Volumes, "+"))
	}
	slices.Sort(ids)
	slices.Sort(volumes)
	safety := "no"
	if p.EtcdAnswers {
		safety = "yes"
	}
	return map[string]string{
		restoreParamAck:      strings.Join(p.Acknowledge, "\n"),
		restoreParamSafety:   safety,
		restoreParamInstance: p.instance,
		restoreParamSnapshot: p.Snapshot.SHA256,
		restoreParamTarget:   string(p.Target),
		restoreParamNodes:    strings.Join(ids, ","),
		restoreParamVolumes:  strings.Join(volumes, ","),
	}
}

func controlPlanes(machines []model.Machine) []model.Machine {
	out := make([]model.Machine, 0, len(machines))
	for _, m := range walkOrder(machines) {
		if m.Role == model.RoleControlPlane {
			out = append(out, m)
		}
	}
	return out
}

// restoreRead is one look at one node, on a connection of its own: a node that
// is rebooting takes its connections with it.
func (d Deps) restoreRead(
	ctx context.Context,
	id model.MachineID,
	read func(ctx context.Context, cc *talos.ClusterClient) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, restoreReadTimeout)
	defer cancel()
	cc, err := d.connectVerified(ctx, id)
	if err != nil {
		return err
	}
	defer cc.Close() //nolint:errcheck // the read's verdict is its own
	return read(ctx, cc)
}

// connectVerified connects to a machine and has it say that it is that one:
// an address is a lease, and what is at it may be another node by now.
func (d Deps) connectVerified(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
	cc, err := d.Connect(ctx, id)
	if err != nil {
		return nil, err
	}
	idCtx, cancel := context.WithTimeout(ctx, restoreReadTimeout)
	defer cancel()
	got, err := cc.MachineUUID(idCtx)
	if err == nil && got != id {
		err = fmt.Errorf("upgrade: the node at this address says it is another machine (%s)", got)
	}
	if err != nil {
		_ = cc.Close()
		return nil, err
	}
	return cc, nil
}

func (d Deps) clusterUnlocked(ctx context.Context, cluster model.ClusterID) error {
	if d.ClusterLocked == nil {
		return nil
	}
	return d.ClusterLocked(ctx, cluster)
}

// clusterCA is the authority an uploaded snapshot is compared with.
func (d Deps) clusterCA(ctx context.Context, cluster model.ClusterID) ([]byte, error) {
	if d.ClusterCA == nil {
		return nil, errors.New("upgrade: this instance cannot tell whose snapshot this is")
	}
	ca, err := d.ClusterCA(ctx, cluster)
	if err != nil {
		return nil, fmt.Errorf("upgrade: the cluster's certificate authority could not be read: %w", err)
	}
	return ca, nil
}

type nodeLook struct {
	hasData bool
	boot    time.Time
	labels  []string
}

func (d Deps) look(ctx context.Context, id model.MachineID) (nodeLook, error) {
	var out nodeLook
	err := d.restoreRead(ctx, id, func(ctx context.Context, cc *talos.ClusterClient) error {
		var err error
		if out.boot, err = cc.BootTime(ctx); err != nil {
			return err
		}
		if out.labels, err = cc.EtcdWipeLabels(ctx); err != nil {
			return err
		}
		out.hasData, err = cc.HasEtcdData(ctx)
		return err
	})
	return out, err
}

// planRestore looks at everything and changes nothing. It refuses unless every
// control-plane node of the cluster is known and answers.
func (d Deps) planRestore(
	ctx context.Context, cluster model.ClusterID, sha string, target model.MachineID,
) (RestorePlan, map[model.MachineID]nodeLook, error) {
	if d.DryRun {
		return RestorePlan{}, nil, ErrRestoreDryRun
	}
	if d.Restores == nil {
		return RestorePlan{}, nil, ErrNoSnapshotStore
	}

	f, snap, err := d.Restores.open(cluster, sha)
	if err != nil {
		return RestorePlan{}, nil, err
	}
	_ = f.Close()
	ca, err := d.clusterCA(ctx, cluster)
	if err != nil {
		return RestorePlan{}, nil, err
	}
	facts, err := d.Restores.inspect(d.Restores.path(cluster, sha), snap)
	if err != nil {
		return RestorePlan{}, nil, err
	}
	snap.Cluster = facts.cluster(ca)

	machines, err := d.Machines(ctx, cluster)
	if err != nil {
		return RestorePlan{}, nil, err
	}
	cps := controlPlanes(machines)
	if len(cps) == 0 {
		return RestorePlan{}, nil, refused("the cluster has no control-plane node in the inventory")
	}
	if !slices.ContainsFunc(cps, func(m model.Machine) bool { return m.ID == target }) {
		return RestorePlan{}, nil, refused("the node to restore onto is not a control-plane node of this cluster")
	}

	for _, m := range machines {
		if m.Role != model.RoleControlPlane && m.Role != model.RoleWorker {
			return RestorePlan{}, nil, refused("it is not known whether %s is a control-plane node, and "+
				"a control-plane node left out keeps the old etcd", nameOf(m))
		}
	}

	rec, err := d.Restores.load(cluster)
	if err != nil {
		return RestorePlan{}, nil, err
	}
	if rec != nil && rec.RecoverySentAt != nil && rec.RecoveryTarget != target {
		first := string(rec.RecoveryTarget)
		for _, m := range cps {
			if m.ID == rec.RecoveryTarget {
				first = nameOf(m)
			}
		}
		return RestorePlan{}, nil, refused("a recovery was already sent to %s, and restoring onto a "+
			"second node makes two clusters out of one. Restore onto %s, or check the etcd members "+
			"and settle the previous restore", first, first)
	}

	plan := RestorePlan{
		Cluster: cluster, Snapshot: snap, Target: target,
		RecoverySent: rec != nil && rec.RecoverySentAt != nil,
		Acknowledge:  []string{}, Warnings: []string{}, instance: d.Restores.instance,
	}
	looks := map[model.MachineID]nodeLook{}
	for _, m := range cps {
		if m.Locked {
			return RestorePlan{}, nil, refused("%s is locked, and a restore wipes every control-plane "+
				"node. %s", nameOf(m), SkipReason(m))
		}
		l, err := d.look(ctx, m.ID)
		if err != nil {
			return RestorePlan{}, nil, refused("every control-plane node has to answer before any is "+
				"wiped, and %s did not: %w", nameOf(m), err)
		}
		if plan.RecoverySent && l.hasData {
			return RestorePlan{}, nil, refused("a recovery was already sent to this cluster on %s and %s "+
				"has etcd data, so nothing is wiped again. Check the etcd members: if the cluster is "+
				"healthy, settle the previous restore and you are done. If it is not and you want to "+
				"restore again from the start, settle it first",
				rec.RecoverySentAt.UTC().Format(time.RFC3339), nameOf(m))
		}
		looks[m.ID] = l
		if l.hasData && d.probeStatus(ctx, m.ID) == nil {
			plan.EtcdAnswers = true
		}
		plan.Nodes = append(plan.Nodes, RestoreNode{
			Machine: m.ID, Hostname: m.Hostname, HasEtcdData: l.hasData, Volumes: l.labels,
		})
	}

	if err := d.unknownControlPlane(ctx, cps); err != nil {
		return RestorePlan{}, nil, err
	}

	// Discovery forgets a node half an hour after it went quiet. The snapshot
	// does not: its members are another list of who was control plane.
	for _, e := range facts.members {
		known := slices.ContainsFunc(cps, func(m model.Machine) bool { return matchesMachine(e, m) })
		if !known {
			plan.Acknowledge = append(plan.Acknowledge, fmt.Sprintf("the snapshot lists the etcd member "+
				"%q, which is no control-plane node in the inventory: it is gone for good, or it has "+
				"to be added first", e.Name))
		}
	}
	switch snap.Cluster {
	case snapshotOfOtherCluster:
		plan.Acknowledge = append(plan.Acknowledge, "the snapshot was made under another Kubernetes "+
			"certificate authority than this cluster's")
	case snapshotOfUnknownCluster:
		plan.Warnings = append(plan.Warnings, "The snapshot holds nothing that says which cluster it "+
			"is from. Make sure it is this one.")
	}
	if plan.EtcdAnswers {
		plan.Warnings = append(plan.Warnings, "etcd still answers on a node, so this cluster may be "+
			"healthy. Everything changed since the snapshot was taken is rolled back. A copy of the "+
			"etcd of now is kept before anything is wiped.")
	}
	slices.Sort(plan.Acknowledge)
	return plan, looks, nil
}

// unknownControlPlane refuses when a node the cluster counts as control plane
// is not in the inventory: it would be left running the old etcd, which makes
// two clusters out of one. The nodes' discovery list is asked, and etcd's own
// member list where etcd still answers.
func (d Deps) unknownControlPlane(ctx context.Context, cps []model.Machine) error {
	for _, m := range cps {
		var discovered []talos.Member
		err := d.restoreRead(ctx, m.ID, func(ctx context.Context, cc *talos.ClusterClient) error {
			var err error
			discovered, err = cc.Members(ctx)
			return err
		})
		if err != nil {
			return refused("the cluster members %s knows could not be read: %w", nameOf(m), err)
		}
		for _, found := range discovered {
			if !found.ControlPlane {
				continue
			}
			known := slices.ContainsFunc(cps, func(c model.Machine) bool {
				if c.Hostname != "" && strings.EqualFold(c.Hostname, found.Hostname) {
					return true
				}
				for _, a := range found.Addresses {
					if matchesMachine(Member{PeerURLs: []string{"https://" + hostPort(a)}}, c) {
						return true
					}
				}
				return false
			})
			if !known {
				return refused("%s knows a control-plane node %q that is not in the inventory. Add it "+
					"first: a control-plane node left out keeps the old etcd", nameOf(m), found.Hostname)
			}
		}

		// No answer is expected here: a cluster that needs a restore often has
		// no quorum.
		var list MemberList
		if err := d.restoreRead(ctx, m.ID, func(ctx context.Context, cc *talos.ClusterClient) error {
			var err error
			list, err = Members(ctx, cc, cps)
			return err
		}); err != nil {
			continue
		}
		for _, e := range list.Members {
			if e.Machine == "" {
				return refused("etcd lists a member %q that no control-plane node in the inventory "+
					"accounts for. Add that node first, or remove the member if the node is gone", e.Name)
			}
		}
	}
	return nil
}

func hostPort(addr string) string {
	if strings.Contains(addr, ":") {
		return "[" + addr + "]:2380"
	}
	return addr + ":2380"
}

// restoreRun is one job's view of its parameters.
type restoreRun struct {
	d       Deps
	cluster model.ClusterID
	sha     string
	target  model.MachineID
	nodes   []model.MachineID
}

func restoreSteps(d Deps, j model.Job) ([]jobs.Step, error) {
	r := restoreRun{
		d: d, cluster: j.Cluster,
		sha:    j.Params[restoreParamSnapshot],
		target: model.MachineID(j.Params[restoreParamTarget]),
	}
	for _, id := range strings.Split(j.Params[restoreParamNodes], ",") {
		if id != "" {
			r.nodes = append(r.nodes, model.MachineID(id))
		}
	}
	if r.cluster == "" || r.sha == "" || r.target == "" || len(r.nodes) == 0 {
		return nil, errors.New("upgrade: an etcd restore names a cluster, a snapshot, a node and the " +
			"control-plane nodes")
	}

	// The two waits and the check only read, so a restart runs them again. The
	// wipe consults the record and never sends a node a second reset. Each of
	// them answers "not yet" for that reason.
	again := func(context.Context, *model.Job) (bool, error) { return false, nil }

	return []jobs.Step{
		{Name: "check the snapshot and every control-plane node", Do: r.check, Happened: again},
		{Name: "wipe etcd on every control-plane node", Do: r.wipe, Happened: again, NoCancel: true},
		{
			Name: "wait for the nodes to come back with empty etcd",
			Do:   r.waitEmpty, Happened: again, NoCancel: true,
		},
		{Name: "restore etcd from the snapshot", Do: r.recover, Happened: r.recovered, NoCancel: true},
		{Name: "wait for a healthy cluster", Do: r.waitHealthy, Happened: again},
	}, nil
}

// machines answers the control-plane nodes the job was submitted for, and
// refuses when the cluster's are no longer those.
func (r restoreRun) machines(ctx context.Context) ([]model.Machine, error) {
	machines, err := r.d.Machines(ctx, r.cluster)
	if err != nil {
		return nil, err
	}
	cps := controlPlanes(machines)
	got := make([]model.MachineID, 0, len(cps))
	for _, m := range cps {
		got = append(got, m.ID)
	}
	slices.Sort(got)
	want := slices.Clone(r.nodes)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return nil, refused("the cluster's control-plane nodes are no longer the ones this restore was " +
			"confirmed for")
	}
	return cps, nil
}

func (r restoreRun) record() (*restoreRecord, error) {
	if r.d.Restores == nil {
		return nil, ErrNoSnapshotStore
	}
	rec, err := r.d.Restores.load(r.cluster)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errors.New("upgrade: the record of this restore is gone, so nothing further is done. " +
			"Start the restore again")
	}
	return rec, nil
}

func (r restoreRun) check(ctx context.Context, job *model.Job) error {
	plan, looks, err := r.d.planRestore(ctx, r.cluster, r.sha, r.target)
	if err != nil {
		return fmt.Errorf("%w. Nothing has been changed", err)
	}
	if plan.Params()[restoreParamNodes] != job.Params[restoreParamNodes] ||
		plan.Params()[restoreParamVolumes] != job.Params[restoreParamVolumes] ||
		plan.Params()[restoreParamAck] != job.Params[restoreParamAck] {
		return refused("the control-plane nodes or their volumes are no longer what was confirmed. " +
			"Nothing has been changed")
	}

	rec, err := r.d.Restores.load(r.cluster)
	if err != nil {
		return err
	}
	if rec == nil {
		rec = &restoreRecord{}
	}
	if rec.Job != job.ID {
		rec.Job = job.ID
		rec.Nodes = map[model.MachineID]*restoreNode{}
		for id, l := range looks {
			rec.Nodes[id] = &restoreNode{Labels: l.labels, BootBefore: l.boot}
		}
	}
	rec.Snapshot = r.sha
	if err := r.d.Restores.save(r.cluster, rec); err != nil {
		return fmt.Errorf("upgrade: the restore could not be written down, so it was not started: %w", err)
	}
	job.Steps[job.Current].Detail = fmt.Sprintf("snapshot %.12s checked; %d control-plane node(s) answer",
		r.sha, len(looks))
	return nil
}

func (r restoreRun) wipe(ctx context.Context, job *model.Job) error {
	if r.d.DryRun {
		return ErrRestoreDryRun
	}
	if err := r.d.clusterUnlocked(ctx, r.cluster); err != nil {
		return fmt.Errorf("upgrade: no node was wiped by this step: %w", err)
	}
	cps, err := r.machines(ctx)
	if err != nil {
		return err
	}
	rec, err := r.record()
	if err != nil {
		return err
	}
	// Read through once more: no node is wiped without a snapshot to put back.
	f, _, err := r.d.Restores.open(r.cluster, r.sha)
	if err != nil {
		return fmt.Errorf("%w. No node was wiped by this step", err)
	}
	_ = f.Close()

	// Everything is read before anything is sent.
	var send []model.Machine
	for _, m := range cps {
		n := rec.Nodes[m.ID]
		if n == nil {
			return fmt.Errorf("upgrade: the record says nothing about %s; nothing was wiped", nameOf(m))
		}
		if n.ResetSent {
			// This job has told it already. It may still be going down, and
			// the wait below finds out.
			continue
		}
		l, err := r.d.look(ctx, m.ID)
		if err != nil {
			return fmt.Errorf("upgrade: %s did not answer, so no node was wiped by this step: %w",
				nameOf(m), err)
		}
		if !l.hasData {
			continue
		}
		if rec.RecoverySentAt != nil {
			return fmt.Errorf("upgrade: a recovery was already sent to this cluster and %s has etcd "+
				"data, so it is not wiped again. Check the etcd members; if the cluster is healthy, "+
				"settle the previous restore", nameOf(m))
		}
		if m.Locked {
			return fmt.Errorf("upgrade: %s is locked; no node was wiped by this step", nameOf(m))
		}
		if !slices.Equal(l.labels, n.Labels) {
			return fmt.Errorf("upgrade: the volumes of %s have changed since the confirmation; no node "+
				"was wiped by this step", nameOf(m))
		}
		n.BootBefore = l.boot
		send = append(send, m)
	}
	if len(send) == 0 {
		job.Steps[job.Current].Detail = "no node had etcd data left to wipe"
		return nil
	}

	if job.Params[restoreParamInstance] != r.d.Restores.instance {
		return errors.New("upgrade: holzkube-manager restarted since this restore was confirmed, and " +
			"nothing had been wiped. Nothing is wiped on an old confirmation: start the restore again")
	}
	kept, err := r.keepCurrentEtcd(ctx, job, cps)
	if err != nil {
		return fmt.Errorf("upgrade: no node was wiped: %w", err)
	}

	for _, m := range send {
		rec.Nodes[m.ID].ResetSent = true
	}
	if err := r.d.Restores.save(r.cluster, rec); err != nil {
		return fmt.Errorf("upgrade: the wipe could not be written down, so no node was wiped: %w", err)
	}

	// All at once, so that no wiped node finds a quorum to join again.
	errs := make([]error, len(send))
	var wg sync.WaitGroup
	for i, m := range send {
		labels := rec.Nodes[m.ID].Labels
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = r.d.restoreRead(ctx, m.ID, func(ctx context.Context, cc *talos.ClusterClient) error {
				ctx, cancel, err := talos.WithClassDeadline(ctx, talos.MethodReset)
				if err != nil {
					return err
				}
				defer cancel()
				return cc.ResetEtcdVolumes(ctx, labels)
			})
		}()
	}
	wg.Wait()

	var wiped, failed []string
	for i, m := range send {
		if errs[i] != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", nameOf(m), errs[i]))
			continue
		}
		wiped = append(wiped, nameOf(m))
	}
	if len(failed) > 0 {
		return fmt.Errorf("upgrade: the wipe was not accepted by %s. Told to wipe: %s. etcd has NOT "+
			"been restored. Next: make sure every control-plane node answers and start the restore "+
			"again; a node whose etcd data is already gone is not wiped again",
			strings.Join(failed, ", "), listOrNone(wiped))
	}
	job.Steps[job.Current].Detail = "told to wipe etcd and reboot: " + strings.Join(wiped, ", ") + ". " + kept
	return nil
}

// keepCurrentEtcd takes a copy of the etcd of now before it is wiped, from a
// node that answers, and says what it did. When none answers there is nothing
// to copy; when one answers and no copy can be had, nothing is wiped.
func (r restoreRun) keepCurrentEtcd(ctx context.Context, job *model.Job, cps []model.Machine) (string, error) {
	ordered := slices.Clone(cps)
	slices.SortStableFunc(ordered, func(a, b model.Machine) int {
		switch {
		case a.ID == r.target:
			return -1
		case b.ID == r.target:
			return 1
		}
		return 0
	})
	var answering []model.Machine
	for _, m := range ordered {
		if l, err := r.d.look(ctx, m.ID); err == nil && l.hasData && r.d.probeStatus(ctx, m.ID) == nil {
			answering = append(answering, m)
		}
	}
	if len(answering) == 0 {
		if job.Params[restoreParamSafety] == "yes" {
			return "", errors.New("etcd answered when this was confirmed and does not now, so no copy " +
				"of it can be kept. Start the restore again")
		}
		return "No etcd answered, so there was none to keep a copy of", nil
	}
	if r.d.Snapshots == nil {
		return "", ErrNoSnapshotStore
	}

	var last error
	for _, m := range answering {
		if last = r.snapshotFrom(ctx, m.ID); last == nil {
			return "A copy of the etcd from before is kept with the cluster's snapshots", nil
		}
	}
	return "", fmt.Errorf("etcd answers, and no copy of it could be taken: %w. A cluster that may be "+
		"healthy is not wiped without one", last)
}

func (r restoreRun) snapshotFrom(ctx context.Context, id model.MachineID) error {
	ctx, cancel := context.WithTimeout(ctx, SafetySnapshotTimeout)
	defer cancel()
	cc, err := r.d.connectVerified(ctx, id)
	if err != nil {
		return err
	}
	defer cc.Close() //nolint:errcheck // the snapshot's verdict is its own
	_, err = r.d.Snapshots.writeKind(r.cluster, SnapshotKindRestore, keepRestoreSnapshots, 0,
		func(w io.Writer) (int64, error) {
			stream, err := cc.EtcdSnapshot(ctx)
			if err != nil {
				return 0, err
			}
			defer stream.Close() //nolint:errcheck // the copy's verdict is its own
			// Checked as an upload is: a copy that cannot be restored is none.
			snap, err := checkSnapshot(stream, w, false)
			return snap.Bytes, err
		})
	return err
}

func listOrNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func (r restoreRun) budget() time.Duration {
	if r.d.RestoreBudget > 0 {
		return r.d.RestoreBudget
	}
	return RestoreBudget
}

// poll asks until done says so or the budget is spent; it answers done's last
// account of what is missing.
func (r restoreRun) poll(ctx context.Context, done func() (missing []string)) ([]string, error) {
	budget, pace := r.budget(), r.d.RestorePoll
	if pace <= 0 {
		pace = RestorePoll
	}
	deadline := time.Now().Add(budget)
	for {
		missing := done()
		if len(missing) == 0 {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return missing, err
		}
		if time.Now().After(deadline) {
			return missing, nil
		}
		if err := r.d.sleep(ctx, pace); err != nil {
			return missing, err
		}
	}
}

// notEmpty says which nodes are not yet back with an empty etcd.
func (r restoreRun) notEmpty(ctx context.Context, cps []model.Machine, rec *restoreRecord) []string {
	var missing []string
	for _, m := range cps {
		l, err := r.d.look(ctx, m.ID)
		n := rec.Nodes[m.ID]
		switch {
		case err != nil:
			missing = append(missing, nameOf(m)+" does not answer")
		case n != nil && n.ResetSent && !l.boot.After(n.BootBefore.Add(rebootMargin)):
			missing = append(missing, nameOf(m)+" has not rebooted")
		case l.hasData:
			missing = append(missing, nameOf(m)+" still has etcd data")
		}
	}
	return missing
}

func (r restoreRun) waitEmpty(ctx context.Context, job *model.Job) error {
	cps, err := r.machines(ctx)
	if err != nil {
		return err
	}
	rec, err := r.record()
	if err != nil {
		return err
	}
	missing, err := r.poll(ctx, func() []string { return r.notEmpty(ctx, cps, rec) })
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("upgrade: the nodes did not all come back with empty etcd: %s. No snapshot "+
			"was sent and etcd has NOT been restored; the cluster's control plane may be down until it "+
			"is. Next: look at the console of the named node(s). Once every control-plane node answers, "+
			"start the restore again with the same snapshot; only nodes that still have etcd data are "+
			"wiped", strings.Join(missing, "; "))
	}
	job.Steps[job.Current].Detail = "every control-plane node is back with empty etcd"
	return nil
}

// recovered answers, after an interruption, whether the recovery took effect.
func (r restoreRun) recovered(ctx context.Context, job *model.Job) (bool, error) {
	rec, err := r.record()
	if err != nil {
		return false, err
	}
	if rec.RecoverySentAt == nil || rec.RecoveryJob != job.ID {
		return false, nil
	}
	l, err := r.d.look(ctx, r.target)
	if err == nil && l.hasData {
		return true, nil
	}
	return false, errors.New("a recovery had been sent and the node does not show etcd data, so it " +
		"may still be restoring. No node will be wiped. Check the node's etcd members and logs; if " +
		"nothing was restored, close this job and start the restore again: it wipes nothing and only " +
		"sends the snapshot")
}

// retryWhileStarting repeats a call a node refused because it is not ready for
// it yet: nothing was accepted, so asking again is safe.
func (r restoreRun) retryWhileStarting(ctx context.Context, call func() error) error {
	var last error
	_, err := r.poll(ctx, func() []string {
		last = call()
		if status.Code(last) == codes.FailedPrecondition {
			return []string{last.Error()}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return last
}

// rebootOthers says what a node that has not joined the restored one needs.
func rebootOthers(cps []model.Machine, target model.MachineID) string {
	var names []string
	for _, m := range cps {
		if m.ID != target {
			names = append(names, nameOf(m))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "If the restored node has etcd data and the others have not joined it, reboot each of them " +
		"(talosctl -n <node> reboot): " + strings.Join(names, ", ") + ". "
}

const afterRecoveryAdvice = "No node will be wiped while this stands. Next: check the etcd members and " +
	"the etcd log of the node (talosctl -n <node> logs etcd). If it has no etcd data, start the restore " +
	"again: it wipes nothing and only sends the snapshot. If the cluster turns out healthy, settle the " +
	"restore. To wipe and start over, settle it and start the restore again"

func (r restoreRun) recover(ctx context.Context, job *model.Job) error {
	if r.d.DryRun {
		return ErrRestoreDryRun
	}
	if err := r.d.clusterUnlocked(ctx, r.cluster); err != nil {
		return fmt.Errorf("upgrade: no snapshot was sent: %w", err)
	}
	cps, err := r.machines(ctx)
	if err != nil {
		return err
	}
	rec, err := r.record()
	if err != nil {
		return err
	}
	if rec.RecoverySentAt != nil && rec.RecoveryTarget != r.target {
		return errors.New("upgrade: a recovery was already sent to another node, so none is sent to " +
			"this one: two restored nodes are two clusters")
	}
	if rec.RecoverySentAt != nil && rec.RecoveryJob == job.ID {
		return fmt.Errorf("upgrade: this job has sent its recovery already and does not send a second "+
			"one. %s", afterRecoveryAdvice)
	}

	// Every node, again, immediately before: a node that found the old cluster
	// and joined it has its data back.
	if missing := r.notEmpty(ctx, cps, rec); len(missing) > 0 {
		return fmt.Errorf("upgrade: no snapshot was sent: %s. Start the restore again once every "+
			"control-plane node answers", strings.Join(missing, "; "))
	}

	// An earlier recovery may still be running in the background, and a second
	// upload would truncate the file it reads. It is over when the node has
	// rebooted since, or has had as long as a recovery is given.
	if at := rec.RecoverySentAt; at != nil && r.d.now().Sub(*at) < r.budget() {
		if l, err := r.d.look(ctx, r.target); err != nil || !l.boot.After(rec.RecoveryBoot.Add(rebootMargin)) {
			return fmt.Errorf("upgrade: a recovery was sent to this node at %s and may still be running, "+
				"so no snapshot was sent. Reboot the node or wait, then start the restore again",
				at.UTC().Format(time.RFC3339))
		}
	}

	cc, err := r.d.connectVerified(ctx, r.target)
	if err != nil {
		return fmt.Errorf("upgrade: the node to restore onto did not answer; no snapshot was sent: %w", err)
	}
	defer cc.Close() //nolint:errcheck // the recovery's verdict is its own

	var size int64
	var hashed bool
	err = r.retryWhileStarting(ctx, func() error {
		f, snap, err := r.d.Restores.open(r.cluster, r.sha)
		if err != nil {
			return err
		}
		defer f.Close() //nolint:errcheck // read only
		size, hashed = snap.Bytes, snap.Hashed
		return cc.EtcdRecover(ctx, f)
	})
	if err != nil {
		return fmt.Errorf("upgrade: the snapshot could not be uploaded, and etcd was not started from "+
			"it: %w. The nodes are wiped. Next: start the restore again; it wipes nothing and only sends "+
			"the snapshot", err)
	}

	// Written before the call it describes: from here on nothing is wiped.
	before, err := r.d.look(ctx, r.target)
	if err != nil {
		return fmt.Errorf("upgrade: the node stopped answering, so the recovery was not asked for: %w", err)
	}
	rec.RecoveryBoot = before.boot
	now := r.d.now().UTC()
	rec.RecoverySentAt, rec.RecoveryJob, rec.RecoveryTarget = &now, job.ID, r.target
	if err := r.d.Restores.save(r.cluster, rec); err != nil {
		return fmt.Errorf("upgrade: the recovery could not be written down, so it was not asked for: %w", err)
	}

	err = r.retryWhileStarting(ctx, func() error {
		bootCtx, cancel, err := talos.WithClassDeadline(ctx, talos.MethodBootstrap)
		if err != nil {
			return err
		}
		defer cancel()
		return cc.BootstrapFromSnapshot(bootCtx, !hashed)
	})
	if err != nil {
		return fmt.Errorf("upgrade: the snapshot was uploaded and the node did not confirm that it "+
			"started etcd from it: %w. %s", err, afterRecoveryAdvice)
	}
	job.Steps[job.Current].Detail = fmt.Sprintf("%d bytes uploaded and the recovery accepted; the node "+
		"restores in the background", size)
	return nil
}

// unhealthy says what is missing for the recovered cluster to count as whole.
func (r restoreRun) unhealthy(ctx context.Context, cps []model.Machine) []string {
	var list MemberList
	var alarms []talos.EtcdAlarm
	err := r.d.restoreRead(ctx, r.target, func(ctx context.Context, cc *talos.ClusterClient) error {
		var err error
		if list, err = Members(ctx, cc, cps); err != nil {
			return err
		}
		alarms, err = cc.EtcdAlarmList(ctx)
		return err
	})
	if err != nil {
		return []string{"etcd on the restored node does not answer: " + err.Error()}
	}

	var missing []string
	for _, m := range cps {
		i := slices.IndexFunc(list.Members, func(e Member) bool { return e.Machine == m.ID })
		switch {
		case i < 0:
			missing = append(missing, nameOf(m)+" has not joined")
		case !list.Members[i].Voting:
			missing = append(missing, nameOf(m)+" is still a learner")
		case r.d.probeStatus(ctx, m.ID) != nil:
			missing = append(missing, nameOf(m)+"'s etcd does not answer")
		}
	}
	if len(list.Members) != len(cps) {
		missing = append(missing, fmt.Sprintf("etcd lists %d members for %d control-plane nodes",
			len(list.Members), len(cps)))
	}
	for _, a := range alarms {
		missing = append(missing, "etcd alarm "+a.Type)
	}
	return missing
}

func (r restoreRun) waitHealthy(ctx context.Context, job *model.Job) error {
	cps, err := r.machines(ctx)
	if err != nil {
		return err
	}
	missing, err := r.poll(ctx, func() []string { return r.unhealthy(ctx, cps) })
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("upgrade: the recovery was sent, and the cluster is not healthy after it: %s. "+
			"%s%s", strings.Join(missing, "; "), rebootOthers(cps, r.target), afterRecoveryAdvice)
	}
	if err := r.d.Restores.clean(r.cluster); err != nil {
		return fmt.Errorf("upgrade: the cluster is restored and healthy, but the record could not be "+
			"cleared; settle the restore by hand: %w", err)
	}
	job.Steps[job.Current].Detail = fmt.Sprintf("restored: %d control-plane node(s) are voting members",
		len(cps))
	return nil
}

// StageRestoreSnapshot checks an uploaded snapshot and keeps it.
func (s *Service) StageRestoreSnapshot(
	ctx context.Context, cluster model.ClusterID, r io.Reader, allowUnhashed, allowOther bool,
) (StagedSnapshot, error) {
	if s.deps.DryRun {
		return StagedSnapshot{}, ErrRestoreDryRun
	}
	if s.deps.Restores == nil {
		return StagedSnapshot{}, ErrNoSnapshotStore
	}
	machines, err := s.deps.Machines(ctx, cluster)
	if err != nil {
		return StagedSnapshot{}, err
	}
	if len(machines) == 0 {
		return StagedSnapshot{}, refused("this cluster has no machines in the inventory")
	}
	ca, err := s.deps.clusterCA(ctx, cluster)
	if err != nil {
		return StagedSnapshot{}, err
	}
	return s.deps.Restores.stage(cluster, r, allowUnhashed, ca, allowOther)
}

// PlanRestore says what an automated restore would do, or why it would not.
func (s *Service) PlanRestore(
	ctx context.Context, cluster model.ClusterID, sha string, target model.MachineID,
) (RestorePlan, error) {
	plan, _, err := s.deps.planRestore(ctx, cluster, sha, target)
	return plan, err
}

// SettleRestore forgets that a recovery was sent. It is the administrator's
// statement that they have looked at the cluster, and it allows a later
// restore to wipe again.
func (s *Service) SettleRestore(cluster model.ClusterID) error {
	if s.deps.DryRun {
		return ErrRestoreDryRun
	}
	if s.deps.Restores == nil {
		return ErrNoSnapshotStore
	}
	return s.deps.Restores.forget(cluster)
}

// ForgetRestoreData removes everything kept for restoring a cluster that has
// been forgotten: it is that cluster's secrets.
func (s *Service) ForgetRestoreData(cluster model.ClusterID) error {
	if s.deps.Restores != nil {
		if err := s.deps.Restores.clean(cluster); err != nil {
			return err
		}
	}
	if s.deps.Snapshots != nil {
		return s.deps.Snapshots.removeKind(cluster, SnapshotKindRestore)
	}
	return nil
}
