// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package inventory_test

import (
	"context"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// duringAPass is a store that calls look when a pass over a machine fetches
// the cluster's credentials: after the pass has begun and before it has dialled
// anything, so what look reads is what a screen would read while the pass runs.
type duringAPass struct {
	store.Store
	look func()
}

func (d *duringAPass) ClusterSecrets() store.ClusterSecretStore {
	return duringAPassSecrets{ClusterSecretStore: d.Store.ClusterSecrets(), of: d}
}

type duringAPassSecrets struct {
	store.ClusterSecretStore
	of *duringAPass
}

func (s duringAPassSecrets) Get(ctx context.Context, id model.ClusterID) (model.ClusterSecrets, error) {
	if s.of.look != nil {
		s.of.look()
	}
	return s.ClusterSecretStore.Get(ctx, id)
}

// A node that was called down stays down while it is asked again.
//
// Every pass over a dead node lasts as long as the dial or the read takes to
// fail. If the node read "connecting" for that time, the cards would swing
// between "down" and "checking" on every heartbeat, and whatever waits for a
// node to have been down for a while -- the alert does -- would start over each
// time and might never get there.
func TestANodeThatIsDownStaysDownWhileItIsAskedAgain(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	during := &duringAPass{}
	f := newFixtureWrapped(t, talossim.Options{ControlPlane: true}, time.Hour,
		func(st store.Store) store.Store {
			during.Store = st
			return during
		})
	f.importCluster(ctx, t)
	id := f.onlyMachine(ctx, t)

	stage := func() health.Stage {
		t.Helper()
		v, err := f.svc.Machine(ctx, id)
		if err != nil {
			t.Fatalf("Machine: %v", err)
		}
		return v.Stage
	}

	// The dialer joins its own port onto the address, so this one cannot be
	// dialled at all and both passes fail at once.
	rec, err := f.store.Machines().Get(ctx, id)
	if err != nil {
		t.Fatalf("reading the machine: %v", err)
	}
	rec.Addr = "127.0.0.1:1"
	if _, err := f.store.Machines().Put(ctx, rec); err != nil {
		t.Fatalf("moving the machine to a dead address: %v", err)
	}
	f.svc.Refresh(ctx, id)
	// One failed pass is "degraded", the same word as for a node that answers
	// without its etcd. What tells them apart is that nothing read from the
	// node is confirmed any more, and the alerts go by that.
	once, err := f.svc.Machine(ctx, id)
	if err != nil {
		t.Fatalf("Machine: %v", err)
	}
	if once.Stage != health.StageDegraded || once.TalosVersion.Available {
		t.Errorf("after one failed pass: stage %s, version available %v; want degraded and not available",
			once.Stage, once.TalosVersion.Available)
	}
	f.svc.Refresh(ctx, id)
	if got := stage(); got != health.StageDown {
		t.Fatalf("after two failed passes the node is %s, want down", got)
	}

	var seen []health.Stage
	during.look = func() { seen = append(seen, stage()) }
	f.svc.Refresh(ctx, id)
	during.look = nil

	if len(seen) == 0 {
		t.Fatal("the pass fetched no credentials, so this test looked at nothing")
	}
	for _, got := range seen {
		if got != health.StageDown {
			t.Errorf("while it is being asked again the node is %s, want down", got)
		}
	}
}
