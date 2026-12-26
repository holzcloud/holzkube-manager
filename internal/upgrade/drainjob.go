// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// Cordon, drain and uncordon around the restart of a Talos upgrade.
//
// From Talos 1.13 on the upgrade call only writes the new system and this
// product restarts the node, so this product drains it first, as talosctl
// does, with the drain a removal runs: the eviction API, every budget
// honoured, waited for. A Talos 1.12 node drains and restarts by itself and is
// left to do so.
//
// Three steps around the restart:
//
//   - "note whether <id> is schedulable" only reads, and records in the job's
//     parameters that the cordon which follows is this run's own. It is a step
//     of its own so that the record is saved before the node is cordoned: a
//     daemon that stops at any point afterwards still knows whose cordon it
//     finds. A node that was cordoned already leaves no record and stays
//     cordoned.
//   - "drain <id>" cordons and drains. A drain that does not finish ends the
//     run without a restart and gives the run's own cordon back.
//   - "uncordon <id>", after the restart, waits for Kubernetes to report the
//     node Ready and gives the run's own cordon back. A node that was not
//     Ready before is not waited for.
//
// The cordon is given back when the run stops before the restart was asked
// for. It stays when the node was restarted and did not come back, and when
// the operator cancels the run or the daemon stops.
//
// Every step is safe to repeat, so every one resumes after an interruption.
//
// A cluster without a Kubernetes authority in its configuration is restarted
// without a drain, and the steps say so; a Kubernetes that does not answer
// stops the run before the restart. A single-node cluster is drained like any
// other: its pods have nowhere to go and wait for the node to return.

// cordonParam is the job parameter that holds the Kubernetes name of a node
// this run cordons itself. Without it, a cordon is somebody else's.
func cordonParam(id model.MachineID) string { return "cordon_" + string(id) }

// unreadyParam marks a node that was not Ready when this run cordoned it. It
// is uncordoned without waiting for Ready, which it may never have been.
func unreadyParam(id model.MachineID) string { return "unready_" + string(id) }

func installStepName(id model.MachineID, to Version) string {
	return "upgrade " + string(id) + " to " + to.String()
}

// stillOld is what is true of a node that has the new system on disk and was
// not restarted.
const stillOld = "The new version is installed and the node was not restarted: its next boot runs it"

// restartIsOurs reports whether this run is going to restart the node itself,
// which is when it has to drain it. why says why not. It is the decision the
// restart step takes, asked before the drain.
func restartIsOurs(
	ctx context.Context,
	d Deps,
	job *model.Job,
	me model.Machine,
	to Version,
) (ours bool, why string, err error) {
	var installed string
	for _, s := range job.Steps {
		if s.Name == installStepName(me.ID, to) {
			installed = s.Detail
		}
	}
	current, err := waitForTalosVersion(ctx, d, me.ID)
	if err != nil {
		return false, "", fmt.Errorf("upgrade: could not read which Talos %s runs, so it was not "+
			"drained: %w", nameOf(me), err)
	}
	switch {
	case sameRelease(current, to):
		return false, nameOf(me) + " already runs the new version; there is no restart to drain for", nil
	case strings.HasSuffix(installed, noticeSelfReboot):
		return false, "this Talos drains and restarts " + nameOf(me) + " by itself", nil
	case me.Locked:
		return false, SkipReason(me), nil
	case !strings.HasSuffix(installed, noticeInstalled):
		return false, "nothing was installed on " + nameOf(me) + " by this run, so there is no restart to drain for", nil
	}
	return true, "", nil
}

// drainTarget finds the machine's Kubernetes node. skip is a visible reason
// there is nothing to do: no Kubernetes authority, or no node.
func (d Deps) drainTarget(
	ctx context.Context,
	cluster model.ClusterID,
	me model.Machine,
) (client *kube.Client, node kube.Node, skip string, err error) {
	if d.Kube == nil {
		return nil, node, "", fmt.Errorf("upgrade: this build was wired without a Kubernetes client, so "+
			"%s cannot be drained", nameOf(me))
	}
	client, err = d.Kube(ctx, cluster)
	if errors.Is(err, kube.ErrNoKubernetesAuthority) {
		return nil, node, "this cluster has no Kubernetes access configured, so " + nameOf(me) +
			" is not cordoned or drained; its pods stop with the restart", nil
	}
	if err == nil {
		node, err = client.FindNodeFor(ctx, me.Hostname, me.Addr)
	}
	if errors.Is(err, kube.ErrNoNodeFor) {
		return nil, node, "Kubernetes has no node for " + nameOf(me) + ", so there is nothing to drain", nil
	}
	if err != nil {
		return nil, node, "", fmt.Errorf("upgrade: Kubernetes did not answer, so %s cannot be drained: %w",
			nameOf(me), err)
	}
	return client, node, "", nil
}

// stepMachine is the machine a step is about, read now.
func stepMachine(ctx context.Context, d Deps, cluster model.ClusterID, id model.MachineID) (model.Machine, error) {
	machines, err := d.Machines(ctx, cluster)
	if err != nil {
		return model.Machine{}, err
	}
	me, ok := machineByID(machines, id)
	if !ok {
		return model.Machine{}, fmt.Errorf("upgrade: %s is no longer in the inventory", id)
	}
	return me, nil
}

// notDone is the Happened of a step that reads, or is safe to repeat.
func notDone(context.Context, *model.Job) (bool, error) { return false, nil }

func noteCordonStep(d Deps, cluster model.ClusterID, id model.MachineID, to Version) jobs.Step {
	return jobs.Step{
		Name: "note whether " + string(id) + " is schedulable",
		Do: func(ctx context.Context, job *model.Job) error {
			me, err := stepMachine(ctx, d, cluster, id)
			if err != nil {
				return err
			}
			detail := &job.Steps[job.Current].Detail
			delete(job.Params, cordonParam(id))
			delete(job.Params, unreadyParam(id))

			ours, why, err := restartIsOurs(ctx, d, job, me, to)
			if err != nil {
				return fmt.Errorf("%w. %s", err, stillOld)
			}
			if !ours {
				*detail = why
				return nil
			}
			// Before anything: the restart would be refused only after every
			// pod had been asked to move.
			if d.DryRun {
				return kube.ErrDryRun
			}
			_, node, skip, err := d.drainTarget(ctx, cluster, me)
			switch {
			case err != nil:
				return fmt.Errorf("%w. %s", err, stillOld)
			case skip != "":
				*detail = skip
			case node.Unschedulable:
				*detail = node.Name + " is cordoned already; it stays cordoned after the upgrade"
			default:
				job.Params[cordonParam(id)] = node.Name
				if node.Ready != string(corev1.ConditionTrue) {
					job.Params[unreadyParam(id)] = "true"
				}
				*detail = node.Name + " is schedulable; this run cordons it and uncordons it once it is back"
			}
			return nil
		},
		Happened: notDone,
	}
}

func drainNodeStep(d Deps, cluster model.ClusterID, id model.MachineID, to Version) jobs.Step {
	return jobs.Step{
		Name: "drain " + string(id),
		Do: func(ctx context.Context, job *model.Job) error {
			me, err := stepMachine(ctx, d, cluster, id)
			if err != nil {
				return err
			}
			detail := &job.Steps[job.Current].Detail

			// An interruption -- the daemon stopping, or a cancel -- gives
			// nothing back: a restart of the daemon carries on from here.
			fail := func(err error) error {
				if ctx.Err() != nil {
					return err
				}
				return withCordonNote(fmt.Errorf("%w. %s", err, stillOld), d.releaseCordon(ctx, job, id))
			}

			ours, why, err := restartIsOurs(ctx, d, job, me, to)
			if err != nil {
				return fail(err)
			}
			if !ours {
				*detail = why
				return nil
			}
			if d.DryRun {
				return kube.ErrDryRun
			}
			client, node, skip, err := d.drainTarget(ctx, cluster, me)
			if err != nil {
				return fail(err)
			}
			if skip != "" {
				if job.Params[cordonParam(id)] != "" {
					return fail(fmt.Errorf("upgrade: %s", skip))
				}
				*detail = skip
				return nil
			}
			if err := client.Cordon(ctx, node.Name, true); err != nil {
				return fail(fmt.Errorf("upgrade: %s could not be cordoned: %w", nameOf(me), err))
			}

			opts := d.drainOptions()
			// A kubelet that reports nothing cannot finish shutting a pod
			// down, so there is nothing to wait for.
			if node.Ready != string(corev1.ConditionTrue) {
				opts.WaitGone = 0
			}
			result, err := client.Drain(ctx, node.Name, opts)
			*detail = result.Summary()
			if err != nil {
				return fail(fmt.Errorf("upgrade: the pods on %s could not all be moved off it (%s): %w",
					nameOf(me), result.Summary(), err))
			}
			return nil
		},
		// Cordoning and draining again moves what is left and nothing else.
		Happened: notDone,
	}
}

// readyBudget is how long the uncordon waits for the node to be Ready.
func (d Deps) readyBudget() time.Duration {
	if d.ReadyBudget > 0 {
		return d.ReadyBudget
	}
	return ReappearBudget
}

func uncordonNodeStep(d Deps, cluster model.ClusterID, id model.MachineID) jobs.Step {
	return jobs.Step{
		Name: "uncordon " + string(id),
		Do: func(ctx context.Context, job *model.Job) error {
			detail := &job.Steps[job.Current].Detail
			name := job.Params[cordonParam(id)]
			if name == "" {
				*detail = "this run cordoned nothing here, so there is nothing to give back"
				return nil
			}
			if d.Kube == nil {
				return fmt.Errorf("upgrade: this build was wired without a Kubernetes client. %s",
					stillCordoned(name))
			}

			// A node that has just booted takes a while to be Ready, and on a
			// cluster of one the API server comes back with it.
			deadline := time.Now().Add(d.readyBudget())
			for {
				passCtx, cancel := context.WithDeadline(ctx, deadline)
				client, err := d.Kube(passCtx, cluster)
				var node kube.Node
				if err == nil {
					node, err = client.FindNodeFor(passCtx, name, "")
				}
				unready := job.Params[unreadyParam(id)] == "true"
				if err == nil && (unready || node.Ready == string(corev1.ConditionTrue)) {
					err = client.Cordon(passCtx, name, false)
					if err == nil {
						cancel()
						delete(job.Params, cordonParam(id))
						*detail = name + " is Ready and uncordoned"
						if unready && node.Ready != string(corev1.ConditionTrue) {
							*detail = name + " is uncordoned; it was not Ready before the upgrade and is not now"
						}
						return nil
					}
				}
				cancel()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !time.Now().Before(deadline) {
					why := "Kubernetes reports it Ready=" + node.Ready
					if err != nil {
						why = err.Error()
					}
					return fmt.Errorf("upgrade: %s was restarted and could not be uncordoned within %s (%s). %s",
						name, d.readyBudget(), why, stillCordoned(name))
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(pollInterval):
				}
			}
		},
		Happened: notDone,
	}
}

// stillCordoned names a cordon that stays, and how to take it back.
func stillCordoned(node string) string {
	return "It is left cordoned by this run; `kubectl uncordon " + node + "` gives it back once the node is well."
}

// cordonKept is stillCordoned for a failure after which the cordon stays, or
// nothing when this run made none.
func cordonKept(job *model.Job, id model.MachineID) string {
	if name := job.Params[cordonParam(id)]; name != "" {
		return stillCordoned(name)
	}
	return ""
}

// releaseCordon gives back the cordon of a run that stops before the restart,
// and says what became of it: nothing when this run made none.
func (d Deps) releaseCordon(ctx context.Context, job *model.Job, id model.MachineID) string {
	name := job.Params[cordonParam(id)]
	if name == "" {
		return ""
	}
	notGiven := func(cause error) string {
		return fmt.Sprintf("It may still be cordoned by this run: it could not be uncordoned (%v); "+
			"run `kubectl uncordon %s`.", cause, name)
	}
	if d.Kube == nil {
		return notGiven(errNoKubeClient)
	}
	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackBudget)
	defer cancel()
	client, err := d.Kube(rollback, job.Cluster)
	if err == nil {
		err = client.Cordon(rollback, name, false)
	}
	if err != nil {
		return notGiven(err)
	}
	delete(job.Params, cordonParam(id))
	return "This run had cordoned it and has uncordoned it again."
}
