// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

// What was acted on is usually only in the URL, which the log does not keep.
// The record has to name it itself.

import (
	"context"
	"net/http"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/audit"
)

func TestTheRecordNamesWhatThePathNames(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withJobs())
	h.setupAndLogin(t)

	// Whether these get as far as doing anything does not matter: the intent
	// is recorded before the sudo gate, which is what refuses them here.
	for _, path := range []string{
		"/api/v1/machines/machine-1/reboot",
		"/api/v1/clusters/cluster-1/kubernetes/pods/ns-1/pod-1/restart",
	} {
		h.do(t, http.MethodPost, path, map[string]any{"cluster_id": "forged", "path_pod": "forged"})
	}

	page, err := h.logger.Query(context.Background(), audit.Filter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	find := func(action string) []audit.Record {
		var out []audit.Record
		for _, rec := range page.Items {
			if rec.Action == action {
				out = append(out, rec)
			}
		}
		return out
	}

	reboot := find("node.reboot")
	if len(reboot) != 2 {
		t.Fatalf("reboot records = %d, want intent and outcome", len(reboot))
	}
	for _, rec := range reboot {
		if rec.MachineID != "machine-1" {
			t.Errorf("%s: machine_id = %q, want the node in the path", rec.Outcome, rec.MachineID)
		}
	}

	pod := find("cluster.kubernetes-restart-pod")
	if len(pod) != 2 {
		t.Fatalf("pod records = %d, want intent and outcome", len(pod))
	}
	for _, rec := range pod {
		if rec.ClusterID != "cluster-1" {
			t.Errorf("%s: cluster_id = %q, want the cluster in the path", rec.Outcome, rec.ClusterID)
		}
	}
	intent := pod[1]
	if intent.Params["path_namespace"] != "ns-1" || intent.Params["path_pod"] != "pod-1" {
		t.Errorf("params = %v, want the namespace and pod from the path", intent.Params)
	}
}
