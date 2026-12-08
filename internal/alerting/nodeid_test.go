// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// A machine is filed under the UUID its firmware reports, which names the
// hardware for as long as it exists. The receiver is somebody else's service
// and gets a name made up for this installation instead.
const hardwareUUID = "00000000-aaaa-4bbb-8ccc-dddddddddddd"

var nodeIdentifier = regexp.MustCompile(`^n_[0-9a-f]{16}$`)

// downUUIDNode is a rig with a node under a hardware UUID that has gone down and
// been told.
func downUUIDNode(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.addNode(hardwareUUID, "worker-1", health.StageWatching)
	r.tick(1) // what stands at the first look is not announced
	r.setStage(hardwareUUID, health.StageDown)
	r.tick(11)
	r.wantRequests(1, "down for five minutes")
	return r
}

func TestTheReceiverNeverGetsTheHardwareUUID(t *testing.T) {
	r := downUUIDNode(t)
	first := r.requests()[0]
	if bytes.Contains(first.body, []byte(hardwareUUID)) {
		t.Errorf("the document carries the hardware UUID: %s", first.body)
	}
	e := decoded(t, first).Events[0]
	if !nodeIdentifier.MatchString(e.Node.ID) || e.Node.Name != "worker-1" {
		t.Errorf("node %+v, want a made-up id and the node's name", e.Node)
	}
	if e.Key != "node-unreachable/"+e.Node.ID {
		t.Errorf("key %q does not name the node as node.id does (%q)", e.Key, e.Node.ID)
	}

	// The same node is the same name after a restart, and what is stored still
	// belongs to what is read: nothing is told twice and the all-clear comes.
	r.service()
	r.tick(12)
	r.wantRequests(1, "still down after a restart")
	r.setStage(hardwareUUID, health.StageWatching)
	r.tick(6)
	again := decoded(t, r.wantRequests(2, "answering again")[1]).Events[0]
	if again.Node.ID != e.Node.ID || again.Key != e.Key || again.Transition != alerting.TransitionRecovered {
		t.Errorf("after the restart: %+v, before it %+v", again, e)
	}
}

// Without something of this installation's own in it, the name would be the
// same everywhere, and anybody with a guess at the UUID could check it.
func TestTwoInstallationsNameOneNodeDifferently(t *testing.T) {
	one := decoded(t, downUUIDNode(t).requests()[0]).Events[0].Node.ID
	other := decoded(t, downUUIDNode(t).requests()[0]).Events[0].Node.ID
	if one == other {
		t.Errorf("both installations call the node %q", one)
	}
}

// Every kind of condition a node can have, so that none of them keeps the UUID.
func TestNoConditionNamesANodeByItsUUID(t *testing.T) {
	in := oneNode(health.StageDown)
	in.Machines[0] = machineView(hardwareUUID, "c1", health.StageDown)
	rec := machineRecord(hardwareUUID, "c1", "cp-1")
	rec.Role = model.RoleControlPlane
	in.Records.Machines = []model.Machine{rec}
	in.Hardware = map[model.MachineID]alerting.HardwareReading{hardwareUUID: {
		At:           now,
		Temperatures: []inventory.HardwareTemperature{temperature("Tctl", 99)},
		Filesystems:  []inventory.HardwareFilesystem{filesystem("/var", 99, 100)},
	}}
	in.Clusters[0].ConfigDrift = drift(driftItem(hardwareUUID, model.ConfigStateDrift, now.Add(-48*time.Hour)))
	in.Clusters[0].NodeCertificates = &model.CertificateHealth{
		CheckedAt: now, ReadNodes: 1, ControlPlane: 1,
		Items: []model.NodeCertificate{nodeCert(hardwareUUID, "etcd peer", "issued", 2, inventory.UrgencyCritical)},
	}

	named := map[alerting.Kind]bool{}
	for _, c := range alerting.Assess(in).Conditions {
		if strings.Contains(c.Key, hardwareUUID) || strings.Contains(c.Node.ID, hardwareUUID) {
			t.Errorf("%s: key %q, node id %q", c.Kind, c.Key, c.Node.ID)
		}
		if c.Node.ID != "" {
			named[c.Kind] = true
		}
	}
	for _, k := range []alerting.Kind{
		alerting.KindNodeUnreachable, alerting.KindNodeTemperature, alerting.KindNodeDisk,
		alerting.KindConfigDrift, alerting.KindClusterCertificate,
	} {
		if !named[k] {
			t.Errorf("no %s condition about the node, so this test looked at nothing there", k)
		}
	}
}
