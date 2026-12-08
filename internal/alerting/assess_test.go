// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// now is the fixed clock of every test here: Assess has none of its own.
var now = time.Date(2026, 3, 14, 12, 0, 0, 0, time.UTC)

// addrMarker stands in a view where an address would. No sentence and no key
// may ever carry it: both leave the machine for somebody else's server.
const addrMarker = "addr-marker.example.com"

func machineView(id, cluster string, stage health.Stage) inventory.MachineView {
	return inventory.MachineView{
		ID:       model.MachineID(id),
		Cluster:  model.ClusterID(cluster),
		Stage:    stage,
		Hostname: health.Known(health.LevelNone, "view-name-"+id),
		Addr:     health.Known(health.LevelNone, addrMarker),

		TalosVersion: nodeLevel(stage),
	}
}

// nodeLevel is a field read from the node itself, confirmed in the stages in
// which a node usually is.
func nodeLevel(stage health.Stage) health.Field[string] {
	if stage.Live() {
		return health.Known(health.LevelNode, "v1.14.0")
	}
	return health.Stale(health.LevelNode, "v1.14.0", now.Add(-time.Minute), "the node could not be reached")
}

// unread is a node whose last pass failed and which is not yet called down.
func unread(v inventory.MachineView) inventory.MachineView {
	v.Stage = health.StageDegraded
	v.TalosVersion = nodeLevel(health.StageDown)
	return v
}

func clusterView(id, name string) inventory.ClusterView {
	return inventory.ClusterView{
		ID:                 model.ClusterID(id),
		Name:               name,
		Endpoint:           "https://" + addrMarker + ":6443",
		CertificateUrgency: inventory.UrgencyNone,
		ClientCertDaysLeft: 300,
	}
}

func machineRecord(id, cluster, hostname string) model.Machine {
	return model.Machine{ID: model.MachineID(id), Cluster: model.ClusterID(cluster), Hostname: hostname}
}

func clusterRecord(id, name string) model.Cluster {
	return model.Cluster{ID: model.ClusterID(id), Name: name}
}

// nid is the name a node goes by where Assess was given no key of its own.
func nid(id string) string { return alerting.NodeIdentifier("", model.MachineID(id)) }

// oneNode is one cluster "homelab" with one node "cp-1" in the given stage.
func oneNode(stage health.Stage) alerting.Input {
	return alerting.Input{
		Now:      now,
		Machines: []inventory.MachineView{machineView("m1", "c1", stage)},
		Clusters: []inventory.ClusterView{clusterView("c1", "homelab")},
		Records: alerting.Records{
			Machines: []model.Machine{machineRecord("m1", "c1", "cp-1")},
			Clusters: []model.Cluster{clusterRecord("c1", "homelab")},
		},
	}
}

func find(a alerting.Assessment, key string) (alerting.Condition, bool) {
	for _, c := range a.Conditions {
		if c.Key == key {
			return c, true
		}
	}
	return alerting.Condition{}, false
}

func mustFind(t *testing.T, a alerting.Assessment, key string) alerting.Condition {
	t.Helper()
	c, ok := find(a, key)
	if !ok {
		t.Fatalf("no condition %q in %v", key, keys(a))
	}
	return c
}

func keys(a alerting.Assessment) []string {
	out := make([]string, 0, len(a.Conditions))
	for _, c := range a.Conditions {
		out = append(out, c.Key)
	}
	return out
}

func ofKind(a alerting.Assessment, k alerting.Kind) []alerting.Condition {
	var out []alerting.Condition
	for _, c := range a.Conditions {
		if c.Kind == k {
			out = append(out, c)
		}
	}
	return out
}

func looked(a alerting.Assessment, k alerting.Kind, subject string) bool {
	return a.Looked[alerting.Scope{Kind: k, Subject: subject}]
}

// noMarker fails when any sentence or key of the assessment carries a marker.
func noMarker(t *testing.T, a alerting.Assessment, markers ...string) {
	t.Helper()
	for _, c := range a.Conditions {
		for _, m := range markers {
			if strings.Contains(c.Sentence, m) || strings.Contains(c.Key, m) ||
				strings.Contains(c.Cluster.Name, m) || strings.Contains(c.Node.Name, m) {
				t.Errorf("condition %q carries %q: %+v", c.Key, m, c)
			}
		}
	}
}

func TestUnknownIsTheZeroValue(t *testing.T) {
	if alerting.Verdict(0) != alerting.Unknown {
		t.Errorf("Verdict(0) = %v, want Unknown", alerting.Verdict(0))
	}
	var c alerting.Condition
	if c.Verdict != alerting.Unknown {
		t.Errorf("an empty condition reads as %v, want Unknown: nobody has looked", c.Verdict)
	}
}

// The words are the published interface of the webhook document and the keys of
// the stored state. Whoever changes one has to change this list too.
func TestEveryKindIsListedOnceAndHasALabel(t *testing.T) {
	want := []alerting.Kind{
		"node-unreachable", "node-temperature", "node-disk", "host",
		"backup-overdue", "client-certificate", "cluster-certificate", "config-drift",
	}
	if got := alerting.Kinds(); !slices.Equal(got, want) {
		t.Fatalf("Kinds() = %v, want %v", got, want)
	}
	labels := map[string]bool{}
	for _, k := range alerting.Kinds() {
		l := alerting.KindLabel(k)
		if l == "" {
			t.Errorf("KindLabel(%q) is empty", k)
		}
		if labels[l] {
			t.Errorf("KindLabel(%q) = %q is used twice", k, l)
		}
		labels[l] = true
	}

	if alerting.SeverityWarning != "warning" || alerting.SeverityCritical != "critical" {
		t.Errorf("severities are %q and %q", alerting.SeverityWarning, alerting.SeverityCritical)
	}
	if alerting.Severity("").Rank() != 0 || alerting.SeverityWarning.Rank() != 1 || alerting.SeverityCritical.Rank() != 2 {
		t.Errorf("ranks are %d, %d, %d, want 0, 1, 2", alerting.Severity("").Rank(),
			alerting.SeverityWarning.Rank(), alerting.SeverityCritical.Rank())
	}
	got := []alerting.Transition{
		alerting.TransitionAttention, alerting.TransitionWorsened,
		alerting.TransitionRecovered, alerting.TransitionBaseline,
	}
	if !slices.Equal(got, []alerting.Transition{"attention", "worsened", "recovered", "baseline"}) {
		t.Errorf("transitions are %v", got)
	}
}

func TestAssessNodeUnreachable(t *testing.T) {
	tests := []struct {
		stage    health.Stage
		verdict  alerting.Verdict
		severity alerting.Severity
		sentence string
	}{
		{health.StageDown, alerting.Firing, alerting.SeverityCritical, "cp-1 (homelab) is not reachable."},
		{health.StageWatching, alerting.OK, "", "cp-1 (homelab) is reachable again."},
		{health.StageDegraded, alerting.OK, "", "cp-1 (homelab) is reachable again."},
		{health.StageUnknown, alerting.Unknown, "", ""},
		{health.StageConnecting, alerting.Unknown, "", ""},
	}
	// Every stage there is, so that a new one cannot arrive undecided.
	if len(tests) != len(health.Stages()) {
		t.Fatalf("%d cases for %d stages", len(tests), len(health.Stages()))
	}
	for _, tt := range tests {
		t.Run(tt.stage.String(), func(t *testing.T) {
			a := alerting.Assess(oneNode(tt.stage))
			c := mustFind(t, a, "node-unreachable/"+nid("m1"))
			if c.Verdict != tt.verdict || c.Severity != tt.severity || c.Sentence != tt.sentence {
				t.Errorf("verdict %v severity %q sentence %q, want %v %q %q",
					c.Verdict, c.Severity, c.Sentence, tt.verdict, tt.severity, tt.sentence)
			}
			if c.Kind != alerting.KindNodeUnreachable ||
				c.Scope != (alerting.Scope{Kind: alerting.KindNodeUnreachable, Subject: "m1"}) {
				t.Errorf("kind %q scope %+v", c.Kind, c.Scope)
			}
			if c.Cluster != (alerting.Ref{ID: "c1", Name: "homelab"}) || c.Node != (alerting.Ref{ID: nid("m1"), Name: "cp-1"}) {
				t.Errorf("cluster %+v node %+v", c.Cluster, c.Node)
			}
			want := alerting.Hold{ForWarning: 5 * time.Minute, ForCritical: 5 * time.Minute, Clear: 2 * time.Minute}
			if c.Hold != want {
				t.Errorf("hold %+v, want %+v", c.Hold, want)
			}
			if !looked(a, alerting.KindNodeUnreachable, "m1") {
				t.Error("the node's scope is not marked as looked at")
			}
			noMarker(t, a, addrMarker, "view-name-")
		})
	}
}

// "degraded" is two things: a node that answers with etcd or Kubernetes not
// answering, and a node whose one last pass failed altogether. Only the first
// has been heard from.
func TestANodeWhoseLastReadFailedIsNotReachableAgain(t *testing.T) {
	in := oneNode(health.StageDegraded)
	in.Machines[0] = unread(in.Machines[0])
	c := mustFind(t, alerting.Assess(in), "node-unreachable/"+nid("m1"))
	if c.Verdict != alerting.Unknown || c.Sentence != "" {
		t.Errorf("verdict %v sentence %q, want Unknown", c.Verdict, c.Sentence)
	}
}

func TestADisabledNodeNeverAlerts(t *testing.T) {
	disabledNode := oneNode(health.StageDown)
	disabledNode.Records.Machines[0].Disabled = true
	disabledCluster := oneNode(health.StageDown)
	disabledCluster.Records.Clusters[0].Disabled = true

	for name, in := range map[string]alerting.Input{"node": disabledNode, "cluster": disabledCluster} {
		t.Run(name, func(t *testing.T) {
			a := alerting.Assess(in)
			if got := ofKind(a, alerting.KindNodeUnreachable); len(got) != 0 {
				t.Errorf("a switched off %s alerts: %+v", name, got)
			}
			if !looked(a, alerting.KindNodeUnreachable, "m1") {
				t.Error("not marked as looked at, so an earlier entry would stand for ever")
			}
			if !a.Subjects["m1"] {
				t.Error("a switched off node is still a node of this installation")
			}
		})
	}
}

// clientCertificateUntil gives the one cluster of in a client certificate that
// ends at end, in the record and in the view as the daemon reads both.
func clientCertificateUntil(in alerting.Input, end time.Time, urgency string) {
	in.Records.Clusters[0].ClientCertNotAfter = end
	in.Clusters[0].ClientCertNotAfter = end
	in.Clusters[0].ClientCertDaysLeft = int(end.Sub(in.Now) / (24 * time.Hour))
	in.Clusters[0].CertificateUrgency = urgency
}

// Whether the observer noticed does not matter: a node that turns our expired
// certificate away answers with a TLS alert the observer does not recognise.
func TestAnExpiredClientCertificateSilencesTheNodes(t *testing.T) {
	for name, end := range map[string]time.Time{"an hour ago": now.Add(-time.Hour), "just now": now} {
		for _, stage := range []health.Stage{health.StageDown, health.StageWatching} {
			for _, noticed := range []bool{true, false} {
				in := oneNode(stage)
				clientCertificateUntil(in, end, inventory.UrgencyCritical)
				in.Machines[0].CertificateExpired = noticed
				a := alerting.Assess(in)
				c := mustFind(t, a, "node-unreachable/"+nid("m1"))
				if c.Verdict != alerting.Unknown || c.Severity != "" || c.Sentence != "" {
					t.Errorf("expired %s, stage %v, noticed %v: %+v, want Unknown", name, stage, noticed, c)
				}
				if cert := mustFind(t, a, "client-certificate/c1"); cert.Verdict != alerting.Firing {
					t.Errorf("expired %s: the certificate itself is not reported: %+v", name, cert)
				}
			}
		}
	}
}

// The observer also calls it "certificate expired" when the node's own
// certificate is expired or not yet valid, as with a wrong clock. Nothing else
// reports that, so the node must not be held back.
func TestANodesOwnCertificateErrorDoesNotSilenceIt(t *testing.T) {
	valid := oneNode(health.StageDown)
	clientCertificateUntil(valid, now.Add(300*24*time.Hour), inventory.UrgencyNone)
	undated := oneNode(health.StageDown) // no stored date is not an expired one

	for name, in := range map[string]alerting.Input{"valid client certificate": valid, "no stored date": undated} {
		t.Run(name, func(t *testing.T) {
			in.Machines[0].CertificateExpired = true
			c := mustFind(t, alerting.Assess(in), "node-unreachable/"+nid("m1"))
			if c.Verdict != alerting.Firing || c.Severity != alerting.SeverityCritical {
				t.Errorf("a node that is down says nothing: %+v, want Firing", c)
			}
		})
	}
}

func TestARunningJobSilencesItsNodes(t *testing.T) {
	silences := map[model.JobState]bool{
		model.JobPending: true, model.JobRunning: true,
		model.JobParked: false, model.JobSucceeded: false, model.JobFailed: false, model.JobCancelled: false,
	}
	if len(silences) != len(model.JobStates()) {
		t.Fatalf("%d cases for %d job states", len(silences), len(model.JobStates()))
	}
	for state, silent := range silences {
		in := oneNode(health.StageDown)
		// A second node of the same cluster that the job does not name: an
		// upgrade restarts them all.
		in.Machines = append(in.Machines, machineView("m2", "c1", health.StageDown))
		in.Records.Machines = append(in.Records.Machines, machineRecord("m2", "c1", "worker-1"))
		in.Jobs = []model.Job{{Cluster: "c1", Machine: "m1", State: state}}
		a := alerting.Assess(in)
		want := alerting.Firing
		if silent {
			want = alerting.Unknown
		}
		for _, key := range []string{"node-unreachable/" + nid("m1"), "node-unreachable/" + nid("m2")} {
			if c := mustFind(t, a, key); c.Verdict != want {
				t.Errorf("job %s: %s is %v, want %v", state, key, c.Verdict, want)
			}
		}
	}

	other := oneNode(health.StageDown)
	other.Jobs = []model.Job{{Cluster: "c2", State: model.JobRunning}}
	if c := mustFind(t, alerting.Assess(other), "node-unreachable/"+nid("m1")); c.Verdict != alerting.Firing {
		t.Errorf("a job of another cluster silenced this node: %v", c.Verdict)
	}
}

func TestAMachineWithoutAClusterIsNotWatched(t *testing.T) {
	in := oneNode(health.StageDown)
	in.Machines[0].Cluster = ""
	in.Records.Machines[0].Cluster = ""
	a := alerting.Assess(in)
	if got := ofKind(a, alerting.KindNodeUnreachable); len(got) != 0 {
		t.Errorf("a machine without a cluster alerts: %+v", got)
	}
	if !looked(a, alerting.KindNodeUnreachable, "m1") {
		t.Error("not marked as looked at")
	}
}

// A record without a view, or a view without a record, is a reading that does
// not hang together: nothing is invented from it.
func TestAHalfKnownMachineGivesNothing(t *testing.T) {
	noView := oneNode(health.StageDown)
	noView.Machines = nil
	noRecord := oneNode(health.StageDown)
	noRecord.Records.Machines = nil

	for name, in := range map[string]alerting.Input{"record only": noView, "view only": noRecord} {
		a := alerting.Assess(in)
		if got := ofKind(a, alerting.KindNodeUnreachable); len(got) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
		if looked(a, alerting.KindNodeUnreachable, "m1") {
			t.Errorf("%s: marked as looked at", name)
		}
		// A machine the screens no longer list is not one of this
		// installation's subjects: its entry must not stay open for ever.
		if a.Subjects["m1"] {
			t.Errorf("%s: still a subject", name)
		}
	}
}

func TestBackupOverdue(t *testing.T) {
	const reasonMarker = "reason-marker.example.com"
	with := func(b *model.BackupHealth) alerting.Assessment {
		in := oneNode(health.StageWatching)
		in.Clusters[0].Backup = b
		return alerting.Assess(in)
	}

	for name, b := range map[string]*model.BackupHealth{
		"no snapshot store": nil,
		"schedule off":      {Enabled: false, Overdue: true},
	} {
		a := with(b)
		if got := ofKind(a, alerting.KindBackupOverdue); len(got) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
		if !looked(a, alerting.KindBackupOverdue, "c1") {
			t.Errorf("%s: not marked as looked at, so an earlier entry would stand for ever", name)
		}
	}

	fine := mustFind(t, with(&model.BackupHealth{Enabled: true, LastReason: reasonMarker}), "backup-overdue/c1")
	if fine.Verdict != alerting.OK || fine.Severity != "" ||
		fine.Sentence != "The etcd snapshots of homelab are on schedule again." {
		t.Errorf("on schedule: %+v", fine)
	}

	a := with(&model.BackupHealth{Enabled: true, Overdue: true, LastResult: "failed", LastReason: reasonMarker})
	late := mustFind(t, a, "backup-overdue/c1")
	if late.Verdict != alerting.Firing || late.Severity != alerting.SeverityWarning ||
		late.Sentence != "The etcd snapshots of homelab are overdue." {
		t.Errorf("overdue: %+v", late)
	}
	if late.Node != (alerting.Ref{}) || late.Hold != (alerting.Hold{}) {
		t.Errorf("a cluster condition carries node %+v hold %+v", late.Node, late.Hold)
	}
	if late.Scope != (alerting.Scope{Kind: alerting.KindBackupOverdue, Subject: "c1"}) || !a.Subjects["c1"] {
		t.Errorf("scope %+v subjects %v", late.Scope, a.Subjects)
	}
	noMarker(t, a, reasonMarker, addrMarker)
}

func TestADisabledClusterIsSilentInEveryKind(t *testing.T) {
	in := oneNode(health.StageDown)
	in.Clusters[0].Backup = &model.BackupHealth{Enabled: true, Overdue: true}
	in.Clusters[0].CertificateUrgency = inventory.UrgencyCritical
	in.Clusters[0].ClientCertDaysLeft = -1
	in.Clusters[0].NodeCertificates = certificates(
		nodeCert("m1", "Kubernetes authority", "authority", 2, inventory.UrgencyCritical))
	in.Clusters[0].ConfigDrift = drift(driftItem("m1", model.ConfigStateDrift, now.Add(-48*time.Hour)))
	in.Records.Clusters[0].Disabled = true

	a := alerting.Assess(in)
	if len(a.Conditions) != 0 {
		t.Errorf("a switched off cluster alerts: %v", keys(a))
	}
	// Looked at also where the reading is still missing: nothing remembered
	// about a switched off cluster may stay.
	in.Clusters[0].NodeCertificates, in.Clusters[0].ConfigDrift = nil, nil
	unread := alerting.Assess(in)
	for _, s := range []alerting.Scope{
		{Kind: alerting.KindNodeUnreachable, Subject: "m1"},
		{Kind: alerting.KindBackupOverdue, Subject: "c1"},
		{Kind: alerting.KindClientCertificate, Subject: "c1"},
		{Kind: alerting.KindClusterCertificate, Subject: "c1"},
		{Kind: alerting.KindConfigDrift, Subject: "c1"},
	} {
		if !unread.Looked[s] {
			t.Errorf("scope %+v of an unread, switched off cluster is not marked as looked at", s)
		}
		if !a.Looked[s] {
			t.Errorf("scope %+v is not marked as looked at", s)
		}
	}
	if !a.Subjects["c1"] || !a.Subjects["m1"] {
		t.Errorf("subjects %v", a.Subjects)
	}
}

func TestAssessIsPure(t *testing.T) {
	in := oneNode(health.StageDown)
	in.Machines = append(in.Machines, machineView("a0", "c1", health.StageWatching))
	in.Records.Machines = append(in.Records.Machines, machineRecord("a0", "c1", "worker-1"))
	in.Clusters[0].Backup = &model.BackupHealth{Enabled: true, Overdue: true}

	first, second := alerting.Assess(in), alerting.Assess(in)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("the same input gave two answers:\n%+v\n%+v", first, second)
	}
	if len(first.Conditions) < 3 {
		t.Fatalf("too few conditions to say anything about their order: %v", keys(first))
	}
	if !slices.IsSorted(keys(first)) {
		t.Errorf("conditions are not sorted by key: %v", keys(first))
	}
	slices.Reverse(in.Machines)
	slices.Reverse(in.Records.Machines)
	if got := alerting.Assess(in); !reflect.DeepEqual(first, got) {
		t.Errorf("the order of the input changed the answer:\n%v\n%v", keys(first), keys(got))
	}
}
