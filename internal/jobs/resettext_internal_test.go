// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// The "all" scope names no user disk, and Talos wipes only those it is given.
func TestDescribeResetDoesNotClaimUserDisksWereWiped(t *testing.T) {
	got := describeReset(talos.ResetOptions{Mode: "all"})
	if strings.Contains(got, "every disk") || !strings.Contains(got, "no other disks") {
		t.Fatalf("describeReset = %q", got)
	}
}
