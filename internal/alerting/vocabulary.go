// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package alerting says what needs the operator's attention.
//
// Assess reads the same read model the screens and the metrics read and turns
// it into conditions. It draws no line of its own where a screen already draws
// one, and it has three answers rather than two: firing, fine, and unknown.
// What was not read is never "fine". After a restart the certificate and drift
// readings are empty and the nodes are still connecting, and a reading of that
// as "no problem" would report a recovery of everything, every time the daemon
// updates itself.
package alerting

import "time"

// Kind is what a condition is about.
//
// These words are a published interface: they are in the document a webhook
// receiver gets and in the keys of the stored state. Renaming one breaks both.
// Kinds is the one list of them.
type Kind string

const (
	// KindNodeUnreachable is a node of a cluster that stopped answering.
	KindNodeUnreachable Kind = "node-unreachable"

	// KindNodeTemperature is a sensor of a node past its line.
	KindNodeTemperature Kind = "node-temperature"

	// KindNodeDisk is a filesystem of a node filling up.
	KindNodeDisk Kind = "node-disk"

	// KindHost is the machine holzkube-manager itself runs on.
	KindHost Kind = "host"

	// KindBackupOverdue is a cluster whose scheduled etcd snapshots stopped.
	KindBackupOverdue Kind = "backup-overdue"

	// KindClientCertificate is the certificate this installation talks to a
	// cluster with.
	KindClientCertificate Kind = "client-certificate"

	// KindClusterCertificate is a certificate the control-plane nodes hold.
	KindClusterCertificate Kind = "cluster-certificate"

	// KindConfigDrift is a node whose configuration differs from its baseline.
	KindConfigDrift Kind = "config-drift"
)

// Kinds returns every kind, so that a caller walks the vocabulary rather than
// keeping a copy of it.
func Kinds() []Kind {
	return []Kind{
		KindNodeUnreachable, KindNodeTemperature, KindNodeDisk, KindHost,
		KindBackupOverdue, KindClientCertificate, KindClusterCertificate, KindConfigDrift,
	}
}

// KindLabel is the name of a kind as the settings card shows it, or "" for a
// word that is no kind.
func KindLabel(k Kind) string {
	switch k {
	case KindNodeUnreachable:
		return "Node not reachable"
	case KindNodeTemperature:
		return "Node temperature"
	case KindNodeDisk:
		return "Node disk"
	case KindHost:
		return "This host"
	case KindBackupOverdue:
		return "Etcd snapshots overdue"
	case KindClientCertificate:
		return "Client certificate"
	case KindClusterCertificate:
		return "Certificates in the cluster"
	case KindConfigDrift:
		return "Configuration drift"
	}
	return ""
}

// Severity is how bad a firing condition is. The zero value is "none".
type Severity string

const (
	// SeverityWarning needs looking at.
	SeverityWarning Severity = "warning"

	// SeverityCritical needs looking at now.
	SeverityCritical Severity = "critical"
)

// Rank orders severities, so that "worse than before" is a comparison.
func (s Severity) Rank() int {
	switch s {
	case SeverityWarning:
		return 1
	case SeverityCritical:
		return 2
	}
	return 0
}

// Transition is what happened to a condition between two looks.
type Transition string

const (
	// TransitionAttention is a condition that started to need attention.
	TransitionAttention Transition = "attention"

	// TransitionWorsened is a known condition that became more severe.
	TransitionWorsened Transition = "worsened"

	// TransitionRecovered is a condition that is fine again.
	TransitionRecovered Transition = "recovered"

	// TransitionBaseline is what already stood when watching began. It is
	// listed on the card and sent nowhere.
	TransitionBaseline Transition = "baseline"
)

// Verdict is the answer about one condition.
type Verdict int

const (
	// Unknown is the zero value: nobody has looked, or what was read does not
	// say. It is never "fine".
	Unknown Verdict = iota

	// OK is a value that was read and is on the right side of its line.
	OK

	// Firing is a value that was read and needs attention.
	Firing
)

// Ref names a cluster or a node. Name is the name of the stored record; a
// node's ID is its NodeIdentifier and not the machine's own id.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Scope is one thing a pass can look at: a kind and a machine id, a cluster id
// or "host". It is stored and never sent.
type Scope struct {
	Kind    Kind   `json:"kind"`
	Subject string `json:"subject"`
}

// Hold is how long a condition has to last before it is reported, by severity,
// and how long it has to be fine before the recovery is.
type Hold struct{ ForWarning, ForCritical, Clear time.Duration }

// Condition is one thing that can need attention, as it stands in one pass.
type Condition struct {
	// Key is stable from pass to pass. A receiver treats it as opaque.
	Key string

	Kind    Kind
	Scope   Scope
	Verdict Verdict

	// Severity is set while Firing, and empty otherwise.
	Severity Severity

	Cluster Ref

	// Node is empty for a condition of a cluster or of the host.
	Node Ref

	// Since is the start, when the source knows one, and zero otherwise.
	Since time.Time

	Hold Hold

	// Sentence says the problem while Firing and the all-clear while OK, and
	// is empty while Unknown. It is made of record names and numbers only.
	Sentence string
}

// Assessment is what one pass found.
type Assessment struct {
	// Conditions are sorted by key.
	Conditions []Condition

	// Looked are the scopes this pass really looked at. A key missing from one
	// of them is gone; a key missing from any other scope is merely not known.
	Looked map[Scope]bool

	// GoneAfter are scopes this pass looked at where one missing key proves
	// nothing yet: it is gone once it has been missing from every look for
	// that long.
	GoneAfter map[Scope]time.Duration

	// Subjects are the machine ids, cluster ids and "host" this installation
	// has. Whatever is remembered about anything else can be dropped.
	Subjects map[string]bool
}
