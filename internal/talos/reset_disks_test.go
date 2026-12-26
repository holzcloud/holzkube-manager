// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestAUserDisksResetWipesExactlyTheNamedDisks: the screens list a disk by its
// resource id ("sdb") and a node matches a reset's list against device paths
// ("/dev/sdb"), so the name has to be translated -- to that disk and no other,
// and a name the node has no disk for must send nothing at all.
func TestAUserDisksResetWipesExactlyTheNamedDisks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		disks   []string
		wiped   []string
		refused string
	}{
		{name: "resource ids", disks: []string{"sdb"}, wiped: []string{"/dev/sdb"}},
		{name: "device paths", disks: []string{"/dev/sdc", "sdb"}, wiped: []string{"/dev/sdc", "/dev/sdb"}},
		{name: "one disk named twice", disks: []string{"sdb", "/dev/sdb"}, wiped: []string{"/dev/sdb"}},
		{name: "an unknown name beside a known one", disks: []string{"sdb", "sdz"}, refused: "sdz"},
		{name: "a partition", disks: []string{"sdb1"}, refused: "sdb1"},
		{name: "an empty name", disks: []string{"sdb", ""}, refused: `""`},
		{name: "the system disk", disks: []string{"sda"}, refused: "system disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sim := newSim(t, talossim.Options{Hostname: "disks", Disks: []talossim.DiskFixture{
				{Device: "sda", Size: 1 << 40}, {Device: "sdb", Size: 1 << 40}, {Device: "sdc", Size: 1 << 40},
			}})
			ctx, cancel := context.WithTimeout(t.Context(), talos.StreamFirstByteDeadline)
			defer cancel()

			cc, err := talos.NewClusterClient(ctx, sim.Dialer(), talos.Target{
				Machine: "00000000-0000-4000-8000-000000000001", Addr: sim.Host(),
			}, sim.ClientCreds(), talos.Mode{})
			if err != nil {
				t.Fatalf("NewClusterClient: %v", err)
			}
			defer cc.Close() //nolint:errcheck // a test

			err = cc.Reset(ctx, talos.ResetOptions{
				Mode: "user-disks", Graceful: true, Reboot: true, UserDisksToWipe: tc.disks,
			})
			state := sim.Node()

			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("Reset(%q) = %v, want a refusal naming %s", tc.disks, err, tc.refused)
				}
				if state.Resets != 0 || len(state.WipedUserDisks) != 0 {
					t.Fatalf("a refused reset did %d reset(s) and wiped %q", state.Resets, state.WipedUserDisks)
				}
				return
			}

			if err != nil {
				t.Fatalf("Reset(%q): %v", tc.disks, err)
			}
			if !slices.Equal(state.WipedUserDisks, tc.wiped) {
				t.Fatalf("wiped %q, want %q", state.WipedUserDisks, tc.wiped)
			}
		})
	}
}
