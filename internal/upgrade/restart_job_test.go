// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/kubesim"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// Installing a Talos upgrade and restarting into it are two calls from 1.13 on,
// and one on 1.12. The simulator changes the reported version only on a boot
// that follows an install, as a node does.
//
// Sequential, like the gate's tests: FastPolling changes a package variable.

const restartStepPrefix = "restart "

// TestAnUpgradeRestartsTheNodeOnce: without the reboot the node keeps running
// the old system and the job can only time out.
func TestAnUpgradeRestartsTheNodeOnce(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	e := r.newEngine()
	upgrade.FastPolling(t)

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	sim := r.sim("w-1")
	if n := sim.Calls("Reboot"); n != 1 {
		t.Errorf("Reboot was called %d times, want once", n)
	}
	if got := sim.Node().Version; strings.TrimPrefix(got, "v") != strings.TrimPrefix(gateTarget, "v") {
		t.Errorf("w-1 runs %s after the upgrade, want %s", got, gateTarget)
	}
}

// TestARefusedInstallerRestartsNothing: a non-zero exit code ends the run
// before the restart.
func TestARefusedInstallerRestartsNothing(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	e := r.newEngine()
	upgrade.FastPolling(t)
	r.sim("w-1").SetUpgradeRefused(true)

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobFailed)

	if n := r.sim("w-1").Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times after an installer that refused", n)
	}
}

// TestATalos112NodeIsUpgradedByTheLegacyCall: 1.12 has neither
// LifecycleService nor ImageService, and its upgrade restarts the node itself.
func TestATalos112NodeIsUpgradedByTheLegacyCall(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	e := r.newEngine()
	upgrade.FastPolling(t)
	sim := r.sim("w-1")
	sim.SetVersion("v1.12.6")

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if n := sim.Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times on a node whose upgrade restarts it by itself", n)
	}
	if n := sim.Node().Reboots; n != 1 {
		t.Errorf("w-1 booted %d times, want once", n)
	}
}

// talosStepNames are one node's steps of a Talos upgrade to gateTarget.
func talosStepNames(id model.MachineID) []string {
	return []string{
		gateStepPrefix + string(id),
		upgradeStepPrefix + string(id) + " to " + gateTarget,
		"note whether " + string(id) + " is schedulable",
		"drain " + string(id),
		restartStepPrefix + string(id) + " into " + gateTarget,
		"uncordon " + string(id),
	}
}

func allVerifiable(names []string) map[string]bool {
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out
}

// stageRestart installs the target on w-1 as the install step does, and writes
// the record of a daemon that stopped inside the restart step.
func (r *removalRig) stageRestart(t *testing.T) (model.JobID, string) {
	t.Helper()
	m := r.machine("w-1")
	installer := "ghcr.io/siderolabs/installer:" + gateTarget

	cc, err := r.deps.Connect(t.Context(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close() //nolint:errcheck // staging
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := cc.ImagePull(ctx, installer); err != nil {
		t.Fatal(err)
	}
	stream, err := cc.Upgrade(ctx, installer)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Drain(func(talos.UpgradeProgress) {}); err != nil {
		t.Fatal(err)
	}
	_ = stream.Close()

	req := upgrade.Request{
		To: gateTarget, Machines: []model.MachineID{m.ID},
		Installers: map[model.MachineID]string{m.ID: installer},
	}
	names := talosStepNames(m.ID)
	restart := names[4]
	id := r.stageUpgradeAt(t, upgrade.JobKindTalosUpgrade, req, names, allVerifiable(names), 4)

	j, err := r.st.Jobs().Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	j.Steps[1].Detail = upgrade.NoticeInstalled
	j.Steps[1].FinishedAt = time.Now()
	if _, err := r.st.Jobs().Put(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	return id, restart
}

// TestAResumedUpgradeRestartsWhatWasInstalled: the daemon stopped between the
// install and the restart. The node is restarted, and not installed again.
func TestAResumedUpgradeRestartsWhatWasInstalled(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	upgrade.FastPolling(t)
	id, _ := r.stageRestart(t)
	r.resume(t)
	r.await(r.engine, id, model.JobSucceeded)

	sim := r.sim("w-1")
	if n := sim.Calls("Reboot"); n != 1 {
		t.Errorf("Reboot was called %d times, want once", n)
	}
	if n := sim.Calls("Upgrade"); n != 1 {
		t.Errorf("Upgrade was called %d times, want only the staged one", n)
	}
}

// TestAResumedUpgradeDoesNotRestartANodeThatAlreadyDid: the node has booted
// since the install and runs the old version, so the new system did not come
// up. Another restart would change nothing.
func TestAResumedUpgradeDoesNotRestartANodeThatAlreadyDid(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	upgrade.FastPolling(t)
	id, restart := r.stageRestart(t)

	j, err := r.st.Jobs().Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	j.Steps[1].FinishedAt = time.Now().Add(-time.Hour)
	if _, err := r.st.Jobs().Put(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	r.resume(t)
	j = r.await(r.engine, id, model.JobFailed)

	if n := r.sim("w-1").Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times on a node that had restarted since the install", n)
	}
	if d := stepNamed(j, restart).Detail; !strings.Contains(d, "restarted since the install") {
		t.Errorf("the failure %q does not say the node had restarted", d)
	}
}

// TestTheWorkerGateStandsBeforeTheRestart: a budget that holds a pod by the
// time of the restart stops it, and the step says what state the node is in.
func TestTheWorkerGateStandsBeforeTheRestart(t *testing.T) {
	r := newRemovalRigWith(t, 1, 2, removalRigOptions{Pods: []kubesim.Pod{budgetedPod("w-1")}})
	r.deps.WorkerGateBudget = 200 * time.Millisecond
	upgrade.FastPolling(t)
	id, restart := r.stageRestart(t)
	r.resume(t)
	j := r.await(r.engine, id, model.JobFailed)

	if n := r.sim("w-1").Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times past a closed gate", n)
	}
	d := stepNamed(j, restart).Detail
	for _, want := range []string{"db-pdb", "not restarted: its next boot runs it"} {
		if !strings.Contains(d, want) {
			t.Errorf("the failure %q does not say %q", d, want)
		}
	}
}
