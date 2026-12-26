// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// A dry-run removal fails before the drain. The rig's Kubernetes client and
// Talos connections stay live, so only the job itself can be what stops it.
func TestADryRunRemovalFailsBeforeTheDrain(t *testing.T) {
	t.Parallel()

	r := newRemovalRig(t, 1, 1)
	r.deps.DryRun = true
	e := r.newEngine()

	j := r.await(e, r.submit(e, "w-1").ID, model.JobFailed)

	if !strings.Contains(j.Steps[0].Detail, "--dry-run") {
		t.Errorf("the job does not say why: %q %+v", j.State, j.Steps)
	}
	if nodeNamed(t, r, "w-1").Unschedulable || len(r.ksim.Evicted()) != 0 || r.simByHost["w-1"].Node().Resets != 0 {
		t.Errorf("something changed: evicted %v", r.ksim.Evicted())
	}
}
