// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

const preRelease = talos.MaxSupportedVersion + ".0-beta.0"

func preReleaseNode(t *testing.T, maintenance bool) *talossim.Server {
	t.Helper()
	sim, err := talossim.New(talossim.Options{
		Hostname: "beta-node", Maintenance: maintenance, TalosVersion: preRelease,
	})
	if err != nil {
		t.Fatalf("talossim.New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	return sim
}

// A process that accepts pre-releases has to accept them in the wizard's reads
// and in the job's identity check and wait, not only in the apply.
func TestAPreReleaseNodeCanBeProvisionedByAProcessThatAllowsOne(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	blank := preReleaseNode(t, true)
	dialer := talos.NewDirectDialer(blank.Port())

	strict := NewService(dialer, func(string) talos.Creds { return blank.MaintenanceCreds() },
		nil, nil, nil, talos.Mode{})
	if _, err := strict.Inspect(ctx, blank.Host(), ""); !errors.Is(err, talos.ErrPreRelease) {
		t.Fatalf("Inspect without the opt-in = %v, want ErrPreRelease", err)
	}

	allow := talos.Mode{AllowPreRelease: true}
	svc := NewService(dialer, func(string) talos.Creds { return blank.MaintenanceCreds() },
		nil, nil, nil, allow)
	c, err := svc.Inspect(ctx, blank.Host(), "")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	deps := Deps{
		Dialer:           dialer,
		Mode:             allow,
		MaintenanceCreds: func(string) talos.Creds { return blank.MaintenanceCreds() },
	}
	job := &model.Job{Steps: make([]model.JobStep, 4)}
	req := Request{Addr: blank.Host(), UUID: c.UUID}
	if err := steps(deps, req)[0].Do(ctx, job); err != nil {
		t.Fatalf("the identity check: %v", err)
	}

	// The same machine after it has installed: the wait has to see it.
	node := preReleaseNode(t, false)
	recorded := false
	deps.Dialer = talos.NewDirectDialer(node.Port())
	deps.ClusterCreds = func(context.Context, model.ClusterID) (talos.Creds, error) {
		return node.ClientCreds(), nil
	}
	deps.Record = func(context.Context, model.ClusterID, string, bool) error {
		recorded = true
		return nil
	}
	waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	req.Addr = node.Host()
	job.Current = 2
	if err := steps(deps, req)[2].Do(waitCtx, job); err != nil || !recorded {
		t.Fatalf("the wait for the machine: %v (%s)", err, job.Steps[2].Detail)
	}
}
