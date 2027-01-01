// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// TestAnotherClustersMachineIsNotWrittenTo: the refusal has to come before the
// configuration, not when the machine is filed after it.
func TestAnotherClustersMachineIsNotWrittenTo(t *testing.T) {
	t.Parallel()

	f := newForgetFixture(t, true)
	owned := errors.New("owned elsewhere")
	f.deps.CheckOwnership = func(context.Context, model.ClusterID, model.MachineID) error { return owned }

	if err := f.runApplyStep(t); !errors.Is(err, owned) {
		t.Fatalf("the step returned %v, want the ownership refusal", err)
	}
	if got := f.blank.Calls("ApplyConfiguration"); got != 0 {
		t.Errorf("the machine heard %d configurations, want 0", got)
	}
}
