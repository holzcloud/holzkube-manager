// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// A staged configuration is applied by the next boot, and a Talos upgrade is
// one: whatever holds that mark has to hear of it.
//
// Sequential, like the restart tests: FastPolling changes a package variable.

func (r *removalRig) heardReboots() func() []model.MachineID {
	var mu sync.Mutex
	var heard []model.MachineID
	r.deps.AfterReboot = func(id model.MachineID) {
		mu.Lock()
		defer mu.Unlock()
		heard = append(heard, id)
	}
	return func() []model.MachineID {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(heard)
	}
}

func TestAnUpgradeReportsTheRebootItCauses(t *testing.T) {
	upgrade.FastPolling(t)
	for name, version := range map[string]string{"restarted by us": "", "restarts itself": "v1.12.6"} {
		t.Run(name, func(t *testing.T) {
			r := newRemovalRig(t, 1, 1)
			heard := r.heardReboots()
			if version != "" {
				r.sim("w-1").SetVersion(version)
			}
			e := r.newEngine()

			r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

			if got := heard(); !slices.Contains(got, r.machine("w-1").ID) {
				t.Errorf("reboots reported: %v, want w-1", got)
			}
		})
	}
}

func TestANodeAlreadyOnTheTargetIsNotReportedAsRebooted(t *testing.T) {
	upgrade.FastPolling(t)
	r := newRemovalRig(t, 1, 1)
	heard := r.heardReboots()
	r.sim("w-1").SetVersion(gateTarget)
	e := r.newEngine()

	r.await(e, upgradeWorkers(t, r, e, "w-1").ID, model.JobSucceeded)

	if got := heard(); len(got) != 0 {
		t.Errorf("reboots reported for a node nothing restarted: %v", got)
	}
}

// The reboot was taken and the node did not come back as asked: it has booted
// all the same.
func TestARebootThatFailsItsVerificationIsStillReported(t *testing.T) {
	upgrade.FastPolling(t)
	r := newRemovalRig(t, 1, 1)
	heard := r.heardReboots()
	e := r.newEngine()
	m := r.machine("w-1")
	req := upgrade.Request{
		To: gateTarget, Machines: []model.MachineID{m.ID},
		Installers: map[model.MachineID]string{m.ID: "ghcr.io/siderolabs/installer:" + gateTarget},
		Schematics: map[model.MachineID]string{m.ID: "a-schematic-the-node-does-not-report"},
	}
	j, err := e.Submit(t.Context(), model.Job{
		Kind: upgrade.JobKindTalosUpgrade, Cluster: removeCluster, Params: req.Params(), Actor: "test",
	})
	if err != nil {
		t.Fatal(err)
	}

	r.await(e, j.ID, model.JobFailed)

	if got := heard(); !slices.Contains(got, m.ID) {
		t.Errorf("reboots reported: %v, want w-1", got)
	}
}

// The daemon stopped inside the restart step and finds the node done: the step
// is skipped, and the reboot still counts. So does one whose install step was
// itself resumed, and no longer says what it installed.
func TestAResumedUpgradeReportsARebootItFindsDone(t *testing.T) {
	upgrade.FastPolling(t)
	for name, detail := range map[string]string{
		"the install step's notice": upgrade.NoticeInstalled,
		"only the node's uptime":    "already in effect when holzkube-manager restarted",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRemovalRig(t, 1, 1)
			heard := r.heardReboots()
			id, _ := r.stageRestart(t)
			j, err := r.st.Jobs().Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			j.Steps[1].Detail = detail
			j.Steps[1].StartedAt = time.Now().Add(-time.Hour)
			if _, err := r.st.Jobs().Put(t.Context(), j); err != nil {
				t.Fatal(err)
			}

			cc, err := r.deps.Connect(t.Context(), r.machine("w-1").ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if err := cc.Reboot(ctx); err != nil {
				t.Fatal(err)
			}
			_ = cc.Close()

			r.resume(t)
			r.await(r.engine, id, model.JobSucceeded)

			if got := heard(); !slices.Contains(got, r.machine("w-1").ID) {
				t.Errorf("reboots reported: %v, want w-1", got)
			}
		})
	}
}
