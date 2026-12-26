// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package kube_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/kubesim"
)

// Every way this package changes a cluster, through a client that is told not
// to: the typed client, the dynamic one, an impersonating copy and the exec
// stream. Reads and server-side dry runs still work.
func TestADryRunClientChangesNothing(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	sim, live := newCluster(t, kubesim.Options{Pods: []kubesim.Pod{
		{Namespace: "default", Name: "web-1", Node: "w-1", OwnerKind: "ReplicaSet"},
	}, Nodes: []kubesim.Node{{Name: "w-1"}}})

	caCrt, caKey := sim.AuthorityPEM()
	creds, err := kube.MintCreds(sim.Endpoint(), caCrt, caKey, time.Now())
	if err != nil {
		t.Fatalf("MintCreds: %v", err)
	}
	creds.DryRun = true
	dry, err := kube.New(creds)
	if err != nil {
		t.Fatalf("kube.New: %v", err)
	}
	person, err := dry.As(kube.Identity{User: "someone@example.com"})
	if err != nil {
		t.Fatalf("As: %v", err)
	}

	if _, err := dry.Nodes(ctx); err != nil {
		t.Errorf("reading the nodes: %v", err)
	}
	if _, err := dry.WhatMayI(ctx, []kube.Permission{{Verb: "delete", Resource: "nodes"}}); err != nil {
		t.Errorf("an access review: %v", err)
	}

	writes := map[string]func(context.Context) error{
		"cordon":    func(ctx context.Context) error { return dry.Cordon(ctx, "w-1", true) },
		"as person": func(ctx context.Context) error { return person.Cordon(ctx, "w-1", true) },
		"drain": func(ctx context.Context) error {
			_, err := dry.Drain(ctx, "w-1", kube.DrainOptions{})
			return err
		},
		"delete node": func(ctx context.Context) error { return dry.DeleteNode(ctx, "w-1") },
		"restart pod": func(ctx context.Context) error { return dry.RestartPod(ctx, "default", "web-1") },
		"delete object": func(ctx context.Context) error {
			return dry.DeleteObject(ctx, "v1", "Pod", "default", "web-1")
		},
		"exec": func(ctx context.Context) error {
			_, err := person.Exec(ctx, "default", "web-1", "", []string{"true"})
			return err
		},
	}
	for name, write := range writes {
		if err := write(ctx); !errors.Is(err, kube.ErrDryRun) {
			t.Errorf("%s: err = %v, want ErrDryRun", name, err)
		}
	}

	manifest := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  namespace: default\n")
	result, err := dry.ApplyManifest(ctx, manifest)
	if len(result.Applied) != 0 || len(result.Failed) != 1 {
		t.Errorf("apply: applied %d, failed %d, err %v; want the one object refused",
			len(result.Applied), len(result.Failed), err)
	}

	if sim.Unschedulable("w-1") || len(sim.Deleted()) != 0 || len(sim.DeletedNodes()) != 0 ||
		len(sim.Evicted()) != 0 {
		t.Errorf("the cluster changed: cordoned=%v deleted=%v nodes=%v evicted=%v",
			sim.Unschedulable("w-1"), sim.Deleted(), sim.DeletedNodes(), sim.Evicted())
	}

	if err := live.Cordon(ctx, "w-1", true); err != nil || !sim.Unschedulable("w-1") {
		t.Errorf("the live client beside it could not cordon: %v", err)
	}
}
