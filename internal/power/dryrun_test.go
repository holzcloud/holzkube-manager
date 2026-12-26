// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package power_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/kubesim"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/power"
)

// A dry run refuses a power job before it has marked, cordoned or evicted
// anything. The Talos connections stay live here on purpose: it is the job that
// has to stop, not a transport further on.
func TestADryRunRefusesAPowerJobBeforeItWritesAnything(t *testing.T) {
	t.Parallel()

	for _, action := range []power.Action{power.Stop, power.Disable, power.Restart, power.ForceRestart} {
		t.Run(string(action), func(t *testing.T) {
			t.Parallel()

			r := newRig(t, []spec{
				{host: "cp-1", cp: true, endpoint: true},
				{host: "w-1", mac: "02:00:00:00:01:01"},
			}, kubesim.Options{Pods: []kubesim.Pod{
				{Namespace: "default", Name: "web-1", Node: "w-1", OwnerKind: "ReplicaSet"},
			}})
			r.deps.DryRun = true
			r.deps.Kube = func(context.Context, model.ClusterID) (*kube.Client, error) {
				caCrt, caKey := r.kube.AuthorityPEM()
				creds, err := kube.MintCreds(r.kube.Endpoint(), caCrt, caKey, time.Now())
				if err != nil {
					return nil, err
				}
				creds.DryRun = true
				return kube.New(creds)
			}
			r.restart()

			j, err := r.svc.SubmitMachine(t.Context(), r.ids["w-1"], action, "tester")
			if err != nil {
				t.Fatalf("SubmitMachine: %v", err)
			}
			j = r.wait(j)

			if j.State != model.JobFailed || !strings.Contains(j.Steps[0].Detail, "--dry-run") {
				t.Errorf("job is %s, want failed at its first step naming --dry-run:\n%s",
					j.State, describe(j))
			}
			m := r.machine("w-1")
			if m.Disabled || m.PowerCordoned {
				t.Errorf("the store was marked: disabled=%v cordoned=%v", m.Disabled, m.PowerCordoned)
			}
			node := r.sim("w-1").Node()
			if r.kube.Unschedulable("w-1") || len(r.kube.Evicted()) != 0 || node.PoweredOff || node.Reboots != 0 {
				t.Errorf("something changed: cordoned=%v evicted=%v off=%v reboots=%d",
					r.kube.Unschedulable("w-1"), r.kube.Evicted(), node.PoweredOff, node.Reboots)
			}
		})
	}
}
