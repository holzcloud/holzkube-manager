// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestANodeThatIsNotTheMachineIsNotUsed: every node of a cluster accepts the
// same credentials, so after two nodes swap addresses only the UUID says which
// one is answering.
func TestANodeThatIsNotTheMachineIsNotUsed(t *testing.T) {
	t.Parallel()

	f := newFixture(t, talossim.Options{Hostname: "cp-1", ControlPlane: true})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := f.importCluster(ctx, t)

	machines, err := f.svc.MachinesOf(ctx, c.ID)
	if err != nil || len(machines) != 1 {
		t.Fatalf("MachinesOf: %d machines, %v", len(machines), err)
	}

	// A record for another machine whose address the imported node now holds.
	stale := machines[0]
	stale.ID = model.MachineID("00000000-0000-4000-8000-0000000000ee")
	stale.Rev = 0
	stale.SeenAt = stale.AdoptedAt
	stale.Snapshot = model.MachineSnapshot{}
	if _, err := f.store.Machines().Put(ctx, stale); err != nil {
		t.Fatalf("Put: %v", err)
	}

	cc, err := f.svc.Connect(ctx, stale.ID)
	if !errors.Is(err, talos.ErrWrongMachine) {
		t.Errorf("Connect = %v, want a refusal naming the other machine", err)
	}
	if cc != nil {
		_ = cc.Close()
	}

	f.svc.Refresh(ctx, stale.ID)
	got, err := f.store.Machines().Get(ctx, stale.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Snapshot.ObservedAt.IsZero() || got.Hostname != stale.Hostname || !got.SeenAt.Equal(stale.SeenAt) {
		t.Errorf("another node's answer was filed under this machine: %+v", got)
	}

	// The machine that does answer is still reachable.
	right, err := f.svc.Connect(ctx, machines[0].ID)
	if err != nil {
		t.Fatalf("Connect to the right machine: %v", err)
	}
	_ = right.Close()
}
