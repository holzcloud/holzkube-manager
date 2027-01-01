// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// --dry-run promises that no change reaches a node. Provisioning holds the two
// largest ones, the apply and the etcd bootstrap, and both are measured here at
// the node rather than at the caller.

func TestDryRunAppliesNoConfiguration(t *testing.T) {
	t.Parallel()

	f := newForgetFixture(t, true)
	f.deps.Mode = talos.Mode{DryRun: true}

	err := f.runApplyStep(t)
	if !errors.Is(err, talos.ErrDryRun) {
		t.Errorf("the apply step returned %v, want ErrDryRun", err)
	}
	if got := f.blank.Calls("ApplyConfiguration"); got != 0 {
		t.Errorf("the machine heard %d configurations in dry-run, want 0", got)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.forgotten) != 0 {
		t.Errorf("the drift baseline of %v was forgotten although nothing is written in dry-run", f.forgotten)
	}
}

func TestDryRunBootstrapsNoEtcd(t *testing.T) {
	t.Parallel()

	sim, err := talossim.New(talossim.Options{Hostname: "cp-1"})
	if err != nil {
		t.Fatalf("talossim.New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	b, err := NewBootstrapper(filepath.Join(t.TempDir(), "bootstrap"))
	if err != nil {
		t.Fatalf("NewBootstrapper: %v", err)
	}

	d := Deps{
		Dialer:       sim.Dialer(),
		Mode:         talos.Mode{DryRun: true},
		Bootstrapper: b,
		ClusterCreds: func(context.Context, model.ClusterID) (talos.Creds, error) {
			return sim.ClientCreds(), nil
		},
	}
	all := steps(d, Request{
		Addr:         sim.Host(),
		UUID:         uuidOf(t, sim),
		Cluster:      "homelab-id",
		ControlPlane: true,
	})
	step := all[len(all)-1]
	if step.Name != "bootstrap etcd" {
		t.Fatalf("the last step is %q, want the bootstrap", step.Name)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	err = step.Do(ctx, &model.Job{Steps: make([]model.JobStep, len(all)), Current: len(all) - 1})
	if !errors.Is(err, talos.ErrDryRun) {
		t.Errorf("the bootstrap step returned %v, want ErrDryRun", err)
	}
	if got := sim.Calls("Bootstrap"); got != 0 {
		t.Errorf("the node heard %d bootstraps in dry-run, want 0", got)
	}
}

// uuidOf is the UUID the simulated node reports.
func uuidOf(t *testing.T, sim *talossim.Server) model.MachineID {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cc, err := talos.NewClusterClient(ctx, sim.Dialer(),
		talos.Target{Machine: "probe", Addr: sim.Host()}, sim.ClientCreds(), talos.Mode{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cc.Close() //nolint:errcheck // a test client
	facts, err := cc.NodeFacts(ctx)
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	return facts.UUID
}
