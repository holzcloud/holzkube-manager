// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/configdrift"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

const day = 24 * time.Hour

// notAfter is a date that has `days` whole days left at the tests' clock, the
// way the views count them.
func notAfter(days int) time.Time {
	if days < 0 {
		return now.Add(time.Duration(days)*day - time.Hour)
	}
	return now.Add(time.Duration(days)*day + time.Hour)
}

// threeControlPlanes is "homelab" with the control planes cp-1, cp-2 and cp-3.
func threeControlPlanes() alerting.Input {
	in := alerting.Input{
		Now:      now,
		Clusters: []inventory.ClusterView{clusterView("c1", "homelab")},
		Records:  alerting.Records{Clusters: []model.Cluster{clusterRecord("c1", "homelab")}},
	}
	for _, n := range []string{"1", "2", "3"} {
		in.Machines = append(in.Machines, machineView("m"+n, "c1", health.StageWatching))
		rec := machineRecord("m"+n, "c1", "cp-"+n)
		rec.Role = model.RoleControlPlane
		in.Records.Machines = append(in.Records.Machines, rec)
	}
	return in
}

func nodeCert(machine, name, kind string, days int, urgency string) model.NodeCertificate {
	return model.NodeCertificate{
		Machine: model.MachineID(machine), Node: "view-name-" + machine,
		Name: name, Kind: kind, NotAfter: notAfter(days), DaysLeft: days, Urgency: urgency,
	}
}

// certificates is a reading in which every control plane answered.
func certificates(items ...model.NodeCertificate) *model.CertificateHealth {
	return &model.CertificateHealth{CheckedAt: now, ReadNodes: 3, ControlPlane: 3, Items: items}
}

func drift(items ...model.NodeConfigDrift) *model.ConfigDriftHealth {
	return &model.ConfigDriftHealth{CheckedAt: now, Nodes: len(items), Items: items}
}

func driftItem(machine, state string, since time.Time) model.NodeConfigDrift {
	return model.NodeConfigDrift{Machine: model.MachineID(machine), Node: "view-name-" + machine, State: state, Since: since}
}

func TestClientCertificateLadder(t *testing.T) {
	const (
		fine = "The client certificate for homelab is valid for a long time again."
		pre  = "The client certificate for homelab "
	)
	tests := []struct {
		urgency  string
		days     int
		verdict  alerting.Verdict
		severity alerting.Severity
		sentence string
	}{
		{inventory.UrgencyNone, 200, alerting.OK, "", fine},
		{inventory.UrgencyBadge, 60, alerting.OK, "", fine},
		{inventory.UrgencyBanner, 20, alerting.Firing, alerting.SeverityWarning, pre + "will expire in 20 days."},
		{inventory.UrgencyCritical, 5, alerting.Firing, alerting.SeverityCritical, pre + "will expire in 5 days."},
		{inventory.UrgencyCritical, 1, alerting.Firing, alerting.SeverityCritical, pre + "will expire in 1 day."},
		{inventory.UrgencyCritical, 0, alerting.Firing, alerting.SeverityCritical, pre + "has less than a day left."},
		{inventory.UrgencyCritical, -3, alerting.Firing, alerting.SeverityCritical, pre + "has expired."},
		// A view that carries no rung says nothing.
		{"", 0, alerting.Unknown, "", ""},
	}
	for _, tt := range tests {
		in := oneNode(health.StageWatching)
		in.Clusters[0].CertificateUrgency = tt.urgency
		in.Clusters[0].ClientCertDaysLeft = tt.days
		in.Clusters[0].ClientCertNotAfter = notAfter(tt.days)
		a := alerting.Assess(in)
		c := mustFind(t, a, "client-certificate/c1")
		if c.Verdict != tt.verdict || c.Severity != tt.severity || c.Sentence != tt.sentence {
			t.Errorf("%q with %d days: verdict %v severity %q sentence %q, want %v %q %q",
				tt.urgency, tt.days, c.Verdict, c.Severity, c.Sentence, tt.verdict, tt.severity, tt.sentence)
		}
		if c.Hold != (alerting.Hold{}) || c.Node != (alerting.Ref{}) || c.Kind != alerting.KindClientCertificate ||
			c.Scope != (alerting.Scope{Kind: alerting.KindClientCertificate, Subject: "c1"}) {
			t.Errorf("hold %+v node %+v scope %+v", c.Hold, c.Node, c.Scope)
		}
		if !looked(a, alerting.KindClientCertificate, "c1") {
			t.Error("not marked as looked at")
		}
		if strings.Contains(c.Sentence, "2026") {
			t.Errorf("the sentence names a date, and a date has a time zone: %q", c.Sentence)
		}
	}

	// Less than a day past the end still counts as zero days.
	in := oneNode(health.StageWatching)
	in.Clusters[0].CertificateUrgency = inventory.UrgencyCritical
	in.Clusters[0].ClientCertDaysLeft = 0
	in.Clusters[0].ClientCertNotAfter = now.Add(-time.Hour)
	if got := mustFind(t, alerting.Assess(in), "client-certificate/c1").Sentence; got != pre+"has expired." {
		t.Errorf("an hour past the end: %q", got)
	}
}

func TestAnAuthorityIsOneConditionPerClusterNotPerNode(t *testing.T) {
	in := threeControlPlanes()
	in.Clusters[0].NodeCertificates = certificates(
		nodeCert("m1", "Kubernetes authority", "authority", 40, inventory.UrgencyBadge),
		nodeCert("m2", "Kubernetes authority", "authority", 25, inventory.UrgencyBanner),
		nodeCert("m3", "Kubernetes authority", "authority", 31, inventory.UrgencyBadge),
	)
	a := alerting.Assess(in)
	got := ofKind(a, alerting.KindClusterCertificate)
	if len(got) != 1 {
		t.Fatalf("%d conditions for one authority: %v", len(got), keys(a))
	}
	c := got[0]
	if c.Key != "cluster-certificate/c1/authority/Kubernetes authority" {
		t.Errorf("key %q", c.Key)
	}
	if c.Verdict != alerting.Firing || c.Severity != alerting.SeverityWarning ||
		c.Sentence != "The Kubernetes authority certificate of homelab will expire in 25 days." {
		t.Errorf("%+v", c)
	}
	if c.Node != (alerting.Ref{}) || c.Hold != (alerting.Hold{}) ||
		c.Scope != (alerting.Scope{Kind: alerting.KindClusterCertificate, Subject: "c1"}) {
		t.Errorf("node %+v hold %+v scope %+v", c.Node, c.Hold, c.Scope)
	}

	for i := range in.Clusters[0].NodeCertificates.Items {
		in.Clusters[0].NodeCertificates.Items[i] = nodeCert("m1", "Kubernetes authority", "authority", 900, inventory.UrgencyNone)
	}
	fine := mustFind(t, alerting.Assess(in), c.Key)
	if fine.Verdict != alerting.OK ||
		fine.Sentence != "The Kubernetes authority certificate of homelab is valid for a long time again." {
		t.Errorf("renewed: %+v", fine)
	}
}

func TestAnIssuedCertificateIsPerNode(t *testing.T) {
	in := threeControlPlanes()
	in.Clusters[0].NodeCertificates = certificates(
		nodeCert("m1", "etcd peer", "issued", 10, inventory.UrgencyBanner),
		nodeCert("m2", "etcd peer", "issued", 2, inventory.UrgencyCritical),
		nodeCert("m3", "etcd peer", "issued", 300, inventory.UrgencyNone),
	)
	a := alerting.Assess(in)
	if got := ofKind(a, alerting.KindClusterCertificate); len(got) != 3 {
		t.Fatalf("%d conditions for three nodes: %v", len(got), keys(a))
	}
	for key, want := range map[string]struct {
		verdict  alerting.Verdict
		severity alerting.Severity
		node     string
		sentence string
	}{
		"cluster-certificate/c1/issued/etcd peer/" + nid("m1"): {alerting.Firing, alerting.SeverityWarning, "cp-1",
			"The etcd peer certificate of homelab on cp-1 will expire in 10 days. Talos renews it long before that, so a rotation on that node is stuck."},
		"cluster-certificate/c1/issued/etcd peer/" + nid("m2"): {alerting.Firing, alerting.SeverityCritical, "cp-2",
			"The etcd peer certificate of homelab on cp-2 will expire in 2 days. Talos renews it long before that, so a rotation on that node is stuck."},
		"cluster-certificate/c1/issued/etcd peer/" + nid("m3"): {alerting.OK, "", "cp-3",
			"The etcd peer certificate of homelab on cp-3 is valid for a long time again."},
	} {
		c := mustFind(t, a, key)
		if c.Verdict != want.verdict || c.Severity != want.severity || c.Node.Name != want.node || c.Sentence != want.sentence {
			t.Errorf("%s: %+v", key, c)
		}
	}
}

func TestNilNodeCertificatesAreNotRead(t *testing.T) {
	in := threeControlPlanes()
	a := alerting.Assess(in)
	if got := ofKind(a, alerting.KindClusterCertificate); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	if looked(a, alerting.KindClusterCertificate, "c1") {
		t.Error("marked as looked at before the first read: an earlier entry would vanish")
	}
	if !a.Subjects["c1"] {
		t.Error("the cluster is not a subject")
	}

	in.Clusters[0].NodeCertificates = certificates()
	a = alerting.Assess(in)
	if got := ofKind(a, alerting.KindClusterCertificate); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	if !looked(a, alerting.KindClusterCertificate, "c1") {
		t.Error("a complete, empty reading is not marked as looked at")
	}
}

// The certificate reader hands out a reading even when control planes did not
// answer. Right after a restart it remembers nothing about those, so their
// absence says nothing.
func TestAPartlyReadClusterKeepsItsEntries(t *testing.T) {
	authority := func(machine string) model.NodeCertificate {
		return nodeCert(machine, "Kubernetes authority", "authority", 900, inventory.UrgencyNone)
	}
	read := func(readNodes int, items ...model.NodeCertificate) alerting.Input {
		in := threeControlPlanes()
		in.Clusters[0].NodeCertificates = &model.CertificateHealth{
			CheckedAt: now, ReadNodes: readNodes, ControlPlane: 3, Items: items,
		}
		return in
	}
	const key = "cluster-certificate/c1/authority/Kubernetes authority"

	nobody := alerting.Assess(read(0))
	if looked(nobody, alerting.KindClusterCertificate, "c1") {
		t.Error("no control plane answered, and the scope counts as looked at")
	}

	two := alerting.Assess(read(2, authority("m1"), authority("m2")))
	if looked(two, alerting.KindClusterCertificate, "c1") {
		t.Error("one control plane was never read, and the scope counts as looked at")
	}
	// The one that was not read may hold the authority that runs out.
	if c := mustFind(t, two, key); c.Verdict != alerting.Unknown || c.Sentence != "" {
		t.Errorf("an authority nobody fully read: %+v", c)
	}

	late := read(2, authority("m1"), nodeCert("m2", "Kubernetes authority", "authority", 20, inventory.UrgencyBanner))
	if c := mustFind(t, alerting.Assess(late), key); c.Verdict != alerting.Firing {
		t.Errorf("what was read and runs out is still firing: %+v", c)
	}

	// A node that stopped answering keeps its certificates in the reading.
	remembered := alerting.Assess(read(2, authority("m1"), authority("m2"), authority("m3")))
	if !looked(remembered, alerting.KindClusterCertificate, "c1") {
		t.Error("every control plane is in the reading, and the scope does not count")
	}
	if c := mustFind(t, remembered, key); c.Verdict != alerting.OK {
		t.Errorf("%+v", c)
	}

	// A switched off control plane never answers and must not freeze the rest.
	off := read(2, authority("m1"), authority("m2"))
	off.Records.Machines[2].Disabled = true
	if !looked(alerting.Assess(off), alerting.KindClusterCertificate, "c1") {
		t.Error("a switched off control plane keeps the scope unread for ever")
	}
}

func TestConfigDriftAfterTheBanner(t *testing.T) {
	young := threeControlPlanes()
	young.Clusters[0].ConfigDrift = drift(driftItem("m1", model.ConfigStateDrift, now.Add(-23*time.Hour)))
	a := alerting.Assess(young)
	c := mustFind(t, a, "config-drift/"+nid("m1"))
	if c.Verdict != alerting.OK || c.Severity != "" {
		t.Errorf("23 hours: %+v", c)
	}
	// Fine for the alarm is not the same as matching: the sentence, which is
	// sent when an older difference was replaced by this one, must not claim it.
	if c.Sentence != "cp-1 (homelab) no longer has a difference that is more than a day old." {
		t.Errorf("23 hours: sentence %q", c.Sentence)
	}

	since := now.Add(-25 * time.Hour)
	old := threeControlPlanes()
	old.Clusters[0].ConfigDrift = drift(driftItem("m1", model.ConfigStateDrift, since))
	a = alerting.Assess(old)
	c = mustFind(t, a, "config-drift/"+nid("m1"))
	if c.Verdict != alerting.Firing || c.Severity != alerting.SeverityWarning || !c.Since.Equal(since) ||
		c.Sentence != "cp-1 (homelab) has differed from its baseline for more than a day." {
		t.Errorf("25 hours: %+v", c)
	}
	if c.Hold != (alerting.Hold{}) || c.Kind != alerting.KindConfigDrift ||
		c.Scope != (alerting.Scope{Kind: alerting.KindConfigDrift, Subject: "c1"}) ||
		c.Node != (alerting.Ref{ID: nid("m1"), Name: "cp-1"}) {
		t.Errorf("hold %+v scope %+v node %+v", c.Hold, c.Scope, c.Node)
	}
	if !looked(a, alerting.KindConfigDrift, "c1") {
		t.Error("not marked as looked at")
	}

	exactly := threeControlPlanes()
	exactly.Clusters[0].ConfigDrift = drift(driftItem("m1", model.ConfigStateDrift, now.Add(-configdrift.BannerAfter)))
	if got := mustFind(t, alerting.Assess(exactly), "config-drift/"+nid("m1")).Verdict; got != alerting.Firing {
		t.Errorf("exactly at the banner: %v, and the banner is up", got)
	}
}

func TestADriftStaysFiringWhileTheNodeIsUnreadable(t *testing.T) {
	in := threeControlPlanes()
	in.Clusters[0].ConfigDrift = drift(
		driftItem("m1", model.ConfigStateUnreadable, now.Add(-30*time.Hour)),
		driftItem("m2", model.ConfigStateUnreadable, time.Time{}),
	)
	a := alerting.Assess(in)
	if c := mustFind(t, a, "config-drift/"+nid("m1")); c.Verdict != alerting.Firing {
		t.Errorf("a known drift of a node that stopped answering: %+v", c)
	}
	if c := mustFind(t, a, "config-drift/"+nid("m2")); c.Verdict != alerting.Unknown {
		t.Errorf("an unreadable node with no known drift: %+v", c)
	}
}

func TestConfigDriftStatesThatAreNotJudgedAreUnknown(t *testing.T) {
	for state, want := range map[string]alerting.Verdict{
		model.ConfigStateNotRead:         alerting.Unknown,
		model.ConfigStateBaselineDamaged: alerting.Unknown,
		model.ConfigStateUnreadable:      alerting.Unknown,
		"":                               alerting.Unknown,
		model.ConfigStateOK:              alerting.OK,
		model.ConfigStateBaselineCreated: alerting.OK,
		model.ConfigStateSettling:        alerting.OK,
	} {
		in := threeControlPlanes()
		in.Clusters[0].ConfigDrift = drift(driftItem("m1", state, time.Time{}))
		c := mustFind(t, alerting.Assess(in), "config-drift/"+nid("m1"))
		if c.Verdict != want {
			t.Errorf("state %q: %v, want %v", state, c.Verdict, want)
		}
		wantSentence := ""
		if want == alerting.OK {
			wantSentence = "cp-1 (homelab) matches its baseline again."
		}
		if c.Sentence != wantSentence {
			t.Errorf("state %q: sentence %q, want %q", state, c.Sentence, wantSentence)
		}
	}
}

func TestNilConfigDriftIsNotRead(t *testing.T) {
	a := alerting.Assess(threeControlPlanes())
	if got := ofKind(a, alerting.KindConfigDrift); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	if looked(a, alerting.KindConfigDrift, "c1") {
		t.Error("marked as looked at before the first pass: an earlier entry would vanish")
	}
}

func TestADisabledNodeIsSilentInCertificatesAndDrift(t *testing.T) {
	in := threeControlPlanes()
	in.Records.Machines[1].Disabled = true
	in.Clusters[0].NodeCertificates = certificates(
		nodeCert("m1", "etcd peer", "issued", 300, inventory.UrgencyNone),
		nodeCert("m2", "etcd peer", "issued", 2, inventory.UrgencyCritical),
		nodeCert("m2", "Kubernetes authority", "authority", 2, inventory.UrgencyCritical),
		// A reading can still name a machine that was forgotten since.
		nodeCert("gone", "etcd peer", "issued", 2, inventory.UrgencyCritical),
	)
	in.Clusters[0].ConfigDrift = drift(
		driftItem("m2", model.ConfigStateDrift, now.Add(-48*time.Hour)),
		driftItem("gone", model.ConfigStateDrift, now.Add(-48*time.Hour)),
	)
	a := alerting.Assess(in)
	for _, c := range a.Conditions {
		if c.Verdict == alerting.Firing {
			t.Errorf("a switched off or forgotten node alerts: %+v", c)
		}
	}
	if !looked(a, alerting.KindConfigDrift, "c1") {
		t.Error("drift not marked as looked at")
	}
}

func TestCertificateAndDriftSentencesCarryNoSubjectAndNoPath(t *testing.T) {
	const (
		subject  = "subject-marker.example.com"
		sentence = "/var/lib/sentence-marker"
		warning  = "warning-marker"
	)
	in := threeControlPlanes()
	in.Clusters[0].CertificateUrgency = inventory.UrgencyCritical
	in.Clusters[0].ClientCertDaysLeft = 3
	in.Clusters[0].ClientCertNotAfter = notAfter(3)
	in.Clusters[0].CertificateWarning = warning

	authority := nodeCert("m1", "Kubernetes authority", "authority", 5, inventory.UrgencyCritical)
	authority.Subject = subject
	issued := nodeCert("m1", "etcd peer", "issued", 2, inventory.UrgencyCritical)
	issued.Subject = subject
	in.Clusters[0].NodeCertificates = certificates(authority, issued)
	in.Clusters[0].NodeCertificates.Warning = warning

	item := driftItem("m1", model.ConfigStateDrift, now.Add(-48*time.Hour))
	item.Sentence = sentence
	in.Clusters[0].ConfigDrift = drift(item)
	in.Clusters[0].ConfigDrift.Warning = warning

	a := alerting.Assess(in)
	if len(a.Conditions) < 7 { // three nodes, client, authority, issued, drift
		t.Fatalf("too few conditions to say anything: %v", keys(a))
	}
	noMarker(t, a, subject, "sentence-marker", "/var/", warning, addrMarker, "view-name-")
}
