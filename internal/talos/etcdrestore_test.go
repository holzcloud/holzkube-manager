// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos_test

import (
	"context"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// A reset that names no volume wipes the whole system disk, so the etcd reset
// sends nothing but EPHEMERAL and ETCD, and at least one of them.
func TestAnEtcdResetNamesOnlyEtcdVolumes(t *testing.T) {
	t.Parallel()

	sim, err := talossim.New(talossim.Options{Hostname: "cp-1", ControlPlane: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cc, err := talos.NewClusterClient(ctx, sim.Dialer(), talos.Target{
		Cluster: "c1", Machine: "00000000-0000-4000-8000-000000000001", Addr: sim.Host(),
	}, sim.ClientCreds(), talos.Mode{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	for _, labels := range [][]string{nil, {}, {"STATE"}, {"EPHEMERAL", "STATE"}} {
		if err := cc.ResetEtcdVolumes(ctx, labels); err == nil {
			t.Errorf("ResetEtcdVolumes(%v) was sent", labels)
		}
	}
	if n := sim.Node(); n.Resets != 0 {
		t.Errorf("the node was reset %d times", n.Resets)
	}
}
