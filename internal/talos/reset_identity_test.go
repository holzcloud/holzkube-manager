// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestAUserDisksResetFollowsTheDiskAndNotTheName: a reboot can hand a device
// name to another disk. A reset confirmed for the disk that was there must send
// nothing then, rather than wipe whatever answers to the name now.
func TestAUserDisksResetFollowsTheDiskAndNotTheName(t *testing.T) {
	t.Parallel()

	wwn := model.DiskIdentity("naa.5000000000000001", "SERIAL-B")
	bare := model.DiskIdentity("", "SERIAL-C")

	for _, tc := range []struct {
		name    string
		swap    [2]string
		disks   []string
		ids     map[string]string
		refused bool
	}{
		{name: "nothing moved", disks: []string{"sdb", "sdc"}, ids: map[string]string{"sdb": wwn, "sdc": bare}},
		{name: "a disk with no identity", disks: []string{"sdd"}},
		{name: "the letters swapped", swap: [2]string{"sdb", "sdc"}, disks: []string{"sdb"},
			ids: map[string]string{"sdb": wwn}, refused: true},
		{name: "one of two moved", swap: [2]string{"sdc", "sdd"}, disks: []string{"sdb", "sdc"},
			ids: map[string]string{"sdb": wwn, "sdc": bare}, refused: true},
		{name: "a disk without identity took the name", swap: [2]string{"sdb", "sdd"}, disks: []string{"sdb"},
			ids: map[string]string{"sdb": wwn}, refused: true},
		{name: "a disk with an identity took an anonymous name", swap: [2]string{"sdb", "sdd"},
			disks: []string{"sdd"}, refused: true},
		{name: "the identity left out", disks: []string{"sdb"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sim := newSim(t, talossim.Options{Hostname: "disks", Disks: []talossim.DiskFixture{
				{Device: "sda", Size: 1 << 40, Serial: "SERIAL-A"},
				{Device: "sdb", Size: 1 << 40, Serial: "SERIAL-B", WWID: "naa.5000000000000001"},
				{Device: "sdc", Size: 1 << 40, Serial: "SERIAL-C"},
				{Device: "sdd", Size: 1 << 40},
			}})
			ctx, cancel := context.WithTimeout(t.Context(), talos.StreamFirstByteDeadline)
			defer cancel()

			if tc.swap[0] != "" {
				if err := sim.SwapDisks(ctx, tc.swap[0], tc.swap[1]); err != nil {
					t.Fatalf("SwapDisks: %v", err)
				}
			}

			cc, err := talos.NewClusterClient(ctx, sim.Dialer(), talos.Target{
				Machine: "00000000-0000-4000-8000-000000000001", Addr: sim.Host(),
			}, sim.ClientCreds(), talos.Mode{})
			if err != nil {
				t.Fatalf("NewClusterClient: %v", err)
			}
			defer cc.Close() //nolint:errcheck // a test

			err = cc.Reset(ctx, talos.ResetOptions{
				Mode: "user-disks", Graceful: true, Reboot: true,
				UserDisksToWipe: tc.disks, UserDiskIDs: tc.ids,
			})
			state := sim.Node()

			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "not the disk that was chosen") {
					t.Fatalf("Reset = %v, want a refusal of the moved disk", err)
				}
				if state.Resets != 0 || len(state.WipedUserDisks) != 0 {
					t.Fatalf("a refused reset did %d reset(s) and wiped %q", state.Resets, state.WipedUserDisks)
				}
				return
			}

			if err != nil {
				t.Fatalf("Reset: %v", err)
			}
			want := make([]string, len(tc.disks))
			for i, d := range tc.disks {
				want[i] = "/dev/" + d
			}
			if !slices.Equal(state.WipedUserDisks, want) {
				t.Fatalf("wiped %q, want %q", state.WipedUserDisks, want)
			}
		})
	}
}
