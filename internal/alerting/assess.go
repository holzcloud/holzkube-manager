// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"slices"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// Records are the stored machines and clusters. The views do not say whether a
// node or a cluster is switched off, and the names in the sentences come from
// here.
type Records struct {
	Machines []model.Machine
	Clusters []model.Cluster
}

// HardwareReading is the last hardware read of one node.
type HardwareReading struct {
	At           time.Time
	Failed       bool
	Temperatures []inventory.HardwareTemperature
	Filesystems  []inventory.HardwareFilesystem
}

// HostReading is the last snapshot of the machine this daemon runs on. A zero
// At means there is a reader and it has no snapshot yet.
type HostReading struct {
	At     time.Time
	Health host.Health
}

// Input is everything one pass looks at.
type Input struct {
	Now time.Time

	// Machines and Clusters are the inventory's views, the ones the screens
	// and the metrics are drawn from.
	Machines []inventory.MachineView
	Clusters []inventory.ClusterView

	Records Records
	Jobs    []model.Job

	Hardware map[model.MachineID]HardwareReading

	// Host is nil when there is no host reader at all.
	Host *HostReading

	// Firing says whether a key was firing at the last look, for the
	// hysteresis. Nil means nothing was.
	Firing func(key string) bool

	// NodeKey is what the nodes' identifiers are made with; see
	// NodeIdentifier. A machine's own id is never in a key or a Ref.
	NodeKey string
}

// pass is one run of Assess.
type pass struct {
	in  Input
	out Assessment

	machines map[model.MachineID]model.Machine
	clusters map[model.ClusterID]model.Cluster

	// busy are the clusters with a job that has not ended.
	busy map[model.ClusterID]bool
}

// Assess turns the read model into conditions. It is pure: no clock, no file,
// no network. The same input gives the same answer.
func Assess(in Input) Assessment {
	p := &pass{
		in:       in,
		out:      Assessment{Looked: map[Scope]bool{}, GoneAfter: map[Scope]time.Duration{}, Subjects: map[string]bool{}},
		machines: make(map[model.MachineID]model.Machine, len(in.Records.Machines)),
		clusters: make(map[model.ClusterID]model.Cluster, len(in.Records.Clusters)),
		busy:     map[model.ClusterID]bool{},
	}
	for _, m := range in.Records.Machines {
		p.machines[m.ID] = m
	}
	for _, c := range in.Records.Clusters {
		p.clusters[c.ID] = c
	}
	for _, j := range in.Jobs {
		// A parked job waits for a person and restarts nothing.
		if j.State == model.JobPending || j.State == model.JobRunning {
			p.busy[j.Cluster] = true
		}
	}

	// A cluster or a machine counts only when both the record and the view
	// have it. A machine that left its cluster keeps its record and drops off
	// the screens, and must not keep an entry open for ever.
	for _, v := range in.Clusters {
		if rec, ok := p.clusters[v.ID]; ok {
			p.out.Subjects[string(v.ID)] = true
			p.cluster(v, rec)
		}
	}
	for _, v := range in.Machines {
		if rec, ok := p.machines[v.ID]; ok {
			p.out.Subjects[string(v.ID)] = true
			p.machine(v, rec)
		}
	}
	p.host()

	slices.SortFunc(p.out.Conditions, func(a, b Condition) int { return strings.Compare(a.Key, b.Key) })
	return p.out
}

// cluster adds the conditions of one cluster. A switched off cluster has none,
// and its scopes are looked at, so that what was remembered goes quietly.
func (p *pass) cluster(v inventory.ClusterView, rec model.Cluster) {
	p.backup(v, rec)
	p.clientCertificate(v, rec)
	p.clusterCertificates(v, rec)
	p.configDrift(v, rec)
}

// machine adds the conditions of one node.
func (p *pass) machine(v inventory.MachineView, rec model.Machine) {
	unreachable := Scope{Kind: KindNodeUnreachable, Subject: string(v.ID)}
	// lookedAll is for a node that is not watched: whatever was remembered
	// about it goes quietly.
	lookedAll := func() {
		p.out.Looked[unreachable] = true
		p.out.Looked[Scope{Kind: KindNodeTemperature, Subject: string(v.ID)}] = true
		p.out.Looked[Scope{Kind: KindNodeDisk, Subject: string(v.ID)}] = true
	}

	// Only the nodes of a cluster are watched.
	if v.Cluster == "" {
		lookedAll()
		return
	}
	cluster, known := p.clusters[v.Cluster]
	if !known {
		return
	}
	if rec.Disabled || cluster.Disabled {
		lookedAll()
		return
	}
	p.nodeHardware(rec, cluster)
	p.out.Looked[unreachable] = true

	c := Condition{
		Key:     string(KindNodeUnreachable) + "/" + p.nodeID(v.ID),
		Kind:    KindNodeUnreachable,
		Scope:   unreachable,
		Cluster: clusterRef(cluster),
		Node:    p.nodeRef(rec),
		Hold:    nodeUnreachableHold(),
	}
	name := nodeName(c.Node, c.Cluster)
	// The stored date decides, not the view's CertificateExpired: that is also
	// set when the node's own certificate is expired or not yet valid, which
	// nothing else reports.
	expired := !cluster.ClientCertNotAfter.IsZero() && !cluster.ClientCertNotAfter.After(p.in.Now)
	switch {
	// With the admin certificate expired every node of the cluster looks
	// dead, and the certificate is the one thing to report. A job that has
	// not ended is restarting nodes on purpose. In both cases nobody can say
	// anything about the node -- not that it is down, and not that it is fine.
	case expired || p.busy[v.Cluster]:
	case v.Stage == health.StageDown:
		c.Verdict, c.Severity = Firing, SeverityCritical
		c.Sentence = name + " is not reachable."
	// "degraded" is also the one failed pass before a node is called down, so a
	// live stage alone does not say the node answered. A field read from the
	// node itself does: it is available only while the last pass got one.
	case v.Stage.Live() && v.TalosVersion.Available:
		c.Verdict = OK
		c.Sentence = name + " is reachable again."
	}
	p.add(c)
}

// backup adds the condition about a cluster's etcd snapshots.
func (p *pass) backup(v inventory.ClusterView, rec model.Cluster) {
	scope := Scope{Kind: KindBackupOverdue, Subject: string(v.ID)}
	// No snapshot store or no schedule is "does not apply", which is an
	// answer: there is nothing to remember.
	p.out.Looked[scope] = true
	if rec.Disabled || v.Backup == nil || !v.Backup.Enabled {
		return
	}

	c := Condition{
		Key:     string(KindBackupOverdue) + "/" + string(v.ID),
		Kind:    KindBackupOverdue,
		Scope:   scope,
		Cluster: clusterRef(rec),
		Hold:    noHold(),
	}
	if v.Backup.Overdue {
		c.Verdict, c.Severity = Firing, SeverityWarning
		c.Sentence = "The etcd snapshots of " + c.Cluster.Name + " are overdue."
	} else {
		c.Verdict = OK
		c.Sentence = "The etcd snapshots of " + c.Cluster.Name + " are on schedule again."
	}
	p.add(c)
}

func (p *pass) add(c Condition) { p.out.Conditions = append(p.out.Conditions, c) }

func clusterRef(c model.Cluster) Ref { return Ref{ID: string(c.ID), Name: c.Name} }

// nodeID and nodeRef are how a node is named in what leaves this machine. A
// Scope keeps the machine's own id: it stays here.
func (p *pass) nodeID(id model.MachineID) string { return NodeIdentifier(p.in.NodeKey, id) }

func (p *pass) nodeRef(m model.Machine) Ref { return Ref{ID: p.nodeID(m.ID), Name: m.Hostname} }

// nodeName is how a sentence names a node: "cp-1 (homelab)".
func nodeName(node, cluster Ref) string {
	name := node.Name
	if name == "" {
		name = "A node without a name"
	}
	return name + " (" + cluster.Name + ")"
}
