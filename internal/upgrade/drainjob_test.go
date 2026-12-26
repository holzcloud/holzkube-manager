// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/kubesim"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// The drain around the restart of a Talos upgrade, against talossim and
// kubesim. Sequential: FastPolling changes a package variable.

const nodePatch = "PATCH /api/v1/nodes/w-1"

func webPod() []kubesim.Pod { return []kubesim.Pod{replicaPod("web-1", "w-1")} }

// atReboot records what the cluster looked like when w-1 began to reboot.
func (r *removalRig) atReboot(t *testing.T) (cordoned *atomic.Bool, pods *atomic.Int32) {
	t.Helper()
	cordoned, pods = &atomic.Bool{}, &atomic.Int32{}
	pods.Store(-1)
	client := r.kubeClient(t)
	r.sim("w-1").OnReboot(func() {
		nodes, err := client.Nodes(context.Background())
		if err != nil {
			t.Errorf("Nodes at the reboot: %v", err)
			return
		}
		for _, n := range nodes {
			if n.Name == "w-1" {
				cordoned.Store(n.Unschedulable)
			}
		}
		pods.Store(int32(len(r.ksim.PodsOn("w-1"))))
	})
	return cordoned, pods
}

func TestAnUpgradeDrainsBeforeTheRebootAndUncordonsAfterIt(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{Pods: webPod()})
	e := r.newEngine()
	upgrade.FastPolling(t)
	cordoned, pods := r.atReboot(t)

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if !cordoned.Load() {
		t.Error("w-1 was not cordoned when it rebooted")
	}
	if n := pods.Load(); n != 0 {
		t.Errorf("%d pods were on w-1 when it rebooted, want none", n)
	}
	if nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 is still cordoned after the upgrade")
	}
}

func TestAnUpgradeLeavesAnOperatorsCordonInPlace(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{
		Pods:  webPod(),
		Nodes: []kubesim.Node{{Name: "w-1", Unschedulable: true}},
	})
	e := r.newEngine()
	upgrade.FastPolling(t)

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if !nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 was uncordoned although somebody else cordoned it")
	}
	if got := r.ksim.Evicted(); len(got) != 1 {
		t.Errorf("evicted %v, want the pod on the cordoned node drained all the same", got)
	}
}

// stageAt is the record of a daemon that stopped inside step at of a one-node
// upgrade of w-1, with the target installed and, when cordoned, the node
// cordoned by the run.
func (r *removalRig) stageAt(t *testing.T, at int, cordoned bool) (model.JobID, []string) {
	t.Helper()
	id, _ := r.stageRestart(t)
	j, err := r.st.Jobs().Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range j.Steps {
		s := &j.Steps[i]
		switch {
		case i < at:
			s.State = model.StepDone
		case i == at:
			s.State, s.StartedAt = model.StepRunning, time.Now().Add(-10*time.Second)
		default:
			s.State, s.StartedAt = model.StepPending, time.Time{}
		}
	}
	j.Current = at
	if cordoned {
		j.Params["cordon_"+string(r.machine("w-1").ID)] = "w-1"
		if err := r.ksim.SetUnschedulable("w-1", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.st.Jobs().Put(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	return id, talosStepNames(r.machine("w-1").ID)
}

const (
	atNote = iota + 2
	atDrain
	atRestart
	atUncordon
)

// TestAnUpgradeResumesAtEveryPointOfTheDrain: a daemon that stopped inside any
// of the steps around the restart carries on, restarts once and leaves the
// node schedulable.
func TestAnUpgradeResumesAtEveryPointOfTheDrain(t *testing.T) {
	upgrade.FastPolling(t)
	for _, tc := range []struct {
		name     string
		at       int
		cordoned bool
		rebooted bool
	}{
		{name: "before the cordon was noted", at: atNote},
		{name: "after the note, before the cordon", at: atDrain},
		{name: "after the cordon", at: atDrain, cordoned: true},
		{name: "after the drain, before the reboot", at: atRestart, cordoned: true},
		{name: "after the reboot", at: atRestart, cordoned: true, rebooted: true},
		{name: "before the uncordon", at: atUncordon, cordoned: true, rebooted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRemovalRigWith(t, 1, 1, removalRigOptions{Pods: webPod()})
			id, _ := r.stageAt(t, tc.at, tc.cordoned)
			if tc.at == atDrain && !tc.cordoned {
				j, err := r.st.Jobs().Get(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				j.Params["cordon_"+string(r.machine("w-1").ID)] = "w-1"
				if _, err := r.st.Jobs().Put(t.Context(), j); err != nil {
					t.Fatal(err)
				}
			}
			reboots := 1
			if tc.rebooted {
				rebootNode(t, r, "w-1")
				reboots = 0
			}
			before := r.sim("w-1").Calls("Reboot")
			r.resume(t)
			r.await(r.engine, id, model.JobSucceeded)

			if n := r.sim("w-1").Calls("Reboot") - before; n != reboots {
				t.Errorf("Reboot was called %d times after the resume, want %d", n, reboots)
			}
			if nodeNamed(t, r, "w-1").Unschedulable {
				t.Error("w-1 is still cordoned")
			}
		})
	}
}

// rebootNode reboots a simulated node from outside the job.
func rebootNode(t *testing.T, r *removalRig, host string) {
	t.Helper()
	cc, err := r.deps.Connect(t.Context(), r.machine(host).ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close() //nolint:errcheck // staging
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := cc.Reboot(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestADaemonStoppedInsideTheDrainStillKnowsItsCordon: a real interruption,
// not a staged record. The cordon the run made survives the restart and is
// given back at the end.
func TestADaemonStoppedInsideTheDrainStillKnowsItsCordon(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{Pods: webPod(), DrainBudget: 30 * time.Second})
	upgrade.FastPolling(t)
	id, _ := r.stageAt(t, atNote, false)
	if err := r.ksim.SetBudgetRefuses("default", "web-1", true); err != nil {
		t.Fatal(err)
	}
	r.resume(t)
	eviction := "POST /api/v1/namespaces/default/pods/web-1/eviction"
	deadline := time.Now().Add(20 * time.Second)
	for r.ksim.Calls(eviction) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the drain never asked for the pod a second time")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := r.engine.Close(); err != nil {
		t.Fatal(err)
	}
	if !nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("the shutdown gave the cordon back; a restart carries on with it")
	}
	if err := r.ksim.SetBudgetRefuses("default", "web-1", false); err != nil {
		t.Fatal(err)
	}
	r.resume(t)
	r.await(r.engine, id, model.JobSucceeded)
	if nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 is still cordoned: the run forgot that the cordon was its own")
	}
}

// TestAFailedDrainDoesNotRebootAndGivesTheCordonBack, and leaves a cordon it
// did not make.
func TestAFailedDrainDoesNotRebootAndGivesTheCordonBack(t *testing.T) {
	upgrade.FastPolling(t)
	for _, ours := range []bool{true, false} {
		name := "our cordon"
		if !ours {
			name = "an operator's cordon"
		}
		t.Run(name, func(t *testing.T) {
			r := newRemovalRigWith(t, 1, 1, removalRigOptions{
				Pods: []kubesim.Pod{budgetedPod("w-1")}, DrainBudget: 300 * time.Millisecond,
			})
			if !ours {
				if err := r.ksim.SetUnschedulable("w-1", true); err != nil {
					t.Fatal(err)
				}
			}
			id, names := r.stageAt(t, atNote, false)
			r.resume(t)
			j := r.await(r.engine, id, model.JobFailed)

			if n := r.sim("w-1").Calls("Reboot"); n != 0 {
				t.Errorf("Reboot was called %d times after a drain that failed", n)
			}
			if got := nodeNamed(t, r, "w-1").Unschedulable; got == ours {
				t.Errorf("unschedulable = %v after the failed drain", got)
			}
			d := stepNamed(j, names[atDrain]).Detail
			for _, want := range []string{"db-pdb", "not restarted: its next boot runs it"} {
				if !strings.Contains(d, want) {
					t.Errorf("the failure %q does not say %q", d, want)
				}
			}
			if said := strings.Contains(d, "has uncordoned it again"); said != ours {
				t.Errorf("the failure %q: claims a cordon given back = %v", d, said)
			}
		})
	}
}

// TestAGateThatRefusesTheRestartGivesTheCordonBack: the node is drained, and
// then another worker is found not Ready. It is not restarted, and goes back
// to work.
func TestAGateThatRefusesTheRestartGivesTheCordonBack(t *testing.T) {
	r := newRemovalRigWith(t, 1, 2, removalRigOptions{
		Nodes: []kubesim.Node{{Name: "w-2", Ready: corev1.ConditionFalse}},
	})
	r.deps.WorkerGateBudget = 200 * time.Millisecond
	upgrade.FastPolling(t)
	id, names := r.stageAt(t, atRestart, true)
	r.resume(t)
	j := r.await(r.engine, id, model.JobFailed)

	if n := r.sim("w-1").Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times past a closed gate", n)
	}
	if nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 is still cordoned although it was not restarted")
	}
	if d := stepNamed(j, names[atRestart]).Detail; !strings.Contains(d, "has uncordoned it again") {
		t.Errorf("the failure %q does not say the cordon was given back", d)
	}
}

// TestTheUncordonWaitsForTheNodeToBeReady: Talos is up before the kubelet has
// reported, and a node uncordoned then would be scheduled onto while not Ready.
func TestTheUncordonWaitsForTheNodeToBeReady(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	e := r.newEngine()
	upgrade.FastPolling(t)
	checked := make(chan struct{})
	r.sim("w-1").OnReboot(func() {
		_ = r.ksim.SetReady("w-1", corev1.ConditionFalse)
		go func() {
			defer close(checked)
			time.Sleep(500 * time.Millisecond)
			if n := r.ksim.Calls(nodePatch); n != 2 {
				t.Errorf("w-1 was patched %d times while it was not Ready, want only the cordon", n)
			}
			_ = r.ksim.SetReady("w-1", corev1.ConditionTrue)
		}()
	})

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)
	<-checked

	if nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 is still cordoned")
	}
}

func TestANodeThatDoesNotBecomeReadyStaysCordoned(t *testing.T) {
	r := newRemovalRig(t, 1, 1)
	r.deps.ReadyBudget = 200 * time.Millisecond
	e := r.newEngine()
	upgrade.FastPolling(t)
	r.sim("w-1").OnReboot(func() { _ = r.ksim.SetReady("w-1", corev1.ConditionFalse) })

	j := r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobFailed)

	if !nodeNamed(t, r, "w-1").Unschedulable {
		t.Error("w-1 was uncordoned although it is not Ready")
	}
	d := stepNamed(j, "uncordon "+string(r.machine("w-1").ID)).Detail
	if !strings.Contains(d, "kubectl uncordon w-1") {
		t.Errorf("the failure %q does not say how to give the cordon back", d)
	}
}

func TestATalos112NodeIsNotDrainedByTheJob(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{Pods: webPod()})
	e := r.newEngine()
	upgrade.FastPolling(t)
	r.sim("w-1").SetVersion("v1.12.6")

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if got := r.ksim.Evicted(); len(got) != 0 {
		t.Errorf("evicted %v: Talos 1.12 drains by itself", got)
	}
	if n := r.ksim.Calls(nodePatch); n != 0 {
		t.Errorf("w-1 was patched %d times", n)
	}
}

func TestAnUpgradeWithoutKubernetesAccessRestartsAndSaysItDidNotDrain(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{
		Kube: func(*removalRig) func(context.Context, model.ClusterID) (*kube.Client, error) {
			return func(context.Context, model.ClusterID) (*kube.Client, error) {
				return nil, kube.ErrNoKubernetesAuthority
			}
		},
	})
	e := r.newEngine()
	upgrade.FastPolling(t)

	j := r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if d := stepNamed(j, "drain "+string(r.machine("w-1").ID)).Detail; !strings.Contains(d, "not cordoned or drained") {
		t.Errorf("the drain's detail %q does not say it was skipped", d)
	}
}

func TestAKubernetesThatDoesNotAnswerStopsTheRunBeforeTheRestart(t *testing.T) {
	r := newRemovalRigWith(t, 1, 1, removalRigOptions{
		Kube: func(*removalRig) func(context.Context, model.ClusterID) (*kube.Client, error) {
			return func(context.Context, model.ClusterID) (*kube.Client, error) {
				return nil, errors.New("connection refused")
			}
		},
	})
	upgrade.FastPolling(t)
	id, names := r.stageAt(t, atNote, false)
	r.resume(t)
	j := r.await(r.engine, id, model.JobFailed)

	if n := r.sim("w-1").Calls("Reboot"); n != 0 {
		t.Errorf("Reboot was called %d times without a drain", n)
	}
	if d := stepNamed(j, names[atNote]).Detail; !strings.Contains(d, "did not answer") {
		t.Errorf("the failure %q does not say why", d)
	}
}

func TestADryRunStopsBeforeTheCordon(t *testing.T) {
	upgrade.FastPolling(t)
	for _, at := range []int{atNote, atDrain} {
		r := newRemovalRigWith(t, 1, 1, removalRigOptions{Pods: webPod()})
		r.deps.DryRun = true
		id, names := r.stageAt(t, at, false)
		r.resume(t)
		j := r.await(r.engine, id, model.JobFailed)

		if n := r.ksim.Calls(nodePatch); n != 0 {
			t.Errorf("a dry run patched the node %d times in %q", n, names[at])
		}
		if got := r.ksim.PodsOn("w-1"); !slices.Equal(got, []string{"default/web-1"}) {
			t.Errorf("a dry run moved pods: %v", got)
		}
		if d := stepNamed(j, names[at]).Detail; !strings.Contains(d, kube.ErrDryRun.Error()) {
			t.Errorf("the failure %q is not the dry run's refusal", d)
		}
	}
}
