// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package inventory_test

import (
	"errors"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestAnotherClustersMachineIsNotTakenOver: the UUID a node reports is its own
// word, so a node reached through a second cluster cannot move a machine the
// first one has. Only forgetting it frees it.
func TestAnotherClustersMachineIsNotTakenOver(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	f := newFixture(t, talossim.Options{ControlPlane: true})
	first := f.importCluster(ctx, t)

	second, err := f.svc.Create(ctx, inventory.CreateRequest{
		Name: "second", Endpoint: "https://192.168.1.10:6443",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	id := model.MachineID(talossim.NodeUUID("cp-1"))
	before, err := f.store.Machines().Get(ctx, id)
	if err != nil {
		t.Fatalf("the adopted node has no record: %v", err)
	}

	_, err = f.svc.RecordMachine(ctx, second.ID,
		talos.NodeFacts{UUID: id, Hostname: "stolen"}, "192.168.1.66", model.RoleWorker)
	if !errors.Is(err, inventory.ErrAlreadyAdopted) {
		t.Fatalf("filing another cluster's machine returned %v, want ErrAlreadyAdopted", err)
	}
	after, err := f.store.Machines().Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if after.Cluster != first.ID || after.Addr != before.Addr || after.Hostname != before.Hostname {
		t.Errorf("the refused filing changed the record: %+v", after)
	}

	if err := f.svc.ForgetMachine(ctx, id); err != nil {
		t.Fatalf("ForgetMachine: %v", err)
	}
	if _, err := f.svc.RecordMachine(ctx, second.ID,
		talos.NodeFacts{UUID: id, Hostname: "cp-1"}, "192.168.1.66", model.RoleWorker); err != nil {
		t.Errorf("a forgotten machine cannot be filed again: %v", err)
	}
}
