// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

import (
	"context"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// Decide exposes the gate's rule to its own test.
//
// The rule is deliberately a pure function of what was read, separated from
// the reading, and this is why: every branch of it is about a cluster in a
// state that is either expensive or impossible to produce -- a raft mid-
// election, a member thousands of entries behind, a NOSPACE alarm. A test that
// had to produce those states against a simulator would test the simulator.
//
// The reading half is covered separately, against a live node, by
// TestTheGateReadsARealClusterAndShowsWhatItRead.
func Decide(in GateInput, taking model.MachineID, machines []model.Machine) Verdict {
	return decide(in, taking, machines)
}

// ComponentPatch, KubeletPatch and ProxyPatch expose the v1alpha1 patch and
// path of each change a Kubernetes upgrade writes; ComponentPatchFor shows the
// patch a given configuration gets.
func ComponentPatch(component string, to Version) (string, []string) {
	c := componentChange(component, to)
	return c.legacy, []string{c.path}
}

func KubeletPatch(to Version) (string, []string) {
	c := kubeletChange(to)
	return c.legacy, []string{c.path}
}

func ProxyPatch(to Version) (string, []string) {
	c := proxyChange(to)
	return c.legacy, []string{c.path}
}

func ComponentPatchFor(component string, to Version, base []byte) (string, error) {
	return componentChange(component, to).patchFor(base)
}

// FastPolling makes the waiting steps poll in milliseconds for the length of a
// test, and puts the interval back afterwards.
func FastPolling(t interface{ Cleanup(func()) }) {
	was := pollInterval
	pollInterval = 20 * time.Millisecond
	t.Cleanup(func() { pollInterval = was })
}

// ApplyKubeletImage moves one node's kubelet the way the Kubernetes upgrade
// does, so a test can put a node somewhere by hand.
func ApplyKubeletImage(ctx context.Context, d Deps, id model.MachineID, to Version) error {
	return applyImage(ctx, d, id, kubeletChange(to))
}

// ApplyComponentImage moves one control-plane component of one node, as the
// upgrade does, so a test can put it somewhere by hand.
func ApplyComponentImage(ctx context.Context, d Deps, id model.MachineID, component string, to Version) error {
	return applyImage(ctx, d, id, componentChange(component, to))
}

// NoticeInstalled is what the install step leaves for the restart step.
const NoticeInstalled = noticeInstalled

// RestoreSteps are the automated restore's steps for a job, so a test can run
// one, change the world, and run the next.
func RestoreSteps(d Deps, j model.Job) ([]jobs.Step, error) { return restoreSteps(d, j) }
